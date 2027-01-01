package demo

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/zweiundeins/lith/site/migrations"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

// TestSweepTabs: old rows go, and of the rest the oldest beyond the newest n.
func TestSweepTabs(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "site.db"), sqlite.Options{Migrations: migrations.FS})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w, err := writer.New(db, writer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(ctx)
	defer w.Close()
	now := time.Now()
	err = w.Do(ctx, writer.Func(func(tx *writer.Tx) error {
		for i := range 10 {
			if _, err := tx.Exec(`INSERT INTO site_tabs (demo, sid, tab_id, data, seen) VALUES ('d', 's', ?, '{}', ?)`, i, now.Unix()-int64(i)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO site_tabs (demo, sid, tab_id, data, seen) VALUES ('d', 's', 'old', '{}', ?)`, now.Add(-2*TabTTL).Unix())
		return err
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{10, 3} {
		if err := w.Do(ctx, writer.Func(func(tx *writer.Tx) error { return SweepTabs(tx, now, n) })); err != nil {
			t.Fatal(err)
		}
		var rows, newest int
		if err := db.R.QueryRow(`SELECT count(*), count(*) FILTER (WHERE tab_id IN ('0', '1', '2')) FROM site_tabs`).Scan(&rows, &newest); err != nil {
			t.Fatal(err)
		}
		if rows != n || newest != 3 {
			t.Errorf("%d rows left, %d of the newest 3, want %d", rows, newest, n)
		}
	}
}

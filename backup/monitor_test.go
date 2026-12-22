package backup

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

// A commit waits for the next check of its database, and detach uploads it
// without waiting for one.
func TestMonitorInterval(t *testing.T) {
	t.Parallel()
	attach := func(t *testing.T, interval time.Duration) (m *Manager, write, stop func(), path string) {
		m, err := New(Config{Dir: t.TempDir(), Logger: slog.New(slog.DiscardHandler), MonitorInterval: interval})
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(t.TempDir(), "app.db")
		db, detach := replicated(t, m, "app", path)
		write = func() { mustExec(t, db, `INSERT INTO notes (body) VALUES ('second')`) }
		stop = func() { shutdown(t, db, detach) }
		return m, write, stop, path
	}
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		m, _, stop, _ := attach(t, 0)
		if got := m.attached["app"].db.MonitorInterval; got != time.Second {
			t.Errorf("MonitorInterval = %v, want 1s", got)
		}
		stop()
	})
	t.Run("long", func(t *testing.T) {
		t.Parallel()
		m, write, stop, path := attach(t, time.Minute)
		before := countLevel(t, m, "app", 0)
		synced := m.Status()[0].LastSyncAt
		write()
		time.Sleep(3500 * time.Millisecond) // the default uploads it within that
		if n := countLevel(t, m, "app", 0); n != before {
			t.Errorf("%d WAL segments in the replica before the next check, want %d", n, before)
		}
		if got := m.Status()[0].LastSyncAt; !got.After(synced) {
			t.Errorf("LastSyncAt stayed at %v: an alert on its age fires with a long interval", got)
		}
		stop()
		removeDB(t, path)
		if err := m.RestoreIfMissing(bg, "app", path); err != nil {
			t.Fatal(err)
		}
		if got := bodies(t, path); len(got) != 2 {
			t.Errorf("restored %v, want both rows", got)
		}
	})
}

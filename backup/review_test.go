package backup

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
)

func levelFiles(t *testing.T, c litestream.ReplicaClient, level int) []*ltx.FileInfo {
	t.Helper()
	itr, err := c.LTXFiles(bg, level, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var out []*ltx.FileInfo
	for itr.Next() {
		out = append(out, itr.Item())
	}
	if err := errors.Join(itr.Err(), itr.Close()); err != nil {
		t.Fatal(err)
	}
	return out
}

// A replica whose full images are gone, but not its WAL segments, is no new
// one: an app that started empty would replace what is left.
func TestRestoreWithoutTheImageFails(t *testing.T) {
	t.Parallel()
	m := newManager(t)
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('second')`)
	shutdown(t, db, detach)
	c := m.newClient("app")
	if err := c.DeleteLTXFiles(bg, levelFiles(t, c, litestream.SnapshotLevel)); err != nil {
		t.Fatal(err)
	}
	if len(levelFiles(t, c, 0)) == 0 {
		t.Fatal("no segments to test with")
	}
	fresh := filepath.Join(t.TempDir(), "app.db")
	if err := m.RestoreIfMissing(bg, "app", fresh); err == nil || errors.Is(err, ErrNothingToRestore) || !strings.Contains(err.Error(), "full image") {
		t.Errorf("RestoreIfMissing: %v", err)
	}
	if err := m.RestoreAt(bg, "app", fresh, time.Now().Add(-time.Hour)); !errors.Is(err, ErrNothingToRestore) {
		t.Errorf("before the replica began: %v", err)
	}
	if err := m.RestoreIfMissing(bg, "never", fresh); err != nil {
		t.Errorf("a new name: %v", err)
	}
}

// After the server's clock was set back, a moment that lies between the
// dates before and after it names no one state.
func TestRestoreAtAcrossAClockSetBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m, err := New(Config{Dir: dir, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	for _, b := range []string{"a", "b", "c", "d"} {
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, b)
	}
	shutdown(t, db, detach)
	// The clock was an hour ahead while the first two of the segments were
	// written.
	base := time.Now().Add(-10 * time.Hour).Truncate(time.Second)
	segments := levelFiles(t, m.newClient("app"), 0)
	date := func(info *ltx.FileInfo, at time.Time) {
		name := ltx.FormatFilename(info.MinTXID, info.MaxTXID)
		for _, p := range replicaObjects(t, dir) {
			if filepath.Base(p) == name {
				if err := os.Chtimes(p, at, at); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, info := range levelFiles(t, m.newClient("app"), litestream.SnapshotLevel) {
		date(info, base)
	}
	for i, info := range segments {
		at := base.Add(time.Duration(i+1) * time.Second)
		if i < 2 {
			at = at.Add(time.Hour)
		}
		date(info, at)
	}
	restore := func(at time.Time) ([]string, error) {
		out := filepath.Join(t.TempDir(), "out.db")
		if err := m.RestoreAt(bg, "app", out, at); err != nil {
			return nil, err
		}
		return bodies(t, out), nil
	}
	if got, err := restore(base.Add(30 * time.Minute)); err == nil || !strings.Contains(err.Error(), "clock") {
		t.Errorf("between the dates: %v %v", got, err)
	}
	if got, err := restore(base.Add(2 * time.Second)); err != nil || !slices.Equal(got, []string{"first"}) {
		t.Errorf("before: %v %v", got, err)
	}
	if got, err := restore(base.Add(2 * time.Hour)); err != nil || !slices.Equal(got, []string{"first", "a", "b", "c", "d"}) {
		t.Errorf("after: %v %v", got, err)
	}
}

// An app that restarts right after its first sync, on a provider that does
// not list the new objects yet, goes on with the history it has.
func TestReattachBeforeTheListingsCatchUp(t *testing.T) {
	t.Parallel()
	var lag atomic.Bool
	next := fakeS3(t)
	empty := `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>lith</Name><KeyCount>0</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lag.Load() && r.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, empty)
			return
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	msgs := &messages{prefix: foreignState}
	m, err := New(Config{
		Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true,
		AccessKeyID: "test", SecretAccessKey: "test", Logger: slog.New(msgs),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('a')`)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('b')`)
	shutdown(t, db, detach)
	if ents, _ := os.ReadDir(filepath.Join(MetaPath(path), "ltx", "0")); len(ents) == 0 || strings.HasPrefix(ents[0].Name(), "0000000000000001-") {
		t.Fatalf("the local directory still starts at TXID 1: %v", ents)
	}
	lag.Store(true)
	db, detach = attached(t, m, path)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('c')`)
	lag.Store(false)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('d')`)
	shutdown(t, db, detach)
	if n := len(msgs.levels()); n != 0 {
		t.Errorf("%d warnings: the history started over", n)
	}
	out := filepath.Join(t.TempDir(), "out.db")
	if err := m.Restore(bg, "app", out); err != nil {
		t.Fatal(err)
	}
	if got := bodies(t, out); !slices.Equal(got, []string{"first", "a", "b", "c", "d"}) {
		t.Errorf("restored %v", got)
	}
}

// The first start after Litestream v0.5.21 uploads the whole database, and
// says so before it does.
func TestFirstAttachAfterTheUpgradeIsLogged(t *testing.T) {
	t.Parallel()
	m, _, msgs := loggedManager(t, "backup: the first sync uploads the whole database")
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	shutdown(t, db, detach)
	db, detach = attached(t, m, path)
	shutdown(t, db, detach)
	if n := len(msgs.levels()); n != 0 {
		t.Fatalf("logged %d times without an upgrade", n)
	}
	if err := os.Remove(filepath.Join(MetaPath(path), "ltx", "wal-checksum")); err != nil {
		t.Fatal(err)
	}
	db, detach = attached(t, m, path)
	shutdown(t, db, detach)
	if n := len(msgs.levels()); n != 1 {
		t.Errorf("logged %d times after it", n)
	}
}

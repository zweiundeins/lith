package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
)

const foreignState = "backup: the local Litestream directory does not match"

// loggedManager replicates to a directory, through hooks, and collects the
// messages that start with prefix.
func loggedManager(t *testing.T, prefix string) (*Manager, *hooks, *messages) {
	t.Helper()
	m, h := hookedManager(t)
	msgs := &messages{prefix: prefix}
	m.log = slog.New(msgs)
	return m, h, msgs
}

func attached(t *testing.T, m *Manager, path string) (*sql.DB, func(context.Context) error) {
	t.Helper()
	db := openApp(t, m, path)
	detach, err := m.Attach(bg, "app", path)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	waitForAttachSnapshot(m, "app")
	return db, detach
}

// stopInAnOutage writes a row the replica never gets, and stops.
func stopInAnOutage(t *testing.T, m *Manager, h *hooks, db *sql.DB, detach func(context.Context) error, body string) {
	t.Helper()
	fail := func(int) error { return errors.New("bucket unreachable") }
	h.write.Store(&fail)
	mustExec(t, db, `INSERT INTO notes (body) VALUES (?)`, body)
	if err := detach(bg); err == nil {
		t.Fatal("the final sync succeeded without a replica")
	}
	closeApp(t, db)
	h.write.Store(nil)
}

// dbFiles are a database's files and its Litestream directory.
func dbFiles(path string) []string {
	return []string{path, path + "-wal", path + "-shm", MetaPath(path)}
}

func move(t *testing.T, from, to string) {
	t.Helper()
	src, dst := dbFiles(from), dbFiles(to)
	for i := range src {
		if err := os.Rename(src[i], dst[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// A database put back with its Litestream directory, after a restored older
// file ran in its place, starts a new full image: the replica restores to
// its latest state, and still to the moments of both histories. The
// directory holds segments the replica never got, under TXIDs the other
// file's segments have there.
func TestADirectoryPutBackStartsAFullImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rows int // uploaded before the outage
	}{
		{"after some segments", 4},
		{"after the first sync alone", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, h, msgs := loggedManager(t, foreignState)
			m.tuneDB = func(db *litestream.DB) { db.ShutdownSyncTimeout = 0 }
			path := filepath.Join(t.TempDir(), "app.db")
			aside := filepath.Join(t.TempDir(), "aside.db")

			db, detach := replicated(t, m, "app", path)
			want := []string{"first"}
			for i := range tc.rows {
				want = append(want, fmt.Sprintf("row %d", i))
				syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, want[i+1])
			}
			// Pages of its own, which the row written later does not rewrite.
			lost := strings.Repeat("not uploaded ", 5000)
			stopInAnOutage(t, m, h, db, detach, lost)

			restored := filepath.Join(t.TempDir(), "older.db")
			if err := m.Restore(bg, "app", restored); err != nil {
				t.Fatal(err)
			}
			move(t, path, aside)
			move(t, restored, path)
			db, detach = attached(t, m, path)
			shutdown(t, db, detach)
			time.Sleep(2 * time.Millisecond)
			between := time.Now()
			if n := len(msgs.levels()); n != 0 {
				t.Fatalf("%d warnings before the directory came back, want none", n)
			}

			removeDB(t, path)
			if err := os.RemoveAll(MetaPath(path)); err != nil {
				t.Fatal(err)
			}
			move(t, aside, path)
			db, detach = attached(t, m, path)
			syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('back')`)
			shutdown(t, db, detach)

			if got := msgs.levels(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
				t.Errorf("logged %v, want one warning", got)
			}
			out := filepath.Join(t.TempDir(), "latest.db")
			if err := m.Restore(bg, "app", out); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if got, want := bodies(t, out), append(slices.Clone(want), lost, "back"); !slices.Equal(got, want) {
				t.Errorf("restored %d rows, want %d, or their text differs", len(got), len(want))
			}
			out = filepath.Join(t.TempDir(), "between.db")
			if err := m.RestoreAt(bg, "app", out, between); err != nil {
				t.Fatalf("RestoreAt before the directory came back: %v", err)
			}
			if got := bodies(t, out); !slices.Equal(got, want) {
				t.Errorf("restored %v as of the other file, want %v", got, want)
			}
		})
	}
}

// Restarts of one history keep it: clean ones, one with segments the
// replica never got, one whose uploaded segments are trimmed, one from the
// files a kill leaves, and one with an older file swapped in beside the
// directory left in place.
func TestARestartKeepsItsHistory(t *testing.T) {
	t.Parallel()
	m, h, msgs := loggedManager(t, foreignState)
	m.localL0Retention = time.Nanosecond
	m.localL0Interval = 5 * time.Millisecond
	m.tuneDB = func(db *litestream.DB) { db.ShutdownSyncTimeout = 0 }
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	shutdown(t, db, detach)
	want := []string{"first"}
	insert := func(body string) {
		t.Helper()
		want = append(want, body)
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, body)
	}

	db, detach = attached(t, m, path)
	shutdown(t, db, detach)

	db, detach = attached(t, m, path)
	for i := range 5 {
		insert(fmt.Sprintf("row %d", i))
	}
	trimmed := func() bool {
		ents, err := os.ReadDir(filepath.Join(MetaPath(path), "ltx", "0"))
		return err == nil && len(ents) == 1
	}
	waitFor(t, 10*time.Second, trimmed)
	want = append(want, "outage")
	stopInAnOutage(t, m, h, db, detach, "outage")

	db, detach = attached(t, m, path)
	insert("before the kill")
	waitFor(t, 10*time.Second, trimmed) // the trim would race the copy
	killed := filepath.Join(t.TempDir(), "app.db")
	for i, from := range dbFiles(path) {
		to := dbFiles(killed)[i]
		if fi, err := os.Stat(from); err != nil {
			t.Fatal(err)
		} else if fi.IsDir() {
			err = os.CopyFS(to, os.DirFS(from))
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shutdown(t, db, detach)

	db, detach = attached(t, m, killed)
	insert("after the kill")
	shutdown(t, db, detach)

	older := filepath.Join(t.TempDir(), "older.db")
	if err := m.Restore(bg, "app", older); err != nil {
		t.Fatal(err)
	}
	removeDB(t, killed)
	if err := os.Rename(older, killed); err != nil {
		t.Fatal(err)
	}
	db, detach = attached(t, m, killed)
	insert("swapped in")
	shutdown(t, db, detach)

	if n := len(msgs.levels()); n != 0 {
		t.Errorf("%d warnings of another history, want none", n)
	}
	out := filepath.Join(t.TempDir(), "latest.db")
	if err := m.Restore(bg, "app", out); err != nil {
		t.Fatal(err)
	}
	if got := bodies(t, out); !slices.Equal(got, want) {
		t.Errorf("restored %v, want %v", got, want)
	}
}

// A replica that lacks segments the directory no longer has, as a copy of
// the bucket made hours ago does, gets a full image after what it holds.
func TestAttachToAReplicaLeftBehind(t *testing.T) {
	t.Parallel()
	m, _, msgs := loggedManager(t, foreignState)
	m.localL0Retention = time.Nanosecond
	m.localL0Interval = 5 * time.Millisecond
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('copied')`)
	shutdown(t, db, detach)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(m.cfg.Dir)); err != nil {
		t.Fatal(err)
	}

	db, detach = attached(t, m, path)
	for i := range 5 {
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, fmt.Sprint(i))
	}
	waitFor(t, 10*time.Second, func() bool {
		ents, err := os.ReadDir(filepath.Join(MetaPath(path), "ltx", "0"))
		return err == nil && len(ents) == 1
	})
	shutdown(t, db, detach)

	m.cfg.Dir = dir
	db, detach = attached(t, m, path)
	shutdown(t, db, detach)
	if got := msgs.levels(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Errorf("logged %v, want one warning", got)
	}
	out := filepath.Join(t.TempDir(), "latest.db")
	if err := m.Restore(bg, "app", out); err != nil {
		t.Fatal(err)
	}
	if got, want := bodies(t, out), []string{"first", "copied", "0", "1", "2", "3", "4"}; !slices.Equal(got, want) {
		t.Errorf("restored %v, want %v", got, want)
	}
}

// requestLog records the S3 requests that reach a handler.
type requestLog struct {
	mu  sync.Mutex
	got []string
}

func (l *requestLog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := r.Method + " " + r.URL.Path
		if p := r.URL.Query().Get("prefix"); p != "" {
			what = "LIST " + p
		}
		l.mu.Lock()
		l.got = append(l.got, what)
		l.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (l *requestLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	got := l.got
	l.got = nil
	return got
}

// The comparison costs one listing and one read of a few bytes on S3, one
// listing more for a replica that holds its first sync alone, and nothing
// for a database without a Litestream directory.
func TestForeignStateRequests(t *testing.T) {
	t.Parallel()
	reqs := &requestLog{}
	srv := httptest.NewServer(reqs.wrap(fakeS3(t)))
	t.Cleanup(srv.Close)
	m, err := New(Config{
		Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true,
		AccessKeyID: "test", SecretAccessKey: "test", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.db")
	check := func(when string, want ...string) {
		t.Helper()
		db := litestream.NewDB(path)
		db.SetLogger(m.log)
		db.Replica = litestream.NewReplicaWithClient(db, m.newClient("app"))
		reqs.take()
		if err := m.resetForeignState(bg, "app", db); err != nil {
			t.Fatal(err)
		}
		got := reqs.take()
		for i, g := range got {
			if strings.HasPrefix(g, "GET ") {
				got[i] = "GET"
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: requests %q, want %q", when, got, want)
		}
	}
	check("never attached")
	db, detach := replicated(t, m, "app", path)
	check("first sync alone", "LIST app/0000/", "LIST app/0009/", "GET")
	for i := range 3 {
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, fmt.Sprint(i))
	}
	shutdown(t, db, detach)
	check("after writes", "LIST app/0000/", "GET")
}

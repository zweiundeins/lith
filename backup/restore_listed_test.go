package backup

import (
	"cmp"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
)

// A restore to the time of a listed point has that point, also where the
// listing cuts the times to the second, and there without a request for the
// exact time of each object.
func TestRestoreAtAListedPoint(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"dir", "S3"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			reqs := &requestLog{}
			cfg := Config{Dir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)}
			if kind == "S3" {
				srv := httptest.NewServer(reqs.wrap(wholeSeconds(fakeS3(t))))
				t.Cleanup(srv.Close)
				cfg = Config{
					Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true,
					AccessKeyID: "test", SecretAccessKey: "test", Logger: cfg.Logger,
				}
			}
			m := newWith(t, cfg)
			db, detach := replicated(t, m, "app", filepath.Join(t.TempDir(), "app.db"))
			rows := map[string]int{} // by the TXID of the newest segment
			record := func(n int) {
				rows[levelMax(t, m).String()] = n
			}
			record(1)
			for i := range 8 {
				time.Sleep(300 * time.Millisecond)
				syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, fmt.Sprint(i))
				record(i + 2)
			}
			shutdown(t, db, detach)

			tl, err := m.RestoreTimeline(bg, "app")
			if err != nil {
				t.Fatal(err)
			}
			want := map[time.Time]int{} // the most rows of a time's points
			for _, p := range tl.Points {
				want[p.At] = max(want[p.At], rows[p.TXID])
			}
			reqs.take()
			for at, n := range want {
				if n == 0 {
					continue // the segment of the checkpoint at detach alone
				}
				out := filepath.Join(t.TempDir(), "out.db")
				if err := m.RestoreAt(bg, "app", out, at); err != nil {
					t.Errorf("RestoreAt %v: %v", at, err)
				} else if got := bodies(t, out); len(got) != n {
					t.Errorf("RestoreAt %v has %d rows, want %d", at, len(got), n)
				}
			}
			for _, r := range reqs.take() {
				if strings.HasPrefix(r, "HEAD ") {
					t.Errorf("a request for an exact time: %s", r)
				}
			}
		})
	}
}

// levelMax is the newest position the replica of "app" holds.
func levelMax(t *testing.T, m *Manager) ltx.TXID {
	t.Helper()
	c := m.newClient("app")
	files := append(levelFiles(t, c, litestream.SnapshotLevel), levelFiles(t, c, 0)...)
	return slices.MaxFunc(files, func(a, b *ltx.FileInfo) int { return cmp.Compare(a.MaxTXID, b.MaxTXID) }).MaxTXID
}

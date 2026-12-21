package backup

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Attaching a replica whose old segments the maintenance pruned logs that as
// information, not as Litestream's warning of an abandoned history.
func TestAttachAfterPruningLogsNoWarning(t *testing.T) {
	t.Parallel()
	m, _, all := loggedManager(t, "")
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	for _, body := range []string{"a", "b", "c"} {
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, body)
	}
	for _, now := range []time.Time{time.Now().Add(DefaultSnapshotInterval), time.Now().Add(2 * DefaultRetentionWindow)} {
		if err := m.MaintainAll(bg, now)["app"]; err != nil {
			t.Fatal(err)
		}
	}
	shutdown(t, db, detach)
	all.mu.Lock()
	all.got = nil
	all.mu.Unlock()

	db, detach = attached(t, m, path)
	shutdown(t, db, detach)
	all.mu.Lock()
	defer all.mu.Unlock()
	pruned := 0
	for _, r := range all.got {
		if r.Level >= slog.LevelWarn {
			t.Errorf("logged %v %q", r.Level, r.Message)
		}
		if r.Level == slog.LevelInfo && strings.HasPrefix(r.Message, "backup: the replica's oldest WAL segments are pruned") {
			pruned++
		}
	}
	if pruned != 1 {
		t.Errorf("%d messages about the pruned segments, want 1", pruned)
	}
}

func TestPrunedHandlerLowersOnlyACoveredStart(t *testing.T) {
	t.Parallel()
	const id = "00000000000000"
	for _, tc := range []struct {
		name                       string
		msg                        string
		expected, actual, snapshot string
		min                        slog.Level
		want                       []string
	}{
		{"pruned start", adoptedMsg, id + "02", id + "0a", id + "09", slog.LevelDebug, []string{"INFO"}},
		{"pruned start below the level", adoptedMsg, id + "02", id + "0a", id + "09", slog.LevelWarn, nil},
		{"not covered", adoptedMsg, id + "02", id + "0a", id + "08", slog.LevelDebug, []string{"WARN"}},
		{"gap later on", adoptedMsg, id + "05", id + "0a", id + "09", slog.LevelDebug, []string{"WARN"}},
		{"no TXIDs", adoptedMsg, "", "", "", slog.LevelDebug, []string{"WARN"}},
		{"another message", "txid gap", id + "02", id + "0a", id + "09", slog.LevelDebug, []string{"WARN"}},
	} {
		var buf bytes.Buffer
		log := slog.New(prunedHandler{slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: tc.min})}).With("replica", "app")
		log.Warn(tc.msg, "expected_txid", tc.expected, "actual_txid", tc.actual, "snapshot_max_txid", tc.snapshot)
		var got []string
		for line := range strings.Lines(buf.String()) {
			_, rest, _ := strings.Cut(line, "level=")
			level, _, _ := strings.Cut(rest, " ")
			got = append(got, level)
			if !strings.Contains(line, "replica=app") {
				t.Errorf("%s: %q lost the replica", tc.name, line)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: logged %v, want %v", tc.name, got, tc.want)
		}
	}
}

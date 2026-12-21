package backup

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"
)

var lastModified = regexp.MustCompile(`(<LastModified>[^<.]*)\.\d+Z`)

// wholeSeconds cuts the times in a bucket's listings to the second, as S3
// gives them.
func wholeSeconds(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("list-type") != "2" {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if k != "Content-Length" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, lastModified.ReplaceAllString(rec.Body.String(), "$1.000Z"))
	})
}

// A restore to a moment lands there on S3 too when more WAL segments follow
// within the moment's second, whose listed times are then before it.
func TestRestoreAtInsideASecondOnS3(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(wholeSeconds(fakeS3(t)))
	t.Cleanup(srv.Close)
	m, err := New(Config{
		Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true,
		AccessKeyID: "test", SecretAccessKey: "test", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	db, detach := replicated(t, m, "app", filepath.Join(t.TempDir(), "app.db"))
	want := []string{"first"} // as of at
	all := slices.Clone(want)
	var at time.Time
	for round := 0; ; round++ {
		if round == 20 {
			t.Fatal("no five writes fell into one second")
		}
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 10*time.Millisecond)))
		second := time.Now().Truncate(time.Second)
		for i := range 5 {
			all = append(all, fmt.Sprintf("row %d.%d", round, i))
			syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, all[len(all)-1])
			if i == 1 {
				time.Sleep(5 * time.Millisecond)
				at, want = time.Now(), slices.Clone(all)
				time.Sleep(5 * time.Millisecond)
			}
		}
		if time.Now().Truncate(time.Second).Equal(second) {
			break
		}
	}
	shutdown(t, db, detach)

	out := filepath.Join(t.TempDir(), "restored.db")
	if err := m.RestoreAt(bg, "app", out, at); err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	if got := bodies(t, out); !slices.Equal(got, want) {
		t.Errorf("restored %v, want %v", got, want)
	}
}

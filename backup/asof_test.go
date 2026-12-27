package backup

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/benbjohnson/litestream"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/superfly/ltx"
)

const emptiedMsg = "backup: there is nothing to restore, but the bucket still holds"

// versionedS3 is gofakes3 with the versioned bucket "lith" and a clock of
// whole seconds that tick moves on. It refuses no request.
type versionedS3 struct {
	cfg  Config
	tick func()
}

func newVersionedS3(t *testing.T, wrap func(http.Handler) http.Handler) versionedS3 {
	t.Helper()
	clock := gofakes3.FixedTimeSource(time.Now().Add(-time.Hour).Truncate(time.Second))
	backend := s3mem.New(s3mem.WithTimeSource(clock))
	if err := backend.CreateBucket("lith"); err != nil {
		t.Fatal(err)
	}
	if err := backend.SetVersioningConfiguration("lith", gofakes3.VersioningConfiguration{Status: gofakes3.VersioningEnabled}); err != nil {
		t.Fatal(err)
	}
	h := serveFake(backend)
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return versionedS3{
		cfg: Config{
			Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true, Prefix: "p",
			AccessKeyID: "test", SecretAccessKey: "test", PurgeSettle: time.Millisecond,
			Logger: slog.New(slog.DiscardHandler),
		},
		tick: func() { clock.Advance(time.Second) },
	}
}

func newWith(t *testing.T, cfg Config) *Manager {
	t.Helper()
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func rawS3(t *testing.T, m *Manager) *s3.Client {
	t.Helper()
	api, err := m.multipart(bg)
	if err != nil {
		t.Fatal(err)
	}
	return api.(*s3.Client)
}

func putObject(c *s3.Client, bucket, key string, body []byte) error {
	sum := md5.Sum(body) // a bucket with Object Lock requires it
	_, err := c.PutObject(bg, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(body),
		ContentMD5: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	})
	return err
}

// put writes an object and returns the LastModified the bucket lists.
func put(t *testing.T, c *s3.Client, bucket, key string, body []byte) time.Time {
	t.Helper()
	if err := putObject(c, bucket, key, body); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
	for _, v := range versionsOf(t, c, bucket, key) {
		if v.latest {
			return v.at
		}
	}
	t.Fatalf("%s has no current version after a put", key)
	return time.Time{}
}

func remove(t *testing.T, c *s3.Client, bucket, key string) {
	t.Helper()
	if _, err := c.DeleteObject(bg, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
		t.Fatalf("delete %s: %v", key, err)
	}
}

type listedVersion struct {
	id     string
	at     time.Time
	latest bool
}

// versionsOf lists the versions of one key, without markers: newest first on S3,
// oldest first on gofakes3.
func versionsOf(t *testing.T, c *s3.Client, bucket, key string) (versions []listedVersion) {
	t.Helper()
	err := listVersions(bg, c, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)}, func(out *s3.ListObjectVersionsOutput) bool {
		for _, v := range out.Versions {
			versions = append(versions, listedVersion{aws.ToString(v.VersionId), aws.ToTime(v.LastModified), aws.ToBool(v.IsLatest)})
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

// replicaFiles lists the snapshots and WAL segments m reads, with sizes and
// times.
func replicaFiles(t *testing.T, m *Manager) []string {
	t.Helper()
	var out []string
	for _, level := range []int{litestream.SnapshotLevel, 0} {
		itr, err := m.newClient("app").LTXFiles(bg, level, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		infos, err := listAll(itr)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range infos {
			out = append(out, fmt.Sprintf("%d %s %d %s", level, ltx.FormatFilename(i.MinTXID, i.MaxTXID), i.Size, i.CreatedAt.Format(time.RFC3339)))
		}
	}
	return out
}

// attackedBucket is a bucket for testStolenKey.
type attackedBucket struct {
	server   Config // the key the server and the attacker have
	recovery Config // the key that reads versions
	readOnly bool   // recovery is a key of its own, which may not write
	locked   bool   // Object Lock refuses to destroy a version
	tick     func() // goes on to the bucket's next second
}

// testStolenKey replicates a database with pruned history and snapshots of
// more than 5 MiB, then deletes, overwrites, falsifies, restarts and
// destroys the replica with the server's own key, and checks after each that
// a Manager with AsOf reads it as it was before.
func testStolenKey(t *testing.T, b attackedBucket) {
	server := newWith(t, b.server)
	c, bucket := rawS3(t, server), b.server.Bucket
	key := func(level int, file string) string {
		return s3KeyPrefix(filepath.ToSlash(filepath.Join(b.server.Prefix, "app")), level) + file
	}
	const insert = `INSERT INTO notes (body) VALUES (?)`
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, server, "app", path)
	want := []string{"first"}
	add := func(body string) {
		t.Helper()
		syncEach(t, server, "app", db, insert, body)
		want = append(want, body)
	}
	maintain := func(in time.Duration) {
		t.Helper()
		b.tick()
		if errs := server.MaintainAll(bg, time.Now().Add(in)); errs["app"] != nil {
			t.Fatal(errs["app"])
		}
		b.tick()
	}
	mustExec(t, db, `CREATE TABLE blobs (b BLOB)`)
	for range 6 { // MiB that do not compress
		mustExec(t, db, `INSERT INTO blobs VALUES (randomblob(1 << 20))`)
	}
	add("pruned segment 1")
	add("pruned segment 2")
	maintain(32 * 24 * time.Hour) // a new snapshot, and the history before it goes
	add("older snapshot 1")
	add("older snapshot 2")
	maintain(25 * time.Hour) // the newest snapshot
	add("newest snapshot")
	time.Sleep(5 * time.Millisecond)
	mid, wantMid := time.Now(), slices.Clone(want)
	time.Sleep(5 * time.Millisecond)
	before := replicaFiles(t, server)
	add("destroyed later")
	var segment string // of "destroyed later"
	for _, f := range replicaFiles(t, server) {
		if !slices.Contains(before, f) {
			segment = strings.Fields(f)[1]
		}
	}
	add("after it")
	shutdown(t, db, detach)
	before = replicaFiles(t, server)
	var snapshots []string
	for _, f := range before {
		if fields := strings.Fields(f); fields[0] == fmt.Sprint(litestream.SnapshotLevel) {
			snapshots = append(snapshots, fields[1])
		}
	}
	if len(snapshots) != 2 || segment == "" {
		t.Fatalf("snapshots %v, segment %q; want two and one", snapshots, segment)
	}

	b.tick()
	attack := put(t, c, bucket, b.server.Prefix+"/clock/x", []byte("x"))
	asOf := func(at time.Time, log *slog.Logger) *Manager {
		time.Sleep(time.Until(at)) // a real bucket's clock can be ahead
		cfg := b.recovery
		cfg.AsOf = at
		if log != nil {
			cfg.Logger = log
		}
		return newWith(t, cfg)
	}
	restored := func(m *Manager, at time.Time) ([]string, error) {
		out := filepath.Join(t.TempDir(), "restored.db")
		if err := m.RestoreAt(bg, "app", out, at); err != nil {
			return nil, err
		}
		return bodies(t, out), nil
	}
	check := func(step string) {
		t.Helper()
		m := asOf(attack, nil)
		if got, err := restored(m, time.Time{}); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: restored %v, %v; want %v", step, got, err, want)
		}
		if got, err := restored(m, mid); err != nil || !slices.Equal(got, wantMid) {
			t.Errorf("%s: restored to a moment %v, %v; want %v", step, got, err, wantMid)
		}
	}
	checkListing := func(step string) {
		t.Helper()
		if got := replicaFiles(t, asOf(attack, nil)); !slices.Equal(got, before) {
			t.Errorf("%s: the listing is\n%s\nwant\n%s", step, strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
	}

	if err := server.PurgeReplica(bg, "app"); err != nil {
		t.Fatal(err)
	}
	checkListing("deleted")
	check("deleted")
	m := asOf(attack, nil)
	if err := m.VerifyRestore(bg, "app"); err != nil {
		t.Errorf("VerifyRestore: %v", err)
	}
	if earliest, latest, err := m.RestoreWindow(bg, "app"); err != nil || !earliest.Before(latest) || !latest.Before(attack) {
		t.Errorf("RestoreWindow = %v, %v, %v; want one that ends before %v", earliest, latest, err, attack)
	}
	if tl, err := m.RestoreTimeline(bg, "app"); err != nil || len(tl.Points) != len(before) {
		t.Errorf("RestoreTimeline has %d points, %v; want %d", len(tl.Points), err, len(before))
	}
	if names, err := m.ReplicaNames(bg); err != nil || !slices.Contains(names, "app") {
		t.Errorf("ReplicaNames = %v, %v; want app among them", names, err)
	}

	// The server comes up on an empty disk.
	msgs := &messages{prefix: emptiedMsg}
	cfg := b.server
	cfg.Logger = slog.New(msgs)
	fresh := filepath.Join(t.TempDir(), "app.db")
	if err := newWith(t, cfg).RestoreIfMissing(bg, "app", fresh); err != nil {
		t.Errorf("RestoreIfMissing: %v", err)
	}
	if got := msgs.levels(); !slices.Equal(got, []slog.Level{slog.LevelWarn}) {
		t.Errorf("RestoreIfMissing of an emptied replica logged %v, want one warning", got)
	}

	// Another database's snapshot over the newest one and up to the last
	// TXID, and garbage over a segment.
	foreign := foreignSnapshot(t)
	put(t, c, bucket, key(litestream.SnapshotLevel, snapshots[1]), foreign)
	put(t, c, bucket, key(litestream.SnapshotLevel, ltx.FormatFilename(1, 0xffff)), foreign)
	put(t, c, bucket, key(0, segment), []byte("garbage"))
	if got, err := restored(newWith(t, b.server), time.Time{}); err != nil || !slices.Equal(got, []string{"attacker"}) {
		t.Errorf("a plain restore after the attack = %v, %v; want the attacker's row", got, err)
	}
	checkListing("falsified")
	check("falsified")
	b.tick()
	late := put(t, c, bucket, b.server.Prefix+"/clock/x", []byte("x"))
	replaced := &messages{prefix: "backup: objects had been replaced"}
	replicaFiles(t, asOf(late, slog.New(replaced)))
	if got := replaced.levels(); len(got) != 2 {
		t.Errorf("AsOf after the attack logged %d warnings of replaced objects, want one for each level", len(got))
	}

	if err := server.PurgeReplica(bg, "app"); err != nil {
		t.Fatal(err)
	}
	db, detach = replicated(t, server, "app", fresh)
	shutdown(t, db, detach)
	checkListing("started empty")
	check("started empty")

	// destroy deletes the version of a key that was current before the attack.
	destroy := func(key string, bypass bool) error {
		t.Helper()
		for _, v := range versionsOf(t, c, bucket, key) {
			if v.at.Before(attack) {
				in := &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(v.id)}
				if bypass {
					in.BypassGovernanceRetention = aws.Bool(true)
				}
				_, err := c.DeleteObject(bg, in)
				return err
			}
		}
		t.Fatalf("%s has no version from before the attack", key)
		return nil
	}
	newest := key(litestream.SnapshotLevel, snapshots[1])
	if b.locked {
		for _, bypass := range []bool{false, true} {
			if err := destroy(newest, bypass); err == nil {
				t.Errorf("the locked bucket let a version be destroyed (bypass %v)", bypass)
			} else {
				t.Logf("destroying a locked version (bypass %v): %v", bypass, err)
			}
		}
		checkListing("not destroyed")
		check("not destroyed")
	} else {
		if err := destroy(newest, false); err != nil {
			t.Fatal(err)
		}
		check("newest snapshot destroyed")
		if err := destroy(key(0, segment), false); err != nil {
			t.Fatal(err)
		}
		m := asOf(attack, nil)
		if got, err := restored(m, time.Time{}); err == nil || !strings.Contains(err.Error(), "non-contiguous") {
			t.Errorf("a restore over a destroyed segment = %v, %v; want an error that names the gap", got, err)
		}
		if got, err := restored(m, mid); err != nil || !slices.Equal(got, wantMid) {
			t.Errorf("a restore to before the gap = %v, %v; want %v", got, err, wantMid)
		}
	}

	if b.readOnly {
		rc := rawS3(t, asOf(attack, nil))
		probe := b.server.Prefix + "/clock/x"
		if err := putObject(rc, bucket, probe, []byte("y")); errorCode(err) != "AccessDenied" {
			t.Errorf("the recovery key writes an object: %v, want AccessDenied", err)
		}
		if _, err := rc.DeleteObject(bg, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(probe)}); errorCode(err) != "AccessDenied" {
			t.Errorf("the recovery key deletes an object: %v, want AccessDenied", err)
		}
		id := versionsOf(t, c, bucket, probe)[0].id
		if _, err := rc.DeleteObject(bg, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(probe), VersionId: aws.String(id)}); errorCode(err) != "AccessDenied" {
			t.Errorf("the recovery key destroys a version: %v, want AccessDenied", err)
		}
	}
}

// foreignSnapshot is a snapshot of a database with the row "attacker".
func foreignSnapshot(t *testing.T) []byte {
	t.Helper()
	m := newManager(t)
	path := filepath.Join(t.TempDir(), "other.db")
	db := openApp(t, m, path)
	mustExec(t, db, `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`)
	mustExec(t, db, `INSERT INTO notes (body) VALUES ('attacker')`)
	detach, err := m.Attach(bg, "app", path)
	if err != nil {
		t.Fatal(err)
	}
	waitForAttachSnapshot(m, "app")
	shutdown(t, db, detach)
	client := m.newClient("app")
	itr, err := client.LTXFiles(bg, litestream.SnapshotLevel, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := listAll(itr)
	if err != nil || len(infos) == 0 {
		t.Fatalf("snapshots %v, %v", infos, err)
	}
	rc, err := client.OpenLTXFile(bg, infos[0].Level, infos[0].MinTXID, infos[0].MaxTXID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAsOfAfterAStolenKey(t *testing.T) {
	t.Parallel()
	t.Run("versioned", func(t *testing.T) {
		t.Parallel()
		b := newVersionedS3(t, nil)
		testStolenKey(t, attackedBucket{server: b.cfg, recovery: b.cfg, tick: b.tick})
	})
	t.Run("locked", func(t *testing.T) {
		t.Parallel()
		b := newVersionedS3(t, lockS3)
		recovery := b.cfg
		recovery.AccessKeyID = "reader"
		testStolenKey(t, attackedBucket{server: b.cfg, recovery: recovery, readOnly: true, locked: true, tick: b.tick})
	})
}

// lockS3 stands in for what gofakes3 lacks: it refuses to destroy a version,
// as Object Lock does, and every write of the access key "reader".
func lockS3(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := r.Method != http.MethodGet && r.Method != http.MethodHead
		if r.Method == http.MethodDelete && r.URL.Query().Has("versionId") || write && strings.Contains(r.Header.Get("Authorization"), "Credential=reader/") {
			refuseS3(w, http.StatusForbidden, "AccessDenied")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func refuseS3(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0"?><Error><Code>`+code+`</Code></Error>`)
}

// versionPages is gofakes3 behind a handler that asks every version listing
// for size entries a page, and counts the listings.
type versionPages struct {
	size     string
	listings atomic.Int32
}

func (p *versionPages) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.Method == http.MethodGet && q.Has("versions") {
			p.listings.Add(1)
			q.Set("max-keys", p.size)
			r.URL.RawQuery = q.Encode()
		}
		next.ServeHTTP(w, r)
	})
}

// A key's state is its newest version or marker before AsOf, wherever the
// pages of the listing part its versions, and a version and a marker of one
// second are told apart by which one is current.
func TestAsOfState(t *testing.T) {
	t.Parallel()
	for _, size := range []string{"1", "2", "3", "1000"} {
		t.Run(size, func(t *testing.T) {
			t.Parallel()
			pages := &versionPages{size: size}
			b := newVersionedS3(t, pages.wrap)
			c := rawS3(t, newWith(t, b.cfg))
			file := func(n ltx.TXID) string { return "p/app/0000/" + ltx.FormatFilename(n, n) }
			write := func(n ltx.TXID, body string) time.Time { return put(t, c, "lith", file(n), []byte(body)) }
			drop := func(n ltx.TXID) { remove(t, c, "lith", file(n)) }

			write(1, "1a") // one version
			write(2, "2a") // four versions with a marker between
			first := write(3, "3a")
			drop(3) // written and deleted in one second
			write(4, "4a")
			drop(4)
			write(4, "4b") // deleted and written again in one second, and current since
			write(9, "9a")
			put(t, c, "lith", "p/app/0000/stray", []byte("no LTX file"))
			b.tick()
			second := write(2, "2b")
			drop(2)
			b.tick()
			write(2, "2c")
			third := write(5, "5a") // added
			b.tick()
			write(1, "1b") // overwritten
			fourth := write(2, "2d")

			state := func(asOf time.Time, seek ltx.TXID) string {
				t.Helper()
				cfg := b.cfg
				cfg.AsOf = asOf
				client := newWith(t, cfg).newClient("app")
				itr, err := client.LTXFiles(bg, 0, seek, false)
				if err != nil {
					t.Fatal(err)
				}
				infos, err := listAll(itr)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, i := range infos {
					rc, err := client.OpenLTXFile(bg, 0, i.MinTXID, i.MaxTXID, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(rc)
					rc.Close()
					if err != nil || int64(len(body)) != i.Size {
						t.Fatalf("read %v: %q, %v", i, body, err)
					}
					got = append(got, string(body))
				}
				return strings.Join(got, " ")
			}
			for _, tt := range []struct {
				asOf time.Time
				seek ltx.TXID
				want string
			}{
				{first, 0, ""},
				{second, 0, "1a 2a 4b 9a"},
				{second.Add(999 * time.Millisecond), 0, "1a 2a 4b 9a"}, // AsOf is cut to its second
				{third, 0, "1a 4b 9a"},
				{fourth, 0, "1a 2c 4b 5a 9a"},
				{fourth, 4, "4b 5a 9a"},
				{fourth.Add(time.Second), 0, "1b 2d 4b 5a 9a"},
			} {
				if got := state(tt.asOf, tt.seek); got != tt.want {
					t.Errorf("as of %v from %d: %q, want %q", tt.asOf.Sub(first), tt.seek, got, tt.want)
				}
			}
			if size == "1" && pages.listings.Load() < 50 {
				t.Errorf("%d listings; want them split over pages", pages.listings.Load())
			}
		})
	}
}

func TestAsOfReplicaNames(t *testing.T) {
	t.Parallel()
	b := newVersionedS3(t, (&versionPages{size: "2"}).wrap)
	c := rawS3(t, newWith(t, b.cfg))
	var at time.Time
	for _, key := range []string{"p/a/0000/x", "p/a/0009/y", "p/b/0000/x", "p/purged/0000/x", "p/stray", "q/c/0000/x"} {
		at = put(t, c, "lith", key, []byte("x"))
	}
	remove(t, c, "lith", "p/purged/0000/x")
	b.cfg.AsOf = at.Add(time.Second)
	got, err := newWith(t, b.cfg).ReplicaNames(bg)
	if err != nil || !slices.Equal(got, []string{"a", "b", "purged"}) {
		t.Errorf("ReplicaNames = %v, %v; want a, b and purged", got, err)
	}
}

// With AsOf set nothing writes to the bucket, and the error says what to
// unset.
func TestAsOfRefusesToWrite(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	b := newVersionedS3(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writes.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, newWith(t, b.cfg), "app", path)
	shutdown(t, db, detach)
	b.tick()
	b.tick()
	at := put(t, rawS3(t, newWith(t, b.cfg)), "lith", "clock", []byte("x"))
	writes.Store(0)

	msgs := &messages{prefix: "backup: no maintenance runs"}
	b.cfg.AsOf, b.cfg.asOfVar, b.cfg.Logger = at, "APP_BACKUP_AS_OF", slog.New(msgs)
	m := newWith(t, b.cfg)
	for op, call := range map[string]func() error{
		"Attach": func() error {
			_, err := m.Attach(bg, "app", path)
			return err
		},
		"RestoreIfMissing":                       func() error { return m.RestoreIfMissing(bg, "app", filepath.Join(t.TempDir(), "new.db")) },
		"RestoreIfMissing of a file that exists": func() error { return m.RestoreIfMissing(bg, "app", path) },
		"PurgeReplica":                           func() error { return m.PurgeReplica(bg, "app") },
		"MaintainAll":                            func() error { return m.MaintainAll(bg, time.Now())[""] },
		"the pruning of a replica not attached": func() error {
			return m.maintainNames(bg, time.Now().Add(100*24*time.Hour), []string{"app"}, 1, 0)["app"]
		},
		"abortUploads": func() error {
			_, err := m.abortUploads(bg, "app", -1)
			return err
		},
		"WriteLTXFile": func() error {
			_, err := m.newClient("app").WriteLTXFile(bg, 0, 1, 1, strings.NewReader("x"))
			return err
		},
		"DeleteLTXFiles": func() error {
			return m.newClient("app").DeleteLTXFiles(bg, []*ltx.FileInfo{{MinTXID: 1, MaxTXID: 1}})
		},
		"DeleteAll": func() error { return m.newClient("app").DeleteAll(bg) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "unset the environment variable APP_BACKUP_AS_OF") {
			t.Errorf("%s = %v, want an error that says what to unset", op, err)
		}
	}
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	m.RunMaintenanceLoop(ctx, MaintenanceOptions{Interval: time.Millisecond, Names: func(context.Context) ([]string, error) { return []string{"app"}, nil }})
	if ctx.Err() != nil || !slices.Equal(msgs.levels(), []slog.Level{slog.LevelError}) {
		t.Errorf("RunMaintenanceLoop ended with %v after logging %v, want one error at once", ctx.Err(), msgs.levels())
	}
	if n := len(m.Status()); n != 0 {
		t.Errorf("%d replicas attached, want none", n)
	}
	if n := writes.Load(); n != 0 {
		t.Errorf("%d writing requests reached the bucket, want none", n)
	}

	b.cfg.asOfVar = ""
	if _, err := newWith(t, b.cfg).Attach(bg, "app", path); err == nil || !strings.Contains(err.Error(), "unset Config.AsOf") {
		t.Errorf("Attach with a Config set in code = %v, want an error that names the field", err)
	}
}

func TestAsOfConfig(t *testing.T) {
	past := time.Date(2026, 12, 22, 4, 10, 0, 0, time.UTC)
	for _, cfg := range []Config{
		{AsOf: past},
		{Dir: t.TempDir(), AsOf: past},
		{Bucket: "b", AsOf: time.Now().Add(time.Hour)},
	} {
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "AsOf") {
			t.Errorf("New(%+v) = %v, want an error about AsOf", cfg, err)
		}
	}
	t.Setenv("APP_BACKUP_BUCKET", "b")
	t.Setenv("APP_BACKUP_AS_OF", "2026-12-22T05:10:00+01:00")
	cfg, err := ConfigFromEnv("APP_BACKUP_")
	if err != nil || !cfg.AsOf.Equal(past) || cfg.asOfVar != "APP_BACKUP_AS_OF" {
		t.Errorf("ConfigFromEnv = %v from %q, %v; want %v", cfg.AsOf, cfg.asOfVar, err, past)
	}
	t.Setenv("APP_BACKUP_AS_OF", "2026-12-22 04:10")
	if _, err := ConfigFromEnv("APP_BACKUP_"); err == nil || !strings.Contains(err.Error(), "APP_BACKUP_AS_OF") {
		t.Errorf("ConfigFromEnv with a bad time = %v, want an error naming the variable", err)
	}
}

// RestoreIfMissing is silent on a name never replicated, and where the key
// may not list versions or the provider has none.
func TestRestoreIfMissingWarnsOnlyOfAnEmptiedReplica(t *testing.T) {
	t.Parallel()
	var refuse atomic.Int32
	b := newVersionedS3(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status := int(refuse.Load()); status != 0 && r.URL.Query().Has("versions") {
				code := map[int]string{http.StatusForbidden: "AccessDenied", http.StatusNotImplemented: "NotImplemented"}[status]
				refuseS3(w, status, code)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	warnings := func(name string) int {
		t.Helper()
		msgs := &messages{}
		cfg := b.cfg
		cfg.Logger = slog.New(msgs)
		path := filepath.Join(t.TempDir(), "app.db")
		if err := newWith(t, cfg).RestoreIfMissing(bg, name, path); err != nil {
			t.Fatalf("RestoreIfMissing: %v", err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("RestoreIfMissing made a file")
		}
		n := 0
		for _, l := range msgs.levels() {
			if l > slog.LevelDebug {
				n++
			}
		}
		return n
	}
	m := newWith(t, b.cfg)
	db, detach := replicated(t, m, "app", filepath.Join(t.TempDir(), "app.db"))
	shutdown(t, db, detach)
	if err := m.PurgeReplica(bg, "app"); err != nil {
		t.Fatal(err)
	}
	if n := warnings("app"); n != 1 {
		t.Errorf("an emptied replica logged %d lines, want one", n)
	}
	if n := warnings("new"); n != 0 {
		t.Errorf("a name never replicated logged %d lines, want none", n)
	}
	for _, status := range []int32{http.StatusForbidden, http.StatusNotImplemented} {
		refuse.Store(status)
		if n := warnings("app"); n != 0 {
			t.Errorf("a listing refused with %d logged %d lines, want none", status, n)
		}
	}
}

// The client of AsOf takes a body of any length in any time, and gives up on
// a server that goes silent.
func TestAsOfClientStalls(t *testing.T) {
	t.Parallel()
	const stall = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/no-headers" {
			<-r.Context().Done()
			return
		}
		for range 10 {
			_, _ = io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(stall / 5)
		}
		if r.URL.Path == "/stops" {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	client := asOfHTTPClient(stall)
	get := func(path string) (string, error) {
		ctx, cancel := context.WithTimeout(bg, 20*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			return "", err
		}
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return string(body), err
	}
	if body, err := get("/slow"); err != nil || len(body) != 10 {
		t.Errorf("a slow body of twice the stall = %q, %v; want all of it", body, err)
	}
	for _, path := range []string{"/no-headers", "/stops"} {
		start := time.Now()
		if _, err := get(path); err == nil || time.Since(start) > 10*time.Second {
			t.Errorf("%s ended after %v with %v, want an error soon", path, time.Since(start), err)
		}
	}

	cfg := Config{Bucket: "b", Endpoint: srv.URL, Region: "us-east-1", AsOf: time.Now().Add(-time.Hour)}
	if c := rawS3(t, newWith(t, cfg)).Options().HTTPClient.(*http.Client); c.Timeout != 0 {
		t.Errorf("the client of AsOf cuts a request off after %v, want no limit", c.Timeout)
	}
}

// Two versions of one size with other ETags may be one upload sent twice, as
// ETags are no digests under SSE-KMS: the warning says so.
func TestAsOfWarnsOfVersionsOfOneSize(t *testing.T) {
	t.Parallel()
	b := newVersionedS3(t, nil)
	m := newWith(t, b.cfg)
	db, detach := replicated(t, m, "app", filepath.Join(t.TempDir(), "app.db"))
	syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES ('a')`)
	shutdown(t, db, detach)
	c := rawS3(t, m)
	seg := levelFiles(t, m.newClient("app"), 0)[0]
	key := s3KeyPrefix("p/app", 0) + ltx.FormatFilename(seg.MinTXID, seg.MaxTXID)
	b.tick()
	warned := func(size int64) (same, other int) {
		t.Helper()
		put(t, c, "lith", key, make([]byte, size))
		b.tick()
		cfg := b.cfg
		cfg.AsOf = put(t, c, "lith", "clock", []byte("x"))
		again, replaced := &messages{prefix: "backup: objects had been written again"}, &messages{prefix: "backup: objects had been replaced"}
		for _, log := range []*messages{again, replaced} {
			cfg.Logger = slog.New(log)
			levelFiles(t, newWith(t, cfg).newClient("app"), 0)
		}
		return len(again.levels()), len(replaced.levels())
	}
	if same, other := warned(seg.Size); same != 1 || other != 0 {
		t.Errorf("one size: %d and %d warnings, want 1 and 0", same, other)
	}
	if same, other := warned(seg.Size + 1); same != 0 || other != 1 {
		t.Errorf("another size: %d and %d warnings, want 0 and 1", same, other)
	}
}

// version_from is the newest version left, which a listing by position has
// at its end, or says that there may be newer ones.
func TestEmptiedReplicaNamesItsNewestVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pages int
		key   string
		page  int // whose version it names
	}{{1, "version_from", 1}, {3, "version_from", 3}, {emptiedPages + 2, "version_from_or_later", emptiedPages}} {
		at := func(page int) string {
			return time.Date(2026, 1, page, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/xml")
			if !q.Has("versions") {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
				return
			}
			if !strings.Contains(q.Get("prefix"), "/0000/") {
				_, _ = io.WriteString(w, `<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`)
				return
			}
			page := 1
			_, _ = fmt.Sscan(q.Get("key-marker"), &page)
			fmt.Fprintf(w, `<ListVersionsResult><IsTruncated>%v</IsTruncated><NextKeyMarker>%d</NextKeyMarker><Version><Key>k</Key><VersionId>v</VersionId><LastModified>%s</LastModified></Version></ListVersionsResult>`,
				page < tc.pages, page+1, at(page))
		}))
		msgs := &messages{prefix: emptiedMsg}
		m := newWith(t, Config{Bucket: "lith", Endpoint: srv.URL, Region: "us-east-1", ForcePathStyle: true, AccessKeyID: "test", SecretAccessKey: "test", Logger: slog.New(msgs)})
		m.warnIfEmptied(bg, "app")
		srv.Close()
		if len(msgs.got) != 1 {
			t.Fatalf("%d pages: %d warnings, want one", tc.pages, len(msgs.got))
		}
		found := false
		msgs.got[0].Attrs(func(a slog.Attr) bool {
			found = found || a.Key == tc.key && a.Value.String() == at(tc.page)
			return true
		})
		if !found {
			t.Errorf("%d pages: no %s=%s in %v", tc.pages, tc.key, at(tc.page), msgs.got[0])
		}
	}
}

// A version gone since it was listed is a missing file to Litestream.
func TestAsOfOpenOfAGoneVersion(t *testing.T) {
	t.Parallel()
	b := newVersionedS3(t, nil)
	m := newWith(t, b.cfg)
	db, detach := replicated(t, m, "app", filepath.Join(t.TempDir(), "app.db"))
	shutdown(t, db, detach)
	b.tick()
	c := rawS3(t, m)
	cfg := b.cfg
	cfg.AsOf = put(t, c, "lith", "clock", []byte("x"))
	client := newWith(t, cfg).newClient("app")
	snap := levelFiles(t, client, litestream.SnapshotLevel)[0]
	key := s3KeyPrefix("p/app", litestream.SnapshotLevel) + ltx.FormatFilename(snap.MinTXID, snap.MaxTXID)
	for _, v := range versionsOf(t, c, "lith", key) {
		if _, err := c.DeleteObject(bg, &s3.DeleteObjectInput{Bucket: aws.String("lith"), Key: aws.String(key), VersionId: aws.String(v.id)}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := client.OpenLTXFile(bg, snap.Level, snap.MinTXID, snap.MaxTXID, 0, 0)
	if !errors.Is(err, os.ErrNotExist) || errorCode(err) == "" {
		t.Errorf("OpenLTXFile = %v, want os.ErrNotExist with S3's code", err)
	}
}

// Package backup replicates SQLite databases to S3-compatible storage with
// Litestream, embedded in the process. It is a module of its own so that
// projects without it never pull in Litestream's dependencies.
//
// A Manager replicates every database attached to it, each under a name: its
// key prefix in the bucket, such as an account ID. Without a bucket (or Dir)
// the Manager is disabled and does nothing, so development runs without
// credentials.
//
// Start each database in this order:
//
//  1. RestoreIfMissing, before the database is opened. Opening creates an
//     empty file, and a restore that finds a file does nothing.
//  2. Open the database. While the Manager is enabled its write connection
//     sets PRAGMA wal_autocheckpoint=0 (see WALAutocheckpoint) and leaves
//     checkpoints to Litestream, which makes them at positions it has
//     replicated, and keeps the WAL past its last close
//     (SQLITE_FCNTL_PERSIST_WAL). lith's sqlite.Open does both with
//     sqlite.CheckpointExternal. Without Litestream the WAL would grow
//     without bound, so keep SQLite's default then.
//  3. Attach. It returns once the first sync has reached the replica.
//
// Run RunMaintenanceLoop and RunVerifyLoop once per process. An incident at
// the storage provider fails every replica at once and usually passes by
// itself, so RunVerifyLoop retries a failed verification before it reports,
// and reports once per run: alert on its OnFail, not on each failure.
//
// A restore reads the newest snapshot and every WAL segment since, a file
// per second of writes. It downloads them with 4 connections and merges
// them 32 at a time, in a directory beside its output, so what it holds
// does not grow with their number; it needs disk for them and the restored
// file. A killed restore's directory goes with the next restore beside it
// once untouched for six hours. A replica with Litestream v0.3 generations
// restores through Litestream's own restore, which picks the newer format.
// VerifyRestore logs every outcome, also a restore cut off. To keep a
// restore out of the server's memory, run VerifyOnce from a command that a
// timer starts, with a memory limit of its own, in place of RunVerifyLoop.
//
// Both loops cover the attached replicas. An app that attaches its tenants
// on demand passes its account list as VerifyOptions.Names, so every tenant
// is verified, and as MaintenanceOptions.Names, so every tenant's history
// older than the retention window is pruned, attached or not. A tenant not
// attached gets no snapshot, since nothing changed while it was not; Attach
// writes one in the background when it is due.
//
// Litestream writes each WAL segment to the directory beside the database
// (MetaPath) before the replica uploads it. An attached replica removes the
// uploaded ones from there every 15 s once they are Config.LocalL0Retention
// old (5 minutes), and keeps the newest, so that directory holds minutes of
// writes. A segment the replica has not uploaded stays: a replica that
// cannot reach its storage keeps every write since, on the server's disk.
// Watch <namespace>_backup_replica_local_l0_bytes.
//
// Stop in this order: drain HTTP and the writer, so every accepted write is
// in the file, and end the reads; call detach with a live context (the
// signal's context is already cancelled); then close the database, without
// a checkpoint of the application's own. detach has Litestream checkpoint
// the WAL and start it over, which Litestream records, then makes the final
// sync. The close keeps that WAL of one frame, so the next Attach finds the
// database where the final sync left it and uploads nothing for a database
// that did not change, and the next open has no frames to read from the
// WAL. A WAL deleted at the close, or emptied by PRAGMA
// wal_checkpoint(TRUNCATE) after detach, leaves Litestream no way to tell,
// and the next Attach uploads the whole database as a new LTX file. A WAL
// closed with its frames, as a read transaction open during detach leaves
// it (detach logs a warning then), costs memory instead: SQLite's recovery
// at the next open counts every frame since the WAL last started over as
// not yet checkpointed, and a connection, the writer's too, reads those
// pages from the WAL into its page cache instead of through the memory map,
// and keeps them until another connection commits after Litestream's next
// checkpoint. The process's stop timeout (systemd TimeoutStopSec) must
// cover the drain, the checkpoint and the final sync: killed mid-sync, the
// replica trails the file.
//
// Litestream opens the database with modernc.org/sqlite, so the application
// must use it too: two SQLite copies in one process break each other's locks.
// Only one process may replicate a database at a time. Pruning relies on it:
// with one replicating process the positions in a replica only grow, so the
// pruning of a replica not attached is safe beside an Attach of it. A
// second writer, or a prefix and name reused for another database, resets
// the positions, and then any pruning is unsafe, attached or not.
//
// To swap a database for another file, such as a restored one, stop it and
// leave its Litestream directory (MetaPath) in place: Attach then uploads a
// full image, and the replica keeps its older history. A directory moved
// aside and put back later can hold positions the replica has since given
// to the other file. Attach compares the newest file the two share and, when
// it differs, logs a warning and uploads a full image too; so it does for a
// directory the replica no longer leads up to, as after a purge. One case
// passes unnoticed: a purged or replaced replica whose new history ends
// exactly where the directory's files begin.
//
// An upload of 5 MiB or more to S3 goes up in parts, and one cut off (a
// snapshot that detach cancels, a crash) can leave its parts in the bucket,
// unlisted as objects. The Manager aborts the upload of a snapshot cut off
// by detach, shutdown or Config.SnapshotTimeout, best effort, before the
// name can be attached again, and PurgeReplica aborts every one under the name
// before it deletes, so an erasure leaves nothing. A provider that does not
// implement ListMultipartUploads gets none aborted, logged once. As a
// backstop, give the bucket a lifecycle rule that aborts incomplete
// multipart uploads after a day where the provider supports one.
package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/file"
	"github.com/benbjohnson/litestream/s3"
	"github.com/superfly/ltx"
)

// Policy defaults. RetentionWindow is also the point-in-time recovery floor:
// nothing older is restorable.
const (
	DefaultRetentionWindow     = 30 * 24 * time.Hour
	DefaultSnapshotInterval    = 24 * time.Hour
	DefaultMaintenanceInterval = time.Hour
	DefaultVerifyInterval      = 24 * time.Hour
	DefaultSnapshotTimeout     = 10 * time.Minute

	// DefaultPurgeSettle covers the few seconds Infomaniak's S3 over Swift
	// (s3.pub2) was seen to list late.
	DefaultPurgeSettle = 15 * time.Second

	// DefaultLocalL0Retention is Litestream's own: how long a WAL segment
	// stays in the local directory after it reached the replica.
	DefaultLocalL0Retention = litestream.DefaultL0Retention

	// DefaultMonitorInterval is Litestream's own.
	DefaultMonitorInterval = litestream.DefaultMonitorInterval
)

// The bounds of Config.MonitorInterval: a shorter one costs CPU and gains
// little, since the replica uploads once a second at most.
const (
	minMonitorInterval = 100 * time.Millisecond
	maxMonitorInterval = time.Minute
)

var (
	// ErrNothingToRestore means nothing was ever replicated under the name,
	// or nothing at or before the requested time.
	ErrNothingToRestore = errors.New("backup: nothing to restore")
	// ErrDisabled is returned by the operations that need a replica (Restore,
	// RestoreAt, RestoreWindow, RestoreTimeline, VerifyRestore) when the
	// Manager is disabled.
	ErrDisabled = errors.New("backup: not configured")
)

// Config says where replicas go: set Bucket for S3, or Dir for a local
// directory (a mounted volume, or tests). With neither, the Manager is
// disabled.
type Config struct {
	Bucket          string
	Endpoint        string // empty for AWS; set for other S3-compatible services
	Region          string
	AccessKeyID     string // empty: the AWS default credential chain
	SecretAccessKey string
	ForcePathStyle  bool // most S3-compatible services other than AWS need it

	// ContentMD5 has Litestream send a Content-MD5 header with every upload
	// it makes in a single PutObject: those smaller than the part size of 5
	// MiB, and those of exactly 5 MiB. A provider that enforces S3 Object
	// Lock rules refuses an upload without Content-MD5 or an x-amz-checksum
	// header. Larger uploads go up in parts through the SDK's upload
	// manager, which never sends Content-MD5 on a part: with an Endpoint
	// the parts carry no checksum at all, and on AWS (no Endpoint) each
	// carries the SDK's CRC32. A provider that wants a checksum on each
	// part too refuses the larger uploads to an Endpoint: ContentMD5 covers
	// snapshots and WAL segments of up to 5 MiB. DeleteObjects carries a
	// Content-MD5 with or without it.
	ContentMD5 bool

	Dir string

	// Prefix goes in front of every replica's name, so that deployments can
	// share a bucket.
	Prefix string

	// Zero means DefaultRetentionWindow and DefaultSnapshotInterval.
	RetentionWindow  time.Duration
	SnapshotInterval time.Duration

	// SnapshotTimeout bounds the snapshot Attach starts in the background
	// when one is due; zero means DefaultSnapshotTimeout.
	SnapshotTimeout time.Duration

	// LocalL0Retention is how long a WAL segment stays in the directory
	// beside the database (MetaPath) once it has reached the replica; zero
	// means DefaultLocalL0Retention. A segment not uploaded yet stays, and so
	// does the newest, which Litestream reads.
	LocalL0Retention time.Duration

	// MonitorInterval is how often Litestream checks an attached database for
	// new commits, an idle one too; zero means DefaultMonitorInterval (1 s),
	// and New takes 100 ms to 1 minute. A longer one saves CPU where hundreds
	// of databases sit idle. Commits then reach the replica up to that much
	// later, plus about a second and the upload, so a server lost with its
	// disk loses that many more seconds of writes. A killed process whose
	// disk survives loses none: the next Attach uploads them. One WAL segment
	// holds the commits of one interval, so a restore to a moment lands up to
	// an interval before it.
	MonitorInterval time.Duration

	// PurgeSettle is how long PurgeReplica waits after its deletes before
	// it lists an S3 replica again, deleting what the listing shows, and
	// between two more listings while one shows objects. Zero means
	// DefaultPurgeSettle. A provider whose listings lag its writes, such as
	// S3 over OpenStack Swift (Infomaniak's s3.pub2), can leave an object
	// written just before the purge out of the first listing; AWS S3 and
	// Infomaniak's native S3 (s3.gva2) list every object at once, and a
	// millisecond will do.
	PurgeSettle time.Duration

	// AsOf, if set, makes the Manager read the bucket as it was just before
	// that second, from object versions and delete markers: what was deleted,
	// overwritten or added since does not count. It is for recovery after a
	// stolen key emptied or falsified a replica on a versioned or locked S3
	// bucket. Restore, RestoreAt, RestoreWindow, RestoreTimeline,
	// VerifyRestore, VerifyOnce and ReplicaNames work, and nothing is
	// written: Attach, RestoreIfMissing, PurgeReplica and maintenance fail,
	// so an app does not start with it. Give the first second of the attack
	// by the bucket's LastModified times, not the server's clock; New takes
	// no moment in the future.
	//
	// It needs s3:ListBucketVersions and s3:GetObjectVersion: give them to a
	// key the server does not have. A version deleted outright is gone, and
	// generations of Litestream v0.3 are not read. ReplicaNames lists every
	// name with a version or delete marker left, purged ones too.
	AsOf    time.Time
	asOfVar string // the environment variable ConfigFromEnv read it from

	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// redacted returns c without the secret key, as a type without methods.
func (c Config) redacted() any {
	type config Config
	if c.SecretAccessKey != "" {
		c.SecretAccessKey = "REDACTED"
	}
	c.Logger = nil
	return config(c)
}

// String keeps the secret key out of the log.
func (c Config) String() string { return fmt.Sprintf("%+v", c.redacted()) }

// GoString is String, so that %#v does not print the secret key either.
func (c Config) GoString() string { return c.String() }

// MarshalJSON keeps the secret key out of a struct that is logged as JSON.
func (c Config) MarshalJSON() ([]byte, error) { return json.Marshal(c.redacted()) }

// LogValue keeps the secret key out of the log.
func (c Config) LogValue() slog.Value { return slog.AnyValue(c.redacted()) }

// ConfigFromEnv reads a Config from the environment variables prefix plus
// BUCKET, ENDPOINT, REGION, ACCESS_KEY_ID, SECRET_ACCESS_KEY,
// FORCE_PATH_STYLE and CONTENT_MD5 (bools), DIR, PREFIX, RETENTION,
// SNAPSHOT_INTERVAL, SNAPSHOT_TIMEOUT, LOCAL_L0_RETENTION, MONITOR_INTERVAL
// and PURGE_SETTLE (durations such as 720h), and AS_OF (RFC 3339, such as
// 2026-12-22T04:10:00Z). With prefix "BACKUP_" the bucket is BACKUP_BUCKET.
func ConfigFromEnv(prefix string) (Config, error) {
	env := func(k string) string { return os.Getenv(prefix + k) }
	cfg := Config{
		Bucket:          env("BUCKET"),
		Endpoint:        env("ENDPOINT"),
		Region:          env("REGION"),
		AccessKeyID:     env("ACCESS_KEY_ID"),
		SecretAccessKey: env("SECRET_ACCESS_KEY"),
		Dir:             env("DIR"),
		Prefix:          env("PREFIX"),
	}
	var err error
	for _, b := range []struct {
		key string
		dst *bool
	}{{"FORCE_PATH_STYLE", &cfg.ForcePathStyle}, {"CONTENT_MD5", &cfg.ContentMD5}} {
		if v := env(b.key); v != "" {
			if *b.dst, err = strconv.ParseBool(v); err != nil {
				return Config{}, fmt.Errorf("backup: %s%s: %w", prefix, b.key, err)
			}
		}
	}
	for _, d := range []struct {
		key string
		dst *time.Duration
	}{{"RETENTION", &cfg.RetentionWindow}, {"SNAPSHOT_INTERVAL", &cfg.SnapshotInterval}, {"SNAPSHOT_TIMEOUT", &cfg.SnapshotTimeout}, {"LOCAL_L0_RETENTION", &cfg.LocalL0Retention}, {"MONITOR_INTERVAL", &cfg.MonitorInterval}, {"PURGE_SETTLE", &cfg.PurgeSettle}} {
		if v := env(d.key); v != "" {
			if *d.dst, err = time.ParseDuration(v); err != nil {
				return Config{}, fmt.Errorf("backup: %s%s: %w", prefix, d.key, err)
			}
		}
	}
	if v := env("AS_OF"); v != "" {
		if cfg.AsOf, err = time.Parse(time.RFC3339, v); err != nil {
			return Config{}, fmt.Errorf("backup: %sAS_OF: %w", prefix, err)
		}
		cfg.asOfVar = prefix + "AS_OF"
	}
	return cfg, nil
}

// Manager owns replication for the process. Its methods are safe for
// concurrent use.
type Manager struct {
	cfg              Config
	enabled          bool
	retentionWindow  time.Duration
	snapshotInterval time.Duration
	snapshotTimeout  time.Duration
	localL0Retention time.Duration
	localL0Interval  time.Duration
	purgeSettle      time.Duration
	tuneDB           func(*litestream.DB) // tests: shorter sync intervals
	log              *slog.Logger
	newClient        func(name string) litestream.ReplicaClient
	mpu              *multipartClient

	mu            sync.Mutex
	reserved      map[string]bool // names being attached or detached
	attached      map[string]*attachedDB
	verify        map[string]verifyResult
	maintenance   map[string]maintResult
	detachedMaint maintTotals
	pruning       map[string]bool // names not attached being pruned
	purgeSeq      uint64
	purges        map[string]uint64 // purgeSeq at a name's last purge: a verification that overlaps it keeps no result
}

// attachedDB pairs a replicating database with the lock that keeps a
// maintenance pass and detach from running on it at once.
type attachedDB struct {
	db       *litestream.DB
	deletes  *deleteCounter
	maint    sync.Mutex
	detached bool // set under maint by detach

	// work is the context of the snapshots and maintenance of the replica,
	// which detach cancels first, so that it waits for no upload; it waits
	// for Attach's background snapshot to stop on snapshotDone.
	work         context.Context
	stopWork     context.CancelFunc
	snapshotDone chan struct{}

	local localL0 // the WAL segments in the directory beside the database
}

type verifyResult struct {
	at  time.Time
	err error

	// From RunVerifyLoop's runs.
	attempts int
	retried  int
}

// New returns a Manager for cfg.
func New(cfg Config) (*Manager, error) {
	switch {
	case cfg.Bucket != "" && cfg.Dir != "":
		return nil, errors.New("backup: set Bucket or Dir, not both")
	case cfg.RetentionWindow < 0 || cfg.SnapshotInterval < 0 || cfg.SnapshotTimeout < 0 || cfg.LocalL0Retention < 0 || cfg.PurgeSettle < 0:
		return nil, errors.New("backup: negative retention window, snapshot interval, snapshot timeout, local L0 retention or purge settle")
	case cfg.MonitorInterval != 0 && (cfg.MonitorInterval < minMonitorInterval || cfg.MonitorInterval > maxMonitorInterval):
		return nil, fmt.Errorf("backup: monitor interval %v is not between %v and %v", cfg.MonitorInterval, minMonitorInterval, maxMonitorInterval)
	case !cfg.AsOf.IsZero() && cfg.Bucket == "":
		return nil, errors.New("backup: AsOf reads the versions of a bucket: set Bucket")
	case cfg.AsOf.After(time.Now()):
		return nil, fmt.Errorf("backup: AsOf %s is in the future", cfg.AsOf.Format(time.RFC3339))
	case checkPrefix(cfg.Prefix) != nil:
		return nil, checkPrefix(cfg.Prefix)
	}
	m := &Manager{
		cfg:              cfg,
		enabled:          cfg.Bucket != "" || cfg.Dir != "",
		retentionWindow:  orDefault(cfg.RetentionWindow, DefaultRetentionWindow),
		snapshotInterval: orDefault(cfg.SnapshotInterval, DefaultSnapshotInterval),
		snapshotTimeout:  orDefault(cfg.SnapshotTimeout, DefaultSnapshotTimeout),
		localL0Retention: orDefault(cfg.LocalL0Retention, DefaultLocalL0Retention),
		localL0Interval:  litestream.DefaultL0RetentionCheckInterval,
		purgeSettle:      orDefault(cfg.PurgeSettle, DefaultPurgeSettle),
		log:              cfg.Logger,
		reserved:         map[string]bool{},
		attached:         map[string]*attachedDB{},
		verify:           map[string]verifyResult{},
		maintenance:      map[string]maintResult{},
		pruning:          map[string]bool{},
		mpu:              &multipartClient{},
		purges:           map[string]uint64{},
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	switch {
	case cfg.Dir != "":
		m.newClient = m.fileClient
	case !cfg.AsOf.IsZero():
		m.newClient = m.asOfClient
	default:
		m.newClient = m.s3Client
	}
	m.mpu.newAPI = m.newMultipartAPI
	return m, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (m *Manager) s3Client(name string) litestream.ReplicaClient {
	c := s3.NewReplicaClient()
	c.Bucket = m.cfg.Bucket
	c.Path = path.Join(m.cfg.Prefix, name)
	c.Endpoint = m.cfg.Endpoint
	c.Region = m.cfg.Region
	c.AccessKeyID = m.cfg.AccessKeyID
	c.SecretAccessKey = m.cfg.SecretAccessKey
	c.ForcePathStyle = m.cfg.ForcePathStyle
	c.PutObjectContentMD5 = m.cfg.ContentMD5
	c.SetLogger(m.log)
	return c
}

func (m *Manager) fileClient(name string) litestream.ReplicaClient {
	c := file.NewReplicaClient(filepath.Join(m.cfg.Dir, filepath.FromSlash(path.Join(m.cfg.Prefix, name))))
	c.SetLogger(m.log)
	return c
}

// checkName accepts a single path element, so that no replica sits inside
// another's keys: a purge deletes everything under its name.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("backup: invalid replica name %q", name)
	}
	return nil
}

func checkPrefix(prefix string) error {
	if prefix != "" && (path.Clean(prefix) != prefix || path.IsAbs(prefix) ||
		prefix == "." || prefix == ".." || strings.HasPrefix(prefix, "../")) {
		return fmt.Errorf("backup: invalid prefix %q", prefix)
	}
	return nil
}

// Enabled reports whether the Manager replicates.
func (m *Manager) Enabled() bool { return m.enabled }

// RetentionWindow is how far back a restore can reach.
func (m *Manager) RetentionWindow() time.Duration { return m.retentionWindow }

// WALAutocheckpoint is the value for PRAGMA wal_autocheckpoint on the
// application's write connection: 0 while the Manager replicates, since
// Litestream then checkpoints, and SQLite's default of 1000 pages otherwise.
func (m *Manager) WALAutocheckpoint() int {
	if m.enabled {
		return 0
	}
	return 1000
}

// MetaPath is the directory Litestream keeps beside a replicated database
// (".<file>-litestream"). Remove it with the database, and the database's
// -wal and -shm files, when erasing one.
func MetaPath(dbPath string) string {
	dir, f := filepath.Split(dbPath)
	return filepath.Join(dir, "."+f+litestream.MetaDirSuffix)
}

// RestoreIfMissing restores the replica under name to dbPath when no file is
// there: a first boot on a fresh disk, or recovery after losing one. It does
// nothing when the Manager is disabled, the file exists, or nothing was ever
// replicated under name. A restore that fails quick_check is removed again.
// Like every restore, it first removes a -wal or -shm file left beside the
// missing database, which SQLite would otherwise replay into the restored
// file. Leave the Litestream directory (MetaPath) in place: the next Attach
// uploads the restored file as a full image.
//
// It fails when the replica holds WAL segments but no full image, since that
// is no new database.
//
// When there is nothing to restore but an S3 bucket still holds old versions
// under name, it logs a warning and returns nil: the replica was purged, or
// someone deleted it (see Config.AsOf). A key that may not list versions
// gets no warning. With Config.AsOf set it fails, whether or not the file
// exists.
func (m *Manager) RestoreIfMissing(ctx context.Context, name, dbPath string) error {
	if !m.enabled {
		return nil
	}
	if err := checkName(name); err != nil {
		return err
	}
	if err := m.readOnly(); err != nil {
		return wrap(err, "restore if missing", name)
	}
	if _, err := os.Stat(dbPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("backup: %w", err)
	}
	err := m.restore(ctx, name, dbPath, time.Time{}, litestream.IntegrityCheckQuick)
	if errors.Is(err, ErrNothingToRestore) {
		m.warnIfEmptied(ctx, name)
		return nil
	}
	if err != nil {
		return wrap(err, "restore", name)
	}
	m.log.Info("backup: restored the database from its replica", "replica", name, "path", dbPath)
	return nil
}

// Restore writes the latest state of the replica under name to out, which
// must not exist yet.
func (m *Manager) Restore(ctx context.Context, name, out string) error {
	return m.RestoreAt(ctx, name, out, time.Time{})
}

// RestoreAt writes the replica under name as of at (zero for the latest) to
// out, which must not exist yet. Any moment inside the retention window is
// reachable, not only snapshots. A time that RestoreWindow or RestoreTimeline
// reports restores that point; S3 lists whole seconds, so there it takes in
// everything listed in that second. A time before the oldest retained point
// gives ErrNothingToRestore; check it against RestoreWindow for a clearer
// message. It fails for a time around which the server's clock was set back,
// since the segments' dates then name two states. When out then takes a
// database's place, leave the Litestream directory there (see the package
// doc).
func (m *Manager) RestoreAt(ctx context.Context, name, out string, at time.Time) error {
	if !m.enabled {
		return ErrDisabled
	}
	if err := checkName(name); err != nil {
		return err
	}
	return wrap(m.restore(ctx, name, out, at, litestream.IntegrityCheckQuick), "restore", name)
}

func (m *Manager) restore(ctx context.Context, name, out string, at time.Time, check litestream.IntegrityCheckMode) error {
	_, err := m.restoreTo(ctx, m.newClient(name), out, at, check)
	return err
}

// wrap names the operation and replica that failed, except for
// ErrNothingToRestore, which callers compare against.
func wrap(err error, op, name string) error {
	if err == nil || err == ErrNothingToRestore {
		return err
	}
	return fmt.Errorf("backup: %s %s: %w", op, name, err)
}

// RestoreWindow reports the times a restore of the replica under name can
// reach: from earliest, the oldest full image (a snapshot or the first
// sync), up to latest. It lists the replica, so call it on demand, not per
// request.
func (m *Manager) RestoreWindow(ctx context.Context, name string) (earliest, latest time.Time, err error) {
	if !m.enabled {
		return time.Time{}, time.Time{}, ErrDisabled
	}
	if err := checkName(name); err != nil {
		return time.Time{}, time.Time{}, err
	}
	client := m.newClient(name)
	for level := 0; level <= litestream.SnapshotLevel; level++ {
		itr, err := client.LTXFiles(ctx, level, 0, false)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("backup: restore window of %s: %w", name, err)
		}
		for itr.Next() {
			info := itr.Item()
			if info.CreatedAt.After(latest) {
				latest = info.CreatedAt
			}
			if info.MinTXID <= 1 && (earliest.IsZero() || info.CreatedAt.Before(earliest)) {
				earliest = info.CreatedAt
			}
		}
		if err := errors.Join(itr.Err(), itr.Close()); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("backup: restore window of %s: %w", name, err)
		}
	}
	if earliest.IsZero() {
		return time.Time{}, time.Time{}, ErrNothingToRestore
	}
	return earliest, latest, nil
}

// RestorePoint is one point a restore can land on: an LTX file's time and
// position. A restore to a time lands on the last point at or before it.
type RestorePoint struct {
	At       time.Time
	TXID     string
	Level    int
	Snapshot bool // a full image of the database, not a WAL segment
	Size     int64
}

// Timeline is every restore point of a replica, oldest first, for a
// point-in-time picker that shows where history is and where it has gaps.
type Timeline struct {
	Earliest  time.Time
	Latest    time.Time
	Points    []RestorePoint
	Truncated bool // the listing stopped at maxRestorePoints: the newest WAL segments are missing
}

// maxRestorePoints bounds a timeline, so that a busy replica cannot turn one
// listing into an unbounded fan-out.
const maxRestorePoints = 20000

// RestoreTimeline lists the replica under name as a Timeline. Snapshots are
// listed first, so a truncated timeline still has all of them.
func (m *Manager) RestoreTimeline(ctx context.Context, name string) (Timeline, error) {
	if !m.enabled {
		return Timeline{}, ErrDisabled
	}
	if err := checkName(name); err != nil {
		return Timeline{}, err
	}
	client := m.newClient(name)
	var pts []RestorePoint
	truncated := false
	for level := litestream.SnapshotLevel; level >= 0 && !truncated; level-- {
		itr, err := client.LTXFiles(ctx, level, 0, false)
		if err != nil {
			return Timeline{}, fmt.Errorf("backup: timeline of %s: %w", name, err)
		}
		for itr.Next() {
			info := itr.Item()
			pts = append(pts, RestorePoint{
				At:       info.CreatedAt,
				TXID:     info.MaxTXID.String(),
				Level:    level,
				Snapshot: level == litestream.SnapshotLevel || info.MinTXID <= 1,
				Size:     info.Size,
			})
			if len(pts) >= maxRestorePoints {
				truncated = true
				break
			}
		}
		err = errors.Join(itr.Err(), itr.Close())
		if err != nil {
			return Timeline{}, fmt.Errorf("backup: timeline of %s: %w", name, err)
		}
	}
	if len(pts) == 0 {
		return Timeline{}, ErrNothingToRestore
	}
	sort.SliceStable(pts, func(i, j int) bool { return pts[i].At.Before(pts[j].At) })
	return Timeline{Earliest: pts[0].At, Latest: pts[len(pts)-1].At, Points: pts, Truncated: truncated}, nil
}

// Attach starts replicating the database at dbPath under name. It returns
// once the first sync has reached the replica, since until then a final sync
// does nothing. dbPath must exist and name must not be attached already.
//
// Call detach once, before the application closes the database and after
// its writes and reads have ended: it has Litestream checkpoint the WAL and
// start it over, when it holds more than one frame, and makes the final
// sync. Close the database after it without a checkpoint of your own (see
// the package doc). A cancelled context gets a fresh one for it, bounded by
// Litestream's shutdown sync timeout. On a disabled Manager detach does
// nothing.
//
// When the newest snapshot is older than the snapshot interval, Attach
// writes one in the background after the first sync, bounded by
// Config.SnapshotTimeout, so that a database attached only between
// maintenance passes still gets snapshots, and its WAL segments a floor to
// be pruned at. detach cancels it and waits for it to stop before the final
// sync, on S3 with the abort of the upload it cut off (10 s at most); a
// database detached before its snapshot is done gets one on its next Attach.
//
// Before the first sync Attach compares the newest local WAL segment the
// replica holds with the replica's copy, a listing and a read of 16 bytes,
// and starts from a full image, with a warning, when they differ (see the
// package doc). Litestream then lists every WAL segment of the retention
// window twice, on S3 a request per 1,000 segments each time.
//
// Litestream v0.5.21 keeps the encoder of the last LTX file it wrote for
// each attached database, about 155 KiB of Go heap, more while that file
// is a whole large database, until a fix upstream: count it against
// GOMEMLIMIT where hundreds of databases are attached.
func (m *Manager) Attach(ctx context.Context, name, dbPath string) (detach func(context.Context) error, err error) {
	if !m.enabled {
		return func(context.Context) error { return nil }, nil
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	if err := m.readOnly(); err != nil {
		return nil, wrap(err, "attach", name)
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("backup: attach %s: %w", name, err)
	}
	m.mu.Lock()
	if m.reserved[name] || m.attached[name] != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("backup: %s is already attached, or being detached or purged", name)
	}
	m.reserved[name] = true
	m.mu.Unlock()
	committed := false
	defer func() {
		if !committed {
			m.mu.Lock()
			delete(m.reserved, name)
			m.mu.Unlock()
		}
	}()

	db := litestream.NewDB(dbPath)
	db.SetLogger(slog.New(prunedHandler{m.log.Handler()}).With("replica", name))
	client, deletes := countDeletes(m.newClient(name))
	db.Replica = litestream.NewReplicaWithClient(db, client)
	db.MonitorInterval = orDefault(m.cfg.MonitorInterval, DefaultMonitorInterval)
	if m.tuneDB != nil {
		m.tuneDB(db)
	}
	abandon := func() {
		db.ShutdownSyncTimeout = 0 // one more try, not 30s of retries against a replica that just failed
		_ = db.Close(ctx)          // removes the metrics of a database never opened too
	}
	if err := m.resetForeignState(ctx, name, db); err != nil {
		abandon()
		return nil, fmt.Errorf("backup: attach %s: compare the local files with the replica: %w", name, err)
	}
	m.logUpgrade(name, db)
	if err := db.Open(); err != nil {
		abandon()
		return nil, fmt.Errorf("backup: attach %s: %w", name, err)
	}
	if err := db.SyncAndWait(ctx); err != nil {
		abandon()
		return nil, fmt.Errorf("backup: first sync of %s: %w", name, err)
	}

	a := &attachedDB{db: db, deletes: deletes, snapshotDone: make(chan struct{})}
	a.local.done = make(chan struct{})
	a.work, a.stopWork = context.WithCancel(context.Background())
	m.mu.Lock()
	delete(m.reserved, name)
	m.attached[name] = a
	committed = true
	m.mu.Unlock()
	go m.snapshotAfterAttach(name, a)
	go m.trimLocalL0Loop(name, a)

	var once sync.Once
	var derr error
	return func(ctx context.Context) error {
		once.Do(func() { derr = m.detach(ctx, name, a) })
		return derr
	}, nil
}

// logUpgrade says before the first sync that it uploads the whole database:
// Litestream v0.5.21 goes on from the WAL only with a checksum beside the
// segments, which no version before wrote.
func (m *Manager) logUpgrade(name string, db *litestream.DB) {
	if local, err := listLocal(db); err != nil || len(local.files) == 0 {
		return
	}
	if _, err := os.Stat(filepath.Join(db.LTXDir(), "wal-checksum")); !errors.Is(err, os.ErrNotExist) {
		return
	}
	var size int64
	if fi, err := os.Stat(db.Path()); err == nil {
		size = fi.Size()
	}
	m.log.Info("backup: the first sync uploads the whole database, once after the upgrade from Litestream v0.5.20 or older; Attach waits for it",
		"replica", name, "bytes", size)
}

// snapshotAfterAttach writes a snapshot when one is due, under the lock that
// keeps a maintenance pass from snapshotting at the same time.
func (m *Manager) snapshotAfterAttach(name string, a *attachedDB) {
	ctx, cancel := context.WithTimeout(a.work, m.snapshotTimeout)
	defer cancel()
	a.maint.Lock()
	var err error
	if ctx.Err() == nil {
		_, err = m.snapshotIfDue(ctx, name, a.db, time.Now())
		if err != nil && ctx.Err() != nil {
			// Before snapshotDone, which detach waits for with the name
			// reserved, so the listing finds no other upload of the name.
			m.abortCancelledSnapshot(name)
		}
	}
	a.maint.Unlock()
	close(a.snapshotDone)
	switch {
	case err == nil:
	case a.work.Err() != nil:
		m.log.Debug("backup: snapshot after attach cancelled by detach", "replica", name, "error", err)
	default:
		m.log.Warn("backup: snapshot after attach failed; the next attached pass or attach takes one", "replica", name, "error", err)
	}
}

// detach keeps name reserved until the final sync is done, so that no
// second replicator starts on the file meanwhile.
func (m *Manager) detach(ctx context.Context, name string, a *attachedDB) error {
	m.mu.Lock()
	delete(m.attached, name)
	m.reserved[name] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.reserved, name)
		m.mu.Unlock()
	}()

	a.stopWork()
	<-a.snapshotDone
	<-a.local.done
	a.maint.Lock()
	defer a.maint.Unlock()
	a.detached = true
	if ctx.Err() != nil {
		m.log.Warn("backup: detach called with a cancelled context; syncing with a fresh one", "replica", name)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), litestream.DefaultShutdownSyncTimeout)
		defer cancel()
	}
	m.restartWAL(ctx, name, a.db)
	if err := a.db.Close(ctx); err != nil {
		return fmt.Errorf("backup: final sync of %s: %w", name, err)
	}
	return nil
}

// restartWAL has Litestream checkpoint the WAL and start it over before the
// final sync (see the package doc); a failure is logged, not returned.
func (m *Manager) restartWAL(ctx context.Context, name string, db *litestream.DB) {
	err := db.Sync(ctx)
	var frames int64
	if err == nil {
		frames, err = walFrames(db)
	}
	// Restarting a WAL of one frame makes Litestream write a whole snapshot.
	if err == nil && frames > 1 {
		if err = db.Checkpoint(ctx, litestream.CheckpointModePassive); err == nil {
			frames, err = walFrames(db)
		}
		if err == nil && frames > 1 {
			m.log.Warn("backup: the WAL did not start over before the final sync, as when a read is open; the next open reads its frames again", "replica", name, "frames", frames)
		}
	}
	if err != nil {
		m.log.Warn("backup: checkpoint before the final sync failed; the next open reads the WAL's frames again", "replica", name, "error", err)
	}
}

// walFrames counts the frames since the WAL last started over that
// Litestream has synced, from the header of its newest LTX file.
func walFrames(db *litestream.DB) (int64, error) {
	minTXID, maxTXID, err := db.MaxLTX()
	if err != nil || maxTXID == 0 {
		return 0, err
	}
	f, err := os.Open(db.LTXPath(0, minTXID, maxTXID))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	dec := ltx.NewDecoder(f)
	if err := dec.DecodeHeader(); err != nil {
		return 0, err
	}
	h := dec.Header()
	if h.PageSize == 0 || h.WALOffset < litestream.WALHeaderSize {
		return 0, nil
	}
	return (h.WALOffset + h.WALSize - litestream.WALHeaderSize) / (int64(h.PageSize) + litestream.WALFrameHeaderSize), nil
}

// ReplicaStatus is the state of one attached replica, read from memory.
type ReplicaStatus struct {
	Name string
	Path string
	TXID string // replicated position, "" until known

	// LastSyncAt is when the replica last held everything Litestream had
	// read from the database, zero until the first sync. It moves on every
	// few seconds, also while the database is idle and between the checks of
	// Config.MonitorInterval.
	LastSyncAt time.Time

	LastVerifyAt time.Time // zero until VerifyRestore ran
	VerifyOK     bool      // the last VerifyRestore restored and passed integrity_check

	// From RunVerifyLoop. VerifyAttempts is the number of verifications in its
	// last run: 1 if the replica passed at once, 0 until a run has finished.
	// VerifyRetried counts the runs in which it failed and then passed on a
	// retry.
	VerifyAttempts int
	VerifyRetried  int

	// From the last maintenance pass; zero until one ran.
	LastSnapshotAt time.Time
	ReplicaObjects int
	ReplicaBytes   int64

	// The maintenance passes that completed while the replica was attached,
	// and the objects they pruned. Passes over it while it was not attached
	// count in the Collector's detached totals.
	MaintenancePasses int
	PrunedObjects     int

	// MaintenanceSkipped counts the passes that found the replica busy (a
	// snapshot after Attach, or the pruning of names not attached) and left
	// it to the next; such a pass neither ends nor adds to a failure streak.
	MaintenanceSkipped int

	// The WAL segments in the directory beside the database at the last
	// trim, which runs every 15 s, and the ones the trims removed since
	// Attach. A count that keeps growing means the replica falls behind:
	// a segment stays until it is uploaded.
	LocalL0Files   int
	LocalL0Bytes   int64
	LocalL0Removed int
}

// Status reports every attached replica, sorted by name. It reads no
// network, so it is cheap enough for a metrics scrape.
func (m *Manager) Status() []ReplicaStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ReplicaStatus, 0, len(m.attached))
	for name, a := range m.attached {
		s := ReplicaStatus{Name: name, Path: a.db.Path(), LastSyncAt: a.db.LastSuccessfulSyncAt()}
		s.LocalL0Files, s.LocalL0Bytes, s.LocalL0Removed = a.local.stats()
		if pos, err := a.db.Pos(); err == nil && !pos.IsZero() {
			s.TXID = pos.TXID.String()
		}
		if v, ok := m.verify[name]; ok {
			s.LastVerifyAt, s.VerifyOK = v.at, v.err == nil && !v.at.IsZero()
			s.VerifyAttempts, s.VerifyRetried = v.attempts, v.retried
		}
		if mr, ok := m.maintenance[name]; ok {
			s.LastSnapshotAt, s.ReplicaObjects, s.ReplicaBytes = mr.lastSnapshotAt, mr.objects, mr.bytes
			s.MaintenancePasses, s.PrunedObjects, s.MaintenanceSkipped = mr.passes, mr.pruned, mr.skipped
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// VerifyRestore proves the replica under name is restorable: it restores the
// latest state to a temporary file, runs PRAGMA integrity_check and removes
// it. The result shows in Status while the replica is attached; it is kept
// for a replica that is not, and shows once it is. A restore cut off by a
// cancelled ctx keeps no result, one cut off by its deadline fails, and one
// that overlaps PurgeReplica of the name keeps none. It reads the whole
// replica, so it belongs in a daily loop, not on a request.
func (m *Manager) VerifyRestore(ctx context.Context, name string) error {
	if !m.enabled {
		return ErrDisabled
	}
	if err := checkName(name); err != nil {
		return err
	}
	mark := m.purgeMark()
	start := time.Now()
	st, err := m.verifyRestore(ctx, name)
	took := time.Since(start).Round(time.Millisecond)
	switch {
	case err == nil:
		m.log.Info("backup: restore verified", "replica", name, "took", took, "bytes", st.bytes, "files", st.files)
	case errors.Is(ctx.Err(), context.Canceled):
		m.log.Warn("backup: restore verification cut off", "replica", name, "took", took, "error", err)
		return err
	default:
		m.log.Warn("backup: restore verification failed", "replica", name, "took", took, "error", err)
	}
	m.mu.Lock()
	if m.purges[name] <= mark {
		v := m.verify[name]
		v.at, v.err = time.Now(), err
		m.verify[name] = v
	}
	m.mu.Unlock()
	return err
}

func (m *Manager) verifyRestore(ctx context.Context, name string) (restoreStats, error) {
	sweepStale(os.TempDir(), "lith-backup-verify-*")
	tmp, err := os.MkdirTemp("", "lith-backup-verify-")
	if err != nil {
		return restoreStats{}, fmt.Errorf("backup: verify %s: %w", name, err)
	}
	defer inUse(tmp)()
	st, err := m.restoreTo(ctx, m.newClient(name), filepath.Join(tmp, "verify.db"), time.Time{}, litestream.IntegrityCheckFull)
	return st, wrap(err, "verify", name)
}

// VerifyAll runs VerifyRestore on every attached replica, and stops when ctx
// is done.
func (m *Manager) VerifyAll(ctx context.Context) map[string]error {
	out := map[string]error{}
	for _, name := range m.attachedNames() {
		if ctx.Err() != nil {
			break
		}
		out[name] = m.VerifyRestore(ctx, name)
	}
	return out
}

func (m *Manager) attachedNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.attached))
	for name := range m.attached {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// PurgeReplica deletes everything replicated under name, for an erasure:
// the objects, and on S3 the parts of every unfinished multipart upload
// under it, which a listing of objects does not show. It fails without
// deleting anything when those uploads cannot be listed or aborted, so that
// a retry finds them. On S3 it lists the replica again Config.PurgeSettle
// after its deletes, for a provider whose listings lag, and deletes what
// that listing shows; it lists up to three times while objects show, and
// fails when the third listing still shows some, so it takes PurgeSettle
// at least. An object whose listing lags longer is still missed: an
// erasure that must be certain purges again later, which is harmless. The
// database must be detached first. Purging a name never replicated, or on a disabled
// Manager, does nothing. With Config.AsOf set it fails.
func (m *Manager) PurgeReplica(ctx context.Context, name string) error {
	if !m.enabled {
		return nil
	}
	if err := checkName(name); err != nil {
		return err
	}
	if err := m.readOnly(); err != nil {
		return wrap(err, "purge", name)
	}
	// The reservation keeps an Attach out until the purge is done.
	m.mu.Lock()
	if m.reserved[name] || m.attached[name] != nil {
		m.mu.Unlock()
		return fmt.Errorf("backup: purge %s: still attached, or being attached, detached or purged; detach it first", name)
	}
	m.reserved[name] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.reserved, name)
		m.mu.Unlock()
	}()
	if _, err := m.abortUploads(ctx, name, -1); err != nil {
		return fmt.Errorf("backup: purge %s: %w", name, err)
	}
	if err := m.newClient(name).DeleteAll(ctx); err != nil {
		return fmt.Errorf("backup: purge %s: %w", name, err)
	}
	if err := m.settlePurge(ctx, name); err != nil {
		return fmt.Errorf("backup: purge %s: %w", name, err)
	}
	m.mu.Lock()
	m.purgeSeq++
	m.purges[name] = m.purgeSeq
	delete(m.verify, name)
	delete(m.maintenance, name)
	m.mu.Unlock()
	return nil
}

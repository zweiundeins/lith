---
title: Backups
headline: Backups: VACUUM INTO copies and Litestream to S3
summary: A consistent copy with VACUUM INTO on a timer, or continuous replication to S3 with Litestream and lith's backup module. How to wire each, check a copy, and restore.
description: A consistent SQLite copy with VACUUM INTO on a timer, or continuous replication to S3 with Litestream: how to wire each, check a copy, and restore.
order: 10
---

A copy of a SQLite file in WAL mode made with `cp` is not a backup: the copy can catch the database file between two checkpoints, without the commits that are still in the `-wal` file, or halfway through one. lith offers two ways that are: a copy with `VACUUM INTO`, and continuous replication with Litestream.

## Copies with VACUUM INTO

`db.Backup(ctx, path)` writes a consistent copy of the database to a new file with `VACUUM INTO`, on a read-only connection of its own, while the app keeps running. The copy is compacted and holds every commit up to the moment it began. The template's binary has a `backup` command that makes one and keeps the newest 28:

```go source=template/cmd/app/main.go
ctx := context.Background()
db, err := sqlite.Open(ctx, *dbPath, sqlite.Options{Readers: 1})
if err != nil {
	return err
}
defer db.Close()
to := filepath.Join(*dir, "app-"+time.Now().UTC().Format("20060102T150405Z")+".db")
if err := db.Backup(ctx, to); err != nil {
	return err
}
```

A systemd timer runs it every six hours, so 28 copies cover a week:

```ini source=template/deploy/app-backup.timer
[Timer]
OnCalendar=*-*-* 00/6:17:00
Persistent=true
```

The copies sit on the server's disk, which a lost disk takes with them. Copy the directory off the machine as well, with restic or rsync. A copy holds what was committed when it began: with copies every six hours, a lost disk loses up to six hours.

To restore one, stop the app, delete the database's `-wal` and `-shm` files, put the copy in its place with the app's owner and mode, and start the app again. The template's [deploy README](https://github.com/zweiundeins/lith/blob/main/template/deploy/README.md) has the commands.

## Checking a copy

A copy that nobody restored is a hope. Open it read-only and run SQLite's integrity check: read-only writes nothing, and a missing file is an error rather than a new, empty database.

```go source=site/internal/docs/example/board/store.go
func Check(ctx context.Context, path string) error {
	db, err := sqlite.Open(ctx, path, sqlite.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.R.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("%s: %s", path, result)
	}
	return nil
}
```

## Replication with Litestream

The `backup` module embeds [Litestream](https://litestream.io) in the app's process: it copies every commit to S3-compatible storage within seconds, keeps snapshots, and restores the database to any moment of its retention window, 30 days by default. It is a module of its own, `github.com/zweiundeins/lith/backup`, so an app without it never pulls in Litestream and the AWS SDK. Without a bucket (or a local `Dir`), the manager is disabled and every call does nothing, so development runs without credentials.

The order of a start and of a stop matters, so the board app's wiring is a program of its own, in a module of its own:

```go source=site/internal/docs/example/backup/main.go
// 1. Before the database opens: a fresh disk gets the replica's state.
if err := m.RestoreIfMissing(ctx, "app", path); err != nil {
	return err
}
// 2. Litestream checkpoints at positions it has replicated, and the
// database keeps its WAL when it closes. Without Litestream the writer
// checkpoints, or the WAL would grow without end.
checkpoint := sqlite.CheckpointWriter
if m.Enabled() {
	checkpoint = sqlite.CheckpointExternal
}
db, err := sqlite.Open(ctx, path, sqlite.Options{Checkpoint: checkpoint})
if err != nil {
	return err
}
w, err := writer.New(db, writer.Options{})
if err != nil {
	return errors.Join(err, db.Close())
}
go w.Run(context.Background())
// 3. Replicate. Attach returns once the first sync reached the replica.
detach, err := m.Attach(ctx, "app", path)
if err != nil {
	return errors.Join(err, w.Close(), db.Close())
}
```

1. `RestoreIfMissing` runs before the database opens: opening creates an empty file, and a restore that finds a file does nothing. On a fresh disk it restores the replica's latest state; with nothing replicated yet, it does nothing. When a versioned bucket still holds old versions of a replica that is empty, it logs a warning before the app starts with an empty database: the replica was purged, or someone deleted it ([Restoring after a stolen storage key](#restoring-after-a-stolen-storage-key)). A key that may not list versions gets no warning.
2. With Litestream attached, the database opens with `sqlite.CheckpointExternal`: Litestream checkpoints at positions it has copied. One owner for checkpoints; without Litestream the writer has them. `CheckpointExternal` also keeps the WAL when the database closes, and the `-wal` and `-shm` files stay beside it: remove them with the database when you delete or replace it.
3. `Attach` starts replicating and returns once the first sync has reached the replica.

The configuration comes from the environment, `BACKUP_BUCKET`, `BACKUP_REGION`, `BACKUP_ACCESS_KEY_ID` and the rest, with `backup.ConfigFromEnv("BACKUP_")`, which reads every setting of `backup.Config` but the logger under the prefix (`BACKUP_PURGE_SETTLE` and the other durations too). An app that builds its `Config` from flags or its own settings sets those fields itself. Two loops run once per process: maintenance takes a snapshot each day and prunes history older than the retention window, and verification restores each replica to a temporary file every day and runs `PRAGMA integrity_check` on it:

```go source=site/internal/docs/example/backup/main.go
// Snapshots daily, history pruned after 30 days. An app that attaches its
// tenants on demand sets Names to its account list here too.
go m.RunMaintenanceLoop(jobs, backup.MaintenanceOptions{})
// Verifies daily, and retries a failure after 10 and 30 minutes.
go m.RunVerifyLoop(jobs, backup.VerifyOptions{
	// An app that attaches its tenants on demand sets Names to its account list.
	OnFail: func(failures []backup.VerifyFailure, span time.Duration) {
		// Once per run, with the replicas that failed every attempt: alert here.
		var names []string
		for _, f := range failures {
			names = append(names, f.Name)
		}
		slog.Error("backup: replicas do not restore", "dbs", names, "first", failures[0].First, "last", failures[0].Last, "span", span)
	},
})
prometheus.MustRegister(m.Collector("app")) // app_backup_enabled 0 is the alert for no backup
```

An incident at the storage provider (throttling, errors that come and go for a few hours) fails every replica's verification at once, and replication usually catches up by itself. So the verify loop retries the replicas that failed, 10 and 30 minutes after the run (`VerifyOptions.Retries`), and calls `OnFail` once per run, after the retries, with only the replicas that failed every attempt: each with its first and last error and its number of attempts. A run in which everything passed, at once or on a retry, calls nothing. Alert there, once per run, never per replica or per failed attempt. The failures of one call share their number of attempts, since each went through every retry. The next run starts a day after this one started, however long its retries took, and a retry that would reach it is skipped. For a provider whose incidents last hours, stretch the retries toward the interval, such as `Retries: []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour}` against a day.

Both loops cover the attached replicas. An app that attaches its tenants on demand ([One database per account](/docs/guides/tenants)) passes its account list as `VerifyOptions.Names`: each run then restores those names, attached or not, and a name with nothing replicated fails. Their results show in `Status` and the metrics once the replica is attached; until then `OnFail` and the logs are the signal. When `Names` returns an error, the run verifies nothing and `OnFail` gets one failure with an empty name and that error, since a day without a verification should not pass in silence. A replica purged with `PurgeReplica` during a run is not retried, not reported and keeps no result.

The same app passes its account list as `MaintenanceOptions.Names`, or a tenant that nobody opened since the last deploy keeps its snapshots and its history beyond the window until someone does. The attached replicas keep their hourly pass, two at a time with 100 ms after each (`Concurrency`, `Pause`). The names get a loop of their own: a pass a day (`DetachedInterval`), the first ten minutes after the start, each reading the list afresh, skipping the attached names and never overlapping the one before. A name not attached gets no snapshot, since nothing changed while it was not attached, only the pruning through the bucket: the snapshots before the newest one at least 30 days old go, and so do the WAL segments it covers. A name with nothing replicated costs a listing and is no failure. Each name takes a client of its own, and with S3 a TLS handshake, since a cache of clients would keep a transport per tenant; so that loop runs one name at a time with 250 ms after each (`DetachedConcurrency`, `DetachedPause`). 1,000 tenants take at least four minutes, more in practice, as the round trips dominate, and the provider sees no burst of listings and deletes. A failed delete is not retried within the pass; the next pass lists again. The failures of a pass are one log line with their count and the first five names, a warning until the third failed pass in a row and then an error, and so is a failed `Names`: a missed pass costs storage, not a backup. A replica purged during a pass is skipped. Pruning and `RestoreWindow` go by each object's S3 LastModified time, while `RestoreAt` goes by the time Litestream stored with it, so a restore right at the window's edge can miss by the writer's clock skew against S3. Pruning is safe while one process replicates a name, as it must; a second writer, or a prefix reused for another database, makes any pruning unsafe.

The stop runs in the opposite order. Every accepted write must be in the file before the final sync, no read may still be open, and the final sync needs a context that is still alive, since the signal's is cancelled already:

```go source=site/internal/docs/example/backup/main.go
srv.Shutdown(sctx)
stopJobs()
err = w.Close()
err = errors.Join(err, detach(context.Background()))
return errors.Join(err, db.Close())
```

The database closes without a checkpoint of its own. `detach` has Litestream checkpoint the WAL and start it over from its header, which Litestream records like a write, then makes the final sync, and the close keeps that WAL of one frame. The next start's `Attach` finds the database where the final sync left it, so a database that did not change uploads nothing, and the next open finds nothing in the WAL to read. Up to v0.5.4 these docs ran `PRAGMA wal_checkpoint(TRUNCATE)` before the close, and the close removed the WAL: Litestream, attached again, could not tell the database had not changed and uploaded all of it as a new file at every start, and an app with a database per account at every open of an account. An app that keeps the checkpoint keeps that cost.

The first start with `backup/v0.3.12` or later uploads every database once in full, since the Litestream version in it goes on from a WAL only with a checksum that the older ones did not write. `Attach` waits for that upload and logs `backup: the first sync uploads the whole database` with the size before it starts. Raise `HEALTH_TIMEOUT` in the app's deploy script (30 s) above the time it takes for that one deploy, or the script takes a start that is still uploading for a failed one and goes back to the old version. `RestoreIfMissing`, and every other restore, removes a `-wal` and `-shm` it finds beside a missing database, which SQLite would otherwise replay into the restored file.

A WAL closed with its frames costs memory at the next open instead. SQLite rebuilds the WAL's index there and counts every frame since the WAL last started over as not yet checkpointed, so a connection reads those pages from the WAL into its page cache rather than through the memory map, and keeps them until another connection commits after Litestream's next checkpoint. `backup/v0.3.3`'s detach closed the WAL that way: 128 databases of 11 MB, each closed with 717 frames, held 4.1 MiB of pages in their two readers' caches and 7.6 MiB more memory each. A read transaction still open during `detach`, such as a render, keeps the WAL from starting over, and `detach` logs `backup: the WAL did not start over before the final sync`, so the reads end before it. An account closed by `backup/v0.3.3` pays once more, at its first open after the upgrade.

Close without a checkpoint of your own. A TRUNCATE before the close makes the next `Attach` upload the whole database, and saves no memory: the write connection reads through the memory map like the readers and keeps only the pages it writes ([Many databases in one process](/docs/guides/tenants#many-databases-in-one-process)).

When the newest snapshot is older than a day, `Attach` writes one in the background after the first sync, so a tenant attached only between maintenance passes still gets one. It is bounded by `Config.SnapshotTimeout` (10 minutes). Detach cancels it, and the hourly pass's work on that tenant too, then waits for them to stop before the final sync, so an eviction, a purge or a shutdown waits for a cancel to take hold, not for an upload, and on S3 for the abort of the upload it cut off, 10 s at most; a tenant detached before its snapshot is done gets one on its next attach. A pass that finds a tenant busy with that snapshot skips it until the next pass, counts it in `app_backup_replica_maintenance_skipped_total{replica}` and keeps the tenant's run of failed passes as it was. The unit's stop timeout (`TimeoutStopSec`) must cover the drain and the final sync: a process killed mid-sync leaves the replica behind the file. Only one process may replicate a database at a time, and Litestream opens the database with modernc's SQLite, which the app must use too: two SQLite builds in one process break each other's locks. lith uses modernc's.

Litestream writes each WAL segment to the directory beside the database (`backup.MetaPath(path)`, `.app.db-litestream/ltx/0`) before the replica uploads it. Litestream itself removes them there only after compacting them into a level the manager doesn't keep, so up to `backup/v0.3.1` nothing removed them: a database taking about 2,000 photos an hour into an image cache wrote 2 to 4 GB of them a day, 7.4 GB in 13,790 files against a 349 MB database, until the disk was full and SQLite could no longer open. Since `backup/v0.3.2` an attached replica removes them every 15 s once the replica holds them and they are `Config.LocalL0Retention` old (5 minutes, Litestream's own default, `BACKUP_LOCAL_L0_RETENTION` with `ConfigFromEnv`), oldest first, and keeps the newest, which Litestream reads for its position. The first pass runs right after `Attach`, so a backlog from an older version goes with the upgrade, logged once. A segment the replica has not uploaded stays: while the storage provider is down, the directory holds every write since. `app_backup_replica_local_l0_files{replica}` and `app_backup_replica_local_l0_bytes{replica}` are what it holds, `app_backup_replica_local_l0_removed_total{replica}` what went; alert when the bytes keep growing, or on the disk itself.

`m.Collector("app")` exports `app_backup_enabled`, the last sync and the last verification of each replica, its snapshot's time and its size. The size counts current objects only: on a versioned bucket the old versions and delete markers come on top, and the bucket's storage can be about twice what the panel shows. Register it even when the manager is disabled: `app_backup_enabled 0` is the alert for a process that backs up nothing. `app_backup_replica_verify_retried_total{replica}` counts the runs in which a replica failed and then passed on a retry, and `app_backup_replica_verify_attempts{replica}` is the number of verifications in the last run: worth a panel, since a replica that keeps needing retries points at the provider, but not an alert. `app_backup_replica_maintenance_passes_total{replica}` and `app_backup_replica_pruned_objects_total{replica}` count the maintenance of each attached replica; the passes over replicas that were not attached add to `app_backup_detached_maintenance_passes_total`, `app_backup_detached_maintenance_failures_total` and `app_backup_detached_pruned_objects_total`, without a label, so that a list of thousands of tenants adds no series. The pruned counts are approximate: a delete that fails in part counts nothing, and a key already gone counts. `app_backup_detached_last_pass_timestamp_seconds` is when the last pass over the names ended; a failed `Names` leaves it where it was, so older than two days it is the alert for a loop that does not run or a list that keeps failing: `time() - app_backup_detached_last_pass_timestamp_seconds > 2 * 86400 and app_backup_detached_last_pass_timestamp_seconds > 0`, since it reads 0 until the first pass ends, about ten minutes after the start. A pass in which every name failed still sets it; the failures counter and the error log show that one.

## Check interval of attached databases

Litestream checks each attached database for new commits once a second, an idle one too. `Config.MonitorInterval` (`BACKUP_MONITOR_INTERVAL`, 100 ms to 1 minute) changes that. It pays with hundreds of databases attached, most of them idle: 256 idle databases on a local replica took 5.3% of a core at 1 s and 2.4% at 5 s (eight alternated runs of 30 s, medians, on the efficiency cores of an i5-13500, results committed on 2026-12-22). Below a few hundred databases, keep the default.

The price is what a lost disk takes with it. A commit reaches the replica at the next check, plus about a second and the upload, so with 5 s a server lost with its disk loses up to 5 s of writes and that second, instead of 1 s and that second. A process that is killed while its disk survives loses nothing at any interval, since the next `Attach` uploads what the replica lacks, and `detach` uploads the last commits without waiting for a check. Three more things change with a longer interval:

- One WAL segment holds the commits of one interval, so `RestoreAt` lands up to an interval before the moment it is given. A busy database also writes fewer segments, which makes its restores faster.
- The WAL grows for an interval before Litestream can checkpoint it.
- `app_backup_replica_last_sync_timestamp_seconds` keeps moving every few seconds and does not show the interval: it says that the replica holds what Litestream has read, not what the app has committed. An alert on its age needs no change.

## What a verification costs

A restore, and so a verification, reads the newest snapshot and every WAL segment written after it. Under steady writes that is a small file for every second with a commit since the snapshot, which comes once a day by default (`Config.SnapshotInterval`): tens of thousands by the evening. The manager downloads them with four connections and merges them 32 at a time, in a directory beside the restored file, so a restore holds a few connections and a few dozen open files however many there are. It needs disk for the files it reads and the restored database, and memory for little more than SQLite's integrity check. Litestream's own restore opens every file at once, one connection each, until it is done; the manager used it up to `backup/v0.3.0`, and a replica with thousands of segments after its snapshot held thousands of connections and hundreds of MiB for the length of the restore. A shorter `SnapshotInterval`, such as six hours, keeps the number of segments down, and the restore's time with it.

A replica that still holds generations from Litestream v0.3 goes through Litestream's own restore, as before: it compares them with the LTX files and restores whichever has the newer backup, or the better snapshot for a moment. Those restores keep Litestream's cost.

A restore to a moment fails when the replica has a gap before it, a WAL segment missing between the plan's last file and one created before the moment, rather than restoring the older state before the gap; a restore of the latest state always did. A process killed during a restore leaves its working directory, `.<file>-restore-<n>` beside the output, or `lith-backup-verify-<n>` in `TMPDIR` for a verification. The next restore beside it removes such a directory once it has been untouched for six hours, and never one that a restore of the same process is using.

How much a verification in the server costs depends on that count of files. Libretto, an app with a database per account, verifies in process: its largest tenant is 11.6 MB, and a verification peaks under 45 MB of temporary files and about 100 goroutines. trips writes all day into one database, and by the evening its restore reads thousands of segments: that one runs out of process.

Every verification logs its outcome: `backup: restore verified` (info) with the replica, the time it took, the restored database's bytes and the number of files; `backup: restore verification failed` (warning) with the error; `backup: restore verification cut off` (warning) when its context ended, such as a stop in the middle of it. The loop's lines about retries and the run's failures come on top. The first run comes ten minutes after the start (`VerifyOptions.FirstDelay`). A server that is deployed often, or busy for a while after it starts, can wait longer; a stop cuts the run off, and the next start schedules it again.

### Verifying out of process

The restore runs in the process that calls it, with the server's memory limit and inside its stop timeout. To keep it apart, leave `RunVerifyLoop` out of the server and run `VerifyOnce` from a command of the app's own binary, which a systemd timer starts with a memory limit of its own:

```go source=site/internal/docs/example/backup/main.go
// verify is "app verify": one verification run for a systemd timer, so
// that the restore's memory and connections are not the server's. It
// exits non-zero when a replica fails every attempt.
func verify() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := backup.ConfigFromEnv("BACKUP_")
	if err != nil {
		return err
	}
	m, err := backup.New(cfg)
	if err != nil {
		return err
	}
	// Nothing is attached here: name the replicas, or the account list.
	return m.VerifyOnce(ctx, backup.VerifyOptions{
		Names:   func(context.Context) ([]string, error) { return []string{"app"}, nil },
		Retries: []time.Duration{10 * time.Minute},
	})
}
```

`VerifyOnce` is one run of the loop: it restores each name, retries the failures after each of `Retries`, calls `OnFail` once with those that failed every attempt and returns their errors, or nil. The command exits non-zero, so the unit fails, and a failed unit is the alert. The command only reads the bucket, so it runs beside the replicating server. The server's `Status` and its `app_backup_replica_verify_ok`, `app_backup_replica_last_verify_timestamp_seconds`, `app_backup_replica_verify_attempts` and `app_backup_replica_verify_retried_total` then stay as they were at the start, and `OnFail` runs in the command, not in the server: an app that alerts on those metrics or in its server's `OnFail` moves the alert to the unit, or keeps the verification in process.

```ini title=/etc/systemd/system/app-verify.service
[Unit]
Description=app: restore the replicas and check them

[Service]
Type=oneshot
User=app
EnvironmentFile=/etc/app/env
ExecStart=/opt/app/app verify
# A tmpfs /tmp would count the restored file against MemoryMax.
Environment=TMPDIR=/var/lib/app/tmp
MemoryMax=512M
MemorySwapMax=0
Nice=10
IOSchedulingClass=idle
TimeoutStartSec=2h
```

```ini title=/etc/systemd/system/app-verify.timer
[Unit]
Description=app: verify the replicas daily

[Timer]
OnCalendar=*-*-* 04:30
RandomizedDelaySec=30m
Persistent=true

[Install]
WantedBy=timers.target
```

`TMPDIR` must exist and have room for the restore. Enable the timer with `systemctl enable --now app-verify.timer`, and alert on the failed unit (`OnFailure=` or the host's alert on failed units).

## Moving a replica to another endpoint

Stop the app, copy the bucket, change the env file, start the app, and then check the running process's environment (`/proc/<pid>/environ`), not the file. A unit started by a socket (`<app>.socket`) starts again on the first waiting connection: stop the socket with the service, or edit the env file before stopping. Otherwise the old process goes on replicating to the old bucket, and the next start finds the new one hundreds of segments behind, with the local segments already removed. `Attach` then logs a warning and starts from a full image; the writes in between stay in the old bucket alone.

## Restoring to a moment

`m.RestoreAt(ctx, name, out, at)` writes the replica as of `at` to a new file; any moment inside the retention window is reachable, not only snapshots. `m.RestoreWindow` reports the earliest and the latest moment a restore can reach (`RestoreAt` fails for a moment around which the server's clock was set back, as the dates then name two states), and `m.RestoreTimeline` lists every restore point, snapshots first, for a picker that shows where history has gaps. `RestoreAt` with the time of a listed point restores that point. S3 lists whole seconds, so there it restores everything listed in that second; for a moment inside a second, give `at` with its fraction. Restore to a new file, check it, then swap it in while the app is stopped: for one database per account, `Deny`, `Evict`, swap, `Allow` ([One database per account](/docs/guides/tenants#erasing-an-account)). Swap the database file alone, with its `-wal` and `-shm` removed, and leave its `-litestream` directory in place: the next `Attach` uploads the restored file as a full image, and the replica keeps its older history. If the old database and its directory come back later, `Attach` compares the directory with the replica, and when another file has been replicated in between it logs a warning and starts from a full image as well.

## Erasing an account

An account erased for good also leaves its replica: detach it, then `m.PurgeReplica(ctx, name)` deletes everything replicated under its name, and `backup.MetaPath(path)` is the directory Litestream keeps beside the file, to delete with it and with the file's `-wal` and `-shm`.

Some providers list what they hold late. On Infomaniak's older object storage, S3 over OpenStack Swift (`s3.pub2.infomaniak.cloud`), an object written two seconds before a purge was missing from the purge's listing, and deleted objects stayed listed for a few seconds. So on S3 `PurgeReplica` lists the replica again `Config.PurgeSettle` (15 s) after its deletes and deletes what that listing shows, up to three listings, and fails when the third still shows objects, so that a retry deletes them. A purge takes those 15 s at least. A provider whose listings show every object at once needs far less: AWS, and Infomaniak's native S3 on Ceph (`s3.gva2.infomaniak.cloud`), where a millisecond will do. A listing that lags longer than the setting still hides an object, so an erasure that must be certain runs `PurgeReplica` again later, which deletes nothing when the replica is gone.

On a versioned bucket a purge's deletes leave delete markers, and the old versions stay until the bucket's lifecycle rules remove them; with Object Lock they stay at least until their retention ends. An erased account's replica is then gone from every listing, and from every restore and verification that reads current objects, but its data stays in the bucket's old versions for that long. A Manager with `Config.AsOf` reads old versions, so it restores the account for as long as they last: after such a recovery, erase again every account erased since the moment it went back to. Say in the app's privacy policy how long the old versions stay ([Versioned and locked buckets](#versioned-and-locked-buckets)).

An upload of 5 MiB or more goes to S3 in parts, and one that is cut off, such as a snapshot that detach cancels or one in a process that crashed, can leave its parts in the bucket: pages of the account's database that a listing of objects does not show. The S3 SDK's own abort runs with the context that was cancelled, so it fails. When a snapshot is cut off, by detach, a shutdown or its timeout, the manager lists the unfinished uploads under the replica's snapshot level and aborts them with a fresh context, best effort, before the name can be attached again, so a new snapshot of the name is never among them. `PurgeReplica` holds the name, lists every unfinished upload under it and aborts it before it deletes anything; when it cannot, the purge fails and a retry finds them again. A provider that does not implement the listing (`NotImplemented`) has nothing the manager can abort: the purge goes on and logs that once. The purge is the reliable fix. As a backstop, give the bucket a lifecycle rule `AbortIncompleteMultipartUpload` after a day where the provider supports it: AWS does, and so do several S3-compatible providers, but S3 layers on OpenStack Swift (Infomaniak's object storage is one) may not implement lifecycle rules at all. We could not confirm it for Infomaniak, so test it with `aws s3api put-bucket-lifecycle-configuration` before relying on it.

## Versioned and locked buckets

A key that can write the replica can also delete it. A versioned bucket keeps what a delete removed as an old version, and Object Lock in compliance mode keeps each version for its retention period whatever any key asks. The `backup` module needs nothing for either: Litestream uploads, lists and deletes current objects as on a plain bucket, and its deletes become delete markers. The module's S3 tests ran against Infomaniak's native S3 (Ceph RGW, `s3.gva2.infomaniak.cloud`) on 16 November 2026 and passed on each of these buckets:

- a plain bucket;
- versioning with lifecycle rules: old versions expire after 30 days, expired delete markers go, unfinished multipart uploads are aborted after 7 days;
- Object Lock with a default retention of 30 days in compliance mode, versioning and the same lifecycle rules (31 days for old versions).

On the locked bucket a plain delete works (a delete marker), destroying a version is refused with and without `x-amz-bypass-governance-retention`, and the key that owns the bucket can change the default retention for new objects only. A bucket policy that denies `s3:DeleteObjectVersion` refuses the owning key too, but that key may delete the policy, so it is no protection against a stolen key: all EC2 credentials of one OpenStack user are one principal.

Size the retention to the time a lost replica would take to notice: the daily restore check reads current objects only and does not see old versions. Every version kept is storage paid for, and an erased account's data stays in old versions until they expire ([Erasing an account](#erasing-an-account)).

The default retention counts from the upload of each object, not from the moment a newer one replaces it. A database without writes gets no new snapshot, since nothing changed, so its newest snapshot is as old as its last change: with 30 days of lock and 40 quiet days, a stolen key can destroy the only copy in the bucket. Choose a retention longer than your quietest database stays unchanged, or extend the lock of the newest snapshot and the segments after it yourself (`PutObjectRetention`); the `backup` module extends none.

## Restoring after a stolen storage key

Whoever holds the server's key can delete the replica, overwrite its objects or add false ones. On a versioned bucket all of that leaves the old versions in place, and on a locked one nobody can destroy them before their retention ends. A normal restore reads current objects: it finds nothing, or what the attacker uploaded. With `Config.AsOf` (`BACKUP_AS_OF`), a Manager reads the bucket as it was just before that second instead, from object versions and delete markers. `Restore`, `RestoreAt`, `RestoreWindow`, `RestoreTimeline`, `VerifyRestore` and `VerifyOnce` work on that state, and nothing is written: `Attach`, `RestoreIfMissing`, `PurgeReplica` and maintenance fail, with an error that names the variable to unset, so an app does not start with it by accident.

It needs a provider with versioning that lists object versions, which Cloudflare R2 does not have. It has run against MinIO with Object Lock in compliance mode, with a recovery key that may only read versions. Try it on your provider's bucket before you depend on it.

1. Revoke the stolen key. If the server's database is intact, start the app with a new key and a new `BACKUP_PREFIX`: it replicates from a full image, and the steps below then serve only its older history. If the database is gone, keep the app stopped, or it starts empty.
2. Purge nothing under the old prefix, and stop lifecycle rules that expire old versions. A version whose retention has ended can be destroyed.
3. Create a recovery key that may only read versions, and keep it off the server: `s3:ListBucketVersions` on the bucket and `s3:GetObjectVersion` on its objects.
4. Find the first second of the attack in the bucket's own times, not the server's. The Manager's pruning shows as delete markers at its hourly pass, over the oldest segments, a deleted replica as markers over everything at once. Look for uploads the server did not make, too, with `Versions[]` in place of `DeleteMarkers[]`. The keys start with `BACKUP_PREFIX`, if you set one, and the replica's name. An endpoint other than AWS needs `--endpoint-url`.

   ```sh
   aws s3api list-object-versions --bucket "$BUCKET" --prefix app/ \
     --query 'DeleteMarkers[].LastModified' --output text | tr '\t' '\n' | sort | uniq -c
   ```

5. Restore into a new file, away from the server, with the recovery key, the old prefix and `BACKUP_AS_OF` set to that second, such as `2026-12-22T04:10:00Z`. The example app has a command for it, `app restore <new file>`, which takes a moment as well:

   ```go source=site/internal/docs/example/backup/main.go
   m, err := backup.New(cfg)
   if err != nil {
   	return err
   }
   return m.RestoreAt(context.Background(), "app", args[0], at)
   ```

6. Read the data. A database that an attacker uploaded passes the integrity check, so only its content tells. If it is wrong, or the log says that objects had been replaced by other content before `AsOf`, take an earlier second. A "non-contiguous" error means that a segment's versions were destroyed: `RestoreAt` to a moment before the gap still works.
7. Erase again every account that was erased since that moment.
8. Swap the file in while the app is stopped, without the old `-wal` and `-shm` ([Restoring to a moment](#restoring-to-a-moment)). Unset `BACKUP_AS_OF`, set the new key and the new prefix, start the app and verify a restore.

`AsOf` counts whole seconds and excludes the one it names. A version destroyed outright is gone, and generations of Litestream v0.3 are not read. The recovery lists every version and marker under the replica, 1,000 a request, so a replica with years of kept versions takes a while to list.

## Two slots for a rollback

An app can run two slots of one systemd unit on one data directory, `app@blue` and `app@green`, so that a rollback is a cutover instead of a reinstall. Only one slot runs at a time, since Litestream allows one replicator per database, and Caddy proxies to both ports with `health_uri /readyz` and `lb_try_duration`, so requests wait through the seconds of a handoff.

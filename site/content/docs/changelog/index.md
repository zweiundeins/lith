---
title: Changelog
headline: Changelog: what each lith release changed
summary: What each release of lith changed.
description: What each release of lith changed, from v0.1.0 on: new packages and functions, changed behaviour, and what an app has to change to upgrade.
order: 9
---

Until 1.0, a minor release may change the API; its entry says what to change in an app.

## v0.6.4 (2027-01-01)

Fixes from a second security scan, about clients that send too much, read too little or come from many addresses.

To change in an app made from the template, the first two without waiting for this release:

- Set `MaxHeaderBytes: 32 << 10` on the public `http.Server` in `cmd/app/main.go`. Go's default is 1 MB for each request, so a few hundred requests can take the app's memory.
- Leave the request's path out of the 404 page, its canonical link included.
- Serve `edge.BoundWrites(ln, 0)` instead of `ln`, and put `edge.InFlight` around the chain and the static files.
- Move the metrics to a socket that systemd holds: copy `deploy/app-metrics.socket`, the new network part of `deploy/app.service`, `metricsListener` and `TestMetricsPort`. Until then the unit may connect to everything on the host's loopback, Caddy's admin API included, and with it a stolen deploy key can take over every site on the host. Deploy the new binary before the units; `deploy/README.md` has the steps.

And:

- `sse`, `live`: a HEAD request on a stream's route gets the headers and ends. It opened a stream without an end, and behind a proxy the next visitor's request waited on the same connection. `sse.Open` returns the new `sse.ErrHead` for it.
- `sse`: `ReadSignalsLimit` keeps its limit for GET, HEAD and DELETE too, and the template's stream takes 8 KiB of signals.
- `edge`: `BoundWrites` gives each 64 KiB of an answer 30 s to go out, the end of a stream's response included, so a client that stops reading loses its connection. It leaves the streams' own deadlines alone.
- `edge`: `InFlight` caps the requests open at once, for everyone and per client, and refuses before it reads a body.
- `edge`: `Inherited` takes a listener from a systemd `.socket` unit.
- `edge`: `Compress` gives its encoder back before the client has read the body.
- `edge`, `live`: an IPv6 client counts under its /56 and /48 as well as its /64, in the rate limits, `InFlight` and `MaxStreamsPerClient`. Those may hold four and eight times the limit. One subscriber with a /48 could take every stream.
- `edge`: the rate limiter and the sessions keep a copy of their key, not the whole Cookie header.
- `edge`: the temporary files of a parsed upload are deleted when the request ends. They stayed on the disk whenever a middleware had copied the request.
- `edge`, `sse`: `Accept-Encoding` is read once, and one over 1 KB accepts nothing.
- `mail`: an address over 254 bytes, or with a part over 63 characters in its domain, is refused before any work on it. A huge one could stop the app's only writer.
- `mail`: `SMTP` ends a session in which the server sends more than 256 KB.
- `events`: a projector reads at most 4 MiB of events at a time, one event at least.
- `writer`: `PruneOnceTo` also keeps at most a number of keys.
- Skill: the recipe for a stream per person sets `Spec.Client`, and the checklist has the limits above.
- Site: the same changes, and the sweep keeps at most 50,000 tab states and op ids.

## v0.6.3 (2026-12-29)

Fixes from a security scan. To update an app made from the template: put the session in the key of the tab's view (`"tab:" + streamID(sid, tab)`, the topic stays), quote the version in `Taskfile.yml`'s `build`, and copy the two new lines of the `format filter` in `deploy/app.caddy`.

- `live`: the log names views, streams and notices without the session and tab ids in their keys. A run of 20 or more letters, digits, `-` and `_` with a digit or a capital in it is logged as the first 8 hex digits of its SHA-256, the same digits that Caddy's `hash` filter writes. Short names and row ids, such as `board:42`, stay readable.
- Template, docs and skill: the tab's view has the session in its key. Views with one key are one view, so a stream of another session that sent the same tab id got the first session's outcome.
- Template: `task build` quotes the version it takes from the git tag, so that a tag's name cannot run a command in the shell.
- Template: the access log leaves out the address a redirect goes to (`resp_headers>Location delete`), which can hold a token, and the signals a `@get` sends in its `datastar` parameter (`delete datastar`).
- `mail/outbox`: the docs say what `Sent` means behind a server that accepts any recipient.
- Site: `/demos/<slug>/` and `/docs/<page>/` redirect only to a demo or a page there is; an encoded path could send a visitor to another host. A cursor party move needs its tab's open stream, as every other demo action does.

## v0.6.2 (2026-12-27)

To change in an app made from the template:

- Take the signals of your text fields and textareas (`_name: '', _message: ''`) out of the page's `data-signals`: `data-bind` makes them from the fields, as long as no expression before the field reads the signal. Declared there, they overwrite what someone typed before Datastar ran, which happens on a slow link. Declare a number field's signal from the field, `_age: document.getElementById('age').value`, since `data-bind` makes 0 of an empty one. Where the page keeps `_dirty`, start it with the template's `typedEarly`, which covers every kind of field.
- Add `request>headers>Tab-Id delete` and `request>headers>Page-Path delete` to the `fields` of the log filter in the app's Caddy block: the access log hashed the tab id in the address but kept it in a header. If an address of yours holds a secret, such as a sign-in link's token, filter `request>uri` and `request>headers>Referer` too, and the path in the app's own log.

And:

- The template, the guides' example and the site's guestbook keep what was typed early.
- `mail`: an address with quotes, `%` or `!` before the `@` is refused. A mail server for the domain after the `@` could have passed the mail on to the address inside, which matters to an app that trusts a domain.
- `mail`: a domain with an umlaut is sent to, and stored by the outbox, in its `xn--` form.
- `mail`: `SMTP` greets the server with the connection's address when the host name is no full domain name, as in a container, which many servers refuse. `SMTP.Hello` sets a name.
- `mail`: a server that hangs up instead of answering a finished mail is an `Unconfirmed` with `HungUp` set, and the outbox tries such a mail eight times over 63 hours, not 42 times.
- `mail`: the password stays out of an `SMTP` written as JSON, and with it an `SMTP` no longer survives a round trip through JSON.
- `mail`: when a server refuses a mail in the middle of its content and hangs up, `Send` returns that answer instead of "broken pipe", and a mail larger than the server says it takes is given up without uploading it.
- `mail`: a mail whose content did not go out in full is no longer `Unconfirmed`, so the outbox tries it again after a minute instead of an hour.
- `mail`: `SMTP` asks for SMTPUTF8 only for a mail with a character that is not ASCII, as some relays cannot pass such a mail on, and prints port 587 when `Port` is zero.
- `mail/outbox`: while a limit holds mails back, a new one no longer makes the writer read every finished mail: 0.3 ms instead of 11 ms with 50,000 of them.
- `mail/outbox`: a limit per recipient no longer makes a mail go out twice while two processes overlap in a deploy.
- `mail/outbox`: a `mail.SMTP` with a long `Timeout` as the `Sender` is no longer cut off after four minutes, and a mail that expires while the writer is busy is not sent.
- `mail/outbox`: mails that `mail` itself refuses, such as those to a malformed address, no longer pause the rest of the queue.
- `mail/outbox`: `Pending` finds nothing for an empty key, and returns the `NotBefore` given to `Queue`, not the end of a hold.
- `mail/outbox`: the log has only the code of a mail server's answer, whose text may name the recipient. `List` has all of it.
- `mail/outbox`: mails queued during a send no longer count in `writer_publish_dropped_total`, and a `Flush` that waits for another ends with its context.
- `mail/outbox`: a mail whose attempts each end the process is given up after `GiveUp`, with growing waits, instead of restarting the app every five minutes.
- `mail/outbox`: old mails that cannot be deleted, such as those another table refers to, no longer stop the queue.
- `backup`: the first start with `backup/v0.3.12` or later uploads every database once in full, which its entry (v0.5.14) did not say, and `Attach` waits for it. It is now logged with the size before it starts. If you still run an older one, raise `HEALTH_TIMEOUT` in the deploy script for that deploy, or a large database makes it time out and go back.
- `backup`: `RestoreIfMissing` and `Restore` fail when the replica holds WAL segments but no full image. They took it for a new database, and the app started empty.
- `backup`: `RestoreAt` fails for a moment around which the server's clock was set back, instead of returning an older state.
- `backup`: a restart right after the first sync goes on with its history on a storage provider that lists new objects late, instead of starting over from a full image.
- `backup`: `Attach`, and a sync after a failed one, no longer hold the list of all WAL segments in memory: 14 MiB instead of 200 MiB with 930,000 segments on S3, a month of a database that writes 30,000 a day.
- `backup`: `RestoreAt` with a time from `RestoreTimeline` or `RestoreWindow` restores that point, not the state before it. S3 lists whole seconds, so there such a time takes in all of its second: give the fraction to stop inside it.
- `backup`: `Config` keeps `SecretAccessKey` out of logs, `fmt` output and JSON, so one written as JSON no longer survives the round trip.
- `backup`: an `Attach` that fails leaves no `litestream_*` series behind, the warning about an emptied replica names its newest version or says that there may be newer ones, and with `AsOf` a repeated upload on a bucket encrypted with KMS keys gets a warning of its own.
- `sqlite`: a `sql.Scanner` whose `Scan` queries the transaction it is scanned from blocks for ever, as with plain `database/sql` on this version of the driver. That began with v0.5.13, whose entry did not say so. Query after `Scan` has returned.
- `sqlite`: since v0.5.13 an empty BLOB scans into a `[]byte` as an empty slice, not as nil: check `len(b) == 0` where you checked `b == nil`. NULL is still nil.
- `dbmetrics`: over a driver that cannot validate or reset its connections, a connection whose transaction's context ended is closed, not used again. modernc.org/sqlite can do both.
- `prom`, the dashboard: the texts on the streams' budget say that shared encoders count in `frames_bytes`, and that the streams sharing one show as `zstd asleep`.
- `sse`: the encoder that streams share keeps its window when the budget is full, instead of falling to the smallest or closing, takes a larger one once room frees up, and keeps the window its other frames need after one frame larger than any window.
- `sse`: streams whose shared encoder the budget closed share one again as soon as there is room, not after 100 frames alone, and an encoder that panics keeps neither its `Compress` slot nor its room in the budget.
- `sse`: a write to a stalled client that starts just as the hub stops, or as a newer stream replaces it, ends after 250 ms, not after `WriteTimeout`.
- `live`: a stream that stops watching a view is no longer silent for up to two heartbeats, and no longer costs the view's other streams frames without history.
- The recipe for a shared database beside the accounts is tested code now, and escapes the plan's name in its HTML. If you copied `PlanView` for a text that customers choose, add `html.EscapeString`.
- The guide on one database per account says to record an erasure and to call `Erase` again for the recorded keys at every start: a denial ends with the process, and a late relay row could bring an erased account back as an empty database. Check your app if it follows that recipe.
- `writer`: `Tx.SchemaGen` changes with each `Exclusive`. `mail/outbox` and `events` make their tables again after one that dropped them.

## v0.6.1 (2026-12-26)

Nothing to change in an app.

- `mail` and `mail/outbox`, new packages: a sender for SMTP with TLS that uses only the standard library, and a mail queue in the app's database. A command queues a mail in its own transaction (`outbox.Queue`), and the Outbox renders it just before it goes out, tries again for three days, keeps limits per hour, day and recipient, and records what became of each mail (`outbox.List`). `Flush` sends what is due at once, for tests.

## v0.6.0 (2026-12-22)

Nothing to change in an app.

- `live`: from eight zstd streams of one `[]byte` view on, each new frame is compressed once for all of them. 1,000 viewers of one view take about 0.9 cores instead of 2.7, and 22 KB of heap each instead of 1.7 MB. A stream shares while it writes only that view's frames, and compresses for itself otherwise. There is no option to set. Next to a view of 1 MB, the slowest 1% of updates take 1 to 3 ms longer.
- `sse`: a stream whose client left gives its encoder to the next one, brotli's too. Each navigation or lost connection dropped about 1.7 MB of zstd buffers, which the next stream allocated again: 1,000 streams reconnecting every 4 seconds peak at 637 MB resident instead of 2,158 and take 0.06 cores instead of 0.20.
- `sqlite`: Views and queries on `R` cost less. Rows scan straight into the caller's variables, and a read connection keeps its BEGIN and ROLLBACK prepared: a View that reads 200 rows takes 154 µs instead of 205, and six parallel Views of one row each 2.0 µs instead of 3.5. `dbmetrics` passes the faster scan through: with its wrapper, a list of 200 rows takes 163 µs instead of 244.
- `events`: a replay of 10,000 events takes 23% less time and 68% fewer bytes.
- `writer`: an idle writer wakes nothing. With a database per tenant, its watch for slow commands took about 20 µs of CPU per tenant and second.
- `edge`: a static file takes 29% less CPU, since its body goes through a pooled buffer.
- `live`: a commit skips the topics whose views already wait for the next tick.
- `backup`: `Config.AsOf` (`AS_OF`) restores and verifies from a versioned or locked bucket as it was just before a moment, after a stolen key deleted or falsified the replica. Such a Manager writes nothing, and `Attach` fails until it is unset.
- `backup`: `RestoreIfMissing` logs a warning when a replica is empty but the bucket still holds old versions of it.
- `backup`: `Config.MonitorInterval` (`MONITOR_INTERVAL`) sets how often Litestream checks an attached database, 1 s by default. At 5 s, 256 idle databases take 2.4% of a core instead of 5.3%; a server lost with its disk then loses up to 5 s of writes instead of 1, plus the upload.
- `datastar`: `PlainJS`, `PlainVersion` and `PlainIntegrity` give the upstream Datastar v1.0.5 release without Rocket, 12.8 KB under brotli instead of 23.5. `JS` stays Starbase's build, byte for byte, and a program embeds only the build it calls for.
- Template: a new app serves the plain release. Before adding a Starbase component, or any other Rocket component, serve `datastar.JS()` in place of `datastar.PlainJS()` in `internal/web/server.go`. Apps made earlier change nothing.
- Docs: the tenants guide has a recipe for a shared database beside one per account.

## v0.5.14 (2026-12-21)

- `live`, `sse`: a stream that a newer one with its ID replaces ends its response cleanly. When the replacement came right after a write, the connection was cut, which a page with `retry: 'error'` takes for an error: it opened its stream again and replaced the newer one in turn.
- `backup`: `Attach` compares the local Litestream directory with the replica and, when they hold different histories or segments between them are missing, logs a warning and starts from a full image. A directory put back beside its database after another had run in its place damaged the replica without an error, and a replica left behind (another endpoint, a purge) kept the app from starting. It costs two small requests per `Attach`.
- `backup`: `RestoreAt` takes a target inside a second on S3. It refused some with "non-contiguous ltx files" though nothing was missing.
- `backup`: a start on a replica whose oldest segments the retention removed logs that as information, not as Litestream's warning "historical continuity abandoned", when a snapshot covers them.
- Dependencies: Litestream v0.5.21 in `backup`, klauspost/compress v1.21.0. With neither `Region` nor `Endpoint` set, Litestream now takes `AWS_REGION` or the profile's region before it asks the bucket: check it in an app whose environment names another region.

## v0.5.13 (2026-12-18)

- Set `go 1.27.5` in go.mod, for six vulnerabilities in the standard library fixed in Go 1.27.5 (GO-2026-7037, -7038, -7039, -7049, -7051, -7052). Three of them let a request use too much memory or CPU in an app that parses forms, multipart bodies or JSON, which lith's handlers and `edge.Upload` do. An app builds with Go 1.27.5 or later, and apps made by `lith-new` start on it.
- Dependencies: modernc.org/sqlite v1.64.0, klauspost/compress v1.20.5, templ v0.3.1118 (views generated again), air v1.67.5, task v3.55.0.

## v0.5.12 (2026-11-30)

- `live`: `Hub.NotifyAfter(streamID, viewKey, key, frame)` holds a notice until the stream has been sent a frame of `viewKey` that holds the commits made before the call, deferred renders included, and sends it in that write. A notice that fills a slot a view creates (a dialog, a one-time value such as a new API key) can no longer arrive before its slot, as it can with `Notify`. `Options.NoticeWait` (30 s) drops a notice that waits longer; `Notify` is unchanged.
- Template: a command words its outcome with `TabState.Say` ("Signed. Thank you, Bea."), shown once with the op's ack, and `RefuseField(field, reason)` refuses about one field: the page puts the reason under it, marks it `aria-invalid` and moves the focus there. The tab's view now sends signals only, and its live regions (the outcome, the problem line) stay on the page, empty, before their text arrives. An app made from an earlier template keeps working; copy the change from a new `lith-new` project to get it.
- Docs: "Which feedback to give" says what does not count as showing a change (a form that keeps its values, a modal that closes, a change out of sight, an item that disappears without a word), and the review checklist gains five checks with their searches: a write the person cannot see, bad input that ends in a 500, a failure that looks like success, a handler test in another encoding, and a side effect before the commit.
- Docs: the feedback rules, the pages guide and both review checklists cover rows that leave a list, confirm dialogs, unreadable changes, live regions, native controls, the focus after a frame, op keys per row, outcomes across a navigation, 5xx without a notice and lost access, with four new checks; a notice can come before a deferred render, so a value for a slot a view creates goes through that view; recipes.md's Uploads no longer swallows the rest of "A command".

## v0.5.11 (2026-11-24)

- `edge`: `Recover` drops `Content-Disposition`, `Content-Language`, `Content-Location` and `Content-Range` before its 500, besides `Content-Encoding`, `ETag` and `Last-Modified`: a panic after a handler set `Content-Disposition` made the browser download the error page.
- `edge`: `RecoverWith(log, h, RecoverOptions{Page})` renders the app's own error page for a navigation that panicked before writing, with the status 500 whatever the page writes, and the plain 500 when the page writes nothing or panics first. `Navigation(r)` reports such a request: a GET or HEAD whose `Sec-Fetch-Dest` is `document` or missing, and not Datastar's.

## v0.5.10 (2026-11-19)

- `datastar`: the build is Starbase's at commit 846b62d, which adds patch 0013 (upstream #1248) to 0002: a patch that morphs N elements inside one Rocket component used to re-scope that component N times, and now does it once (370 elements in five components at 4x CPU: about 2,870 ms a frame before, 119 ms after). An app that serves `datastar.JS()` with Rocket components around morphed content gets it on upgrade; nothing changes in its markup. lith's site pins Starbase snapshot 81f24b268adb with it.
- Docs and template: an action's pending state shows on the page, not only in `aria-busy`, about 200 ms after the click, so an op acked within a tick does not flicker; work that may take longer than a few seconds reports progress from rows a view renders, not a spinner. The skill's rule 5, both review checklists and the pages guide say so, and the template's and the site's `aria-busy` styles wait 200 ms.
- Docs: moving a replica to another endpoint, with a unit started by a socket: stop the socket too, and check the running process's environment.

## v0.5.9 (2026-11-17)

- `backup`: `Config.ContentMD5` (`<prefix>CONTENT_MD5`) has Litestream send Content-MD5 on every upload that goes up in one piece, for a provider that requires it, as AWS does on an Object Lock bucket. An upload of more than 5 MiB goes up in parts, and Litestream sends no checksum on parts to a custom endpoint.
- `backup`: lith's own S3 client, which aborts unfinished uploads and runs `PurgeReplica`'s listings and deletes, uses Litestream's checksum policy: with an endpoint, checksums only where an operation requires one, and Content-MD5 on DeleteObjects.
- `backup`: `Manager.ReplicaNames(ctx)` lists the replica names under `Config.Prefix` in the bucket or directory, names whose purge failed included, so an app can purge those its account list no longer has.
- `writer`: `Taken(ctx, q, key)` reports whether a `Once` or `OnceResult` key has committed and is still kept, in a read transaction or a command's.
- Docs: a command calls no other database's writer: neither `Do` nor `Send` makes the two commits atomic, `Do` makes the command's batch wait for the other writer's, and two databases that `Do` into each other deadlock. A follow-up in another database goes through a row the other side picks up. The skill, the review checklist and the commands guide say so.
- `backup`: the docs cover versioned and Object Lock buckets (tested on Infomaniak's native S3, `s3.gva2.infomaniak.cloud`): Litestream needs nothing for them, and an erased account's data stays in old versions until they expire. `Config.PurgeSettle`'s 15 s are for S3 over Swift (`s3.pub2`); on a provider whose listings are complete at once, a millisecond will do.

## v0.5.8 (2026-11-14)

- `datastar`: the build is Starbase's at commit 7dc2352, Datastar v1.0.5 with Rocket and one patch (observeProps hears an attribute write that decodes the same, upstream #1223). The patch that read a bool prop's `="false"` as false is gone: Starbase's components read `open`, `checked`, `busy` and `expanded` by presence, as HTML's boolean attributes do, so `open="false"` is open. Before an app serves this build, it renders such an attribute only when true (templ `checked?={ on }`) and gives `data-attr` a boolean, which removes the attribute when false, never the string `'false'`; an app that vendors Starbase's components takes them from snapshot a6cffca9d15a or later together with it, as lith's site does.

## v0.5.7 (2026-11-11)

- Set `go 1.27.4` in go.mod, for GO-2026-6859: an HTTP/1 server can crash on a race between `MaxBytesReader` and the response headers, which lith reaches through `edge.Static`, `sse.Open` and the upload limits. An app builds with Go 1.27.4 or later, and apps made by `lith-new` start on it.
- `sse`: a stream whose write was under way when the hub stopped lost its end frame, so a tab missed its notices, `Options.Stopping`'s events and the reconnect, and fell back to its retry. That write now goes out within the end frame's 250 ms, and the end frame after it.
- `live`: a stream that replaces one with its ID, as a page does when it reconnects before the server noticed its old stream end, rendered the views only that ID watches with the old stream's Render. A Render that keeps state, such as the frame it sent last so that it returns nil while nothing changed, or how far the page has read, then sent the new page nothing. Those views now render with the new stream's own definition.
- `backup`: with a bucket on AWS S3 and no region set, the cleanup of unfinished uploads failed, and with it `PurgeReplica`, unless `AWS_REGION` or a profile named a region. The lookup of the bucket's region now starts from us-east-1 when the host names none, as Litestream's does, and no longer uses the deprecated `feature/s3/manager` (Litestream still does, for its uploads). A Config with an endpoint never looks its region up.
- `backup`: on Infomaniak's object storage (OpenStack Swift), `PurgeReplica`'s one listing missed an object written two seconds before the purge, which stayed in the bucket. On S3 the purge now lists the replica again `Config.PurgeSettle` (15 s, `PURGE_SETTLE`) after its deletes and deletes what that listing shows, up to three listings, and fails when the third still shows objects, so that a retry deletes them. A purge takes 15 s at least; on AWS, whose listings are complete at once, a millisecond will do.
- Dependencies: modernc.org/sqlite v1.62.0 (SQLite 3.54.1; a done context now stops a busy wait or a running statement), klauspost/compress v1.20.4 (zstd could write an undecodable stream from small flushed pieces at the Better and Best levels; lith's streams default to Fastest), andybalholm/brotli v1.3.0, templ v0.3.1100, and the AWS SDK in `backup`. An app that raises templ to v0.3.1100 runs `templ generate` again: views generated by v0.3.1070 no longer build.

## v0.5.6 (2026-11-10)

Closing a replicated database without a checkpoint costs no memory now, the Datastar build has a package of its own, and edge gains a version of static files, a quieter readiness probe and client addresses without a proxy. What to check in an app:

- `backup`: the stop ends its reads, detaches and closes the database without `PRAGMA wal_checkpoint(TRUNCATE)`. Drop the TRUNCATE if you kept it after v0.5.5: it makes every Attach upload the whole database. Detach now has Litestream checkpoint the WAL and start it over, and logs a warning when an open read stops it.
- `sqlite`: the write connection reads through the memory map, as the readers do, so a large read in a command no longer stays in its page cache while the database is open. An I/O error on a mapped page now crashes the process instead of failing the query, for the writer as for the readers.
- `template`: `Datastar()` and `DatastarVersion` are deprecated and forward to `lith/datastar`. An app that calls them no longer embeds the template's files, 180 KiB less.
- `edge`: `Ready` logs a failing check once, at Info until the first probe passes and at Warn after, and `Static.Warmed` also waits for files given with `Add`.

New:

- `datastar`: `JS()`, `Version` and `Integrity` (the build's sha384), in a package that embeds nothing else.
- `edge`: `Static.Version(names...)` names the content of a set of static files, for a page's assets version after a deploy. A template app that switches to it asks open pages for one reload after that deploy.
- `edge`: `NoProxies(h)` trusts no peer's forwarded headers, loopback included, for an app with no proxy in front. The default is unchanged.

## v0.5.5 (2026-11-10)

Memory for many databases in one process, and replicas that no longer upload again after a restart. The new options are opt-in. What to check in an app:

- `backup`: after detach, close the database without `PRAGMA wal_checkpoint(TRUNCATE)`; with it, every Attach still uploads the whole database. A database opened with `sqlite.CheckpointExternal` now keeps its `-wal` and `-shm` when it closes, so code that deletes or replaces one removes those too.
- `sse`: where the process's own cgroup sets no memory limit, the default budget now takes the limit from the groups above it or from cgroup v1, not from the machine's memory.
- Datastar is Starbase's build of v1.0.5 (`1.0.5+starbase.818f366`). Its `retryMaxCount` counts every retry in a request's life, so a stream without `retryMaxCount: Infinity` gives up at its tenth dropped connection.

New:

- `sqlite`: `Options.IdleReaders` and `ReaderIdleTime` close idle read connections, down to none.
- `live`: `Options.ReleaseAfter` gives a quiet hub's read connections back. With it and `ReaderIdleTime` at a minute, Libretto held 0.6 MiB less per idle tenant, and the first update after idle came 60 to 120 ms later.
- `live`: `Options.HibernateFirst` shortens a stream's first rest, so the streams of a deploy share encoders: peak memory fell from 1,703 to 1,450 MiB at 500 tenants.
- `tenant`: `Pool.Peek` returns a key's value only if it is open, without opening it or waiting.
- `sse`: `MemoryLimit` reports the limit a budget takes half of, and where it came from.
- `backup` (`backup/v0.3.3`): Litestream v0.5.18, whose restore after a crash no longer returns stale rows; until an upstream fix it keeps about 155 KiB per attached database. A restore removes a `-wal` and `-shm` left beside its output.

## v0.5.4 (2026-11-03)

The Datastar build by an exported name, and proxies that aren't on loopback.

- `template`: `Datastar()` returns the vendored Datastar build and `DatastarVersion` names it (`1.0.4+starbase.c6a6589`), so an app serves it with `edge.Static.Add` instead of reading a path inside `template.FS`.
- `edge`: `BehindProxies(proxies, h)` believes the proxy headers from peers in a list of prefixes too, for a proxy on another host or a container bridge, and walks `X-Forwarded-For` past every address in them; `ParseProxies` reads the list and `TrustedProxies` names it. The template's `-trusted-proxies` (`APP_TRUSTED_PROXIES`) is empty by default. Every address in the list can name any client: list only your own proxies.

## v0.5.3 (2026-10-29)

JavaScript minified with esbuild, a backup that no longer fills the disk, and `Synchronous: "OFF"` for tests. What to change in an app:

- `minify`: nothing; `minify.Bytes` keeps its API. Scripts minified before may now come out a little different, and minifying a 68 KB build takes about 4 ms more at startup. A workaround that served scripts unminified because of tdewolff's bug can go.
- `sqlite`: set `Synchronous: "OFF"` for test databases, only under `testing.Testing()`.

- `minify`: JavaScript is minified with esbuild instead of tdewolff/minify, whose JavaScript minifier dropped side effects after `void` of a logical expression (tdewolff/minify#1057), which broke Starbase's sb-busy and sb-virtual-scroll. CSS stays with tdewolff.
- `backup` (tag `backup/v0.3.2`, released on 2026-10-28): an attached replica removes the WAL segments it has uploaded from its local directory every 15 s once they are `Config.LocalL0Retention` old (5 minutes) and keeps the newest. Litestream deletes them only after compacting them into L1, which the Manager does not run, so a busy database filled its disk. New metrics: `replica_local_l0_files`, `replica_local_l0_bytes` and `replica_local_l0_removed_total`.
- `sqlite`: `Options.Synchronous` takes `"OFF"`, no fsync at all, for databases that die with the process, such as tests on a slow disk.

## v0.5.2 (2026-10-27)

A fix for v0.5.1's build signal, a restore that holds a few connections instead of one per file, and docs. What to change in an app:

- `backup`: nothing is required. An app whose restore check makes the server heavy can run it out of process with `VerifyOnce` under a systemd timer (the backups guide has the units); the server's verify metrics and `OnFail` then move to that unit.

- `live`: the build signal follows the first render of every view, with or without a frame. Since v0.5.1 a view whose `Render` returned nil, or failed, held it back for good, and every reconnect refreshed the page again. A frame dropped as stale goes out when the next render repeats it.
- `backup` (tag `backup/v0.3.1`): a restore downloads the replica's files with 4 connections and merges them 32 at a time on disk. Litestream's restore opened every WAL segment since the snapshot at once, one connection each, so a verification of a busy replica held thousands of connections and hundreds of MiB in the server. Replicas with Litestream v0.3 generations still restore through Litestream. A restore to a moment after a gap in the WAL segments fails instead of returning the older state; a killed restore's working directory is removed by a later restore. Each verification logs its outcome. New: `VerifyOptions.FirstDelay` and `VerifyOnce`.
- Docs and skill: the tab and op come from the `Tab-Id` and `Op-Id` headers only; an app's own response wrapper needs `Unwrap` for `edge.Upload`; clearing a read deadline after the body's end is harmless. Patterns from a co-editing layer: a per-stream bound for `events.Compact` kept as an index row, frames that carry every change since the tab's ack, high-rate commits outside `Act`, a one-byte answer for the page's code, and JavaScript shipped inside a Go module.
- Deploy: lith's alert rules keep their last state when an evaluation errors, so a failing Grafana no longer fires every app's alerts.

## v0.5.1 (2026-10-23)

Fixes from an external review of v0.5.0, refresh state reported in signals instead of headers, an upload helper, and maintenance for backups that aren't attached. What to change in an app made from the v0.5.0 template:

- Set `ReadTimeout: 15 * time.Second` on the server, and read upload bodies through `edge.Upload` (or `edge.UploadBody`). `ReadTimeout` leaves streams alone; the v0.5.0 docs that said it ends every stream were wrong.
- In `openStream`, replace the `Page-Build`, `Page-Assets` and `Page-Dirty` headers with `filterSignals: {include: /^_(build|assets|dirty)$/, exclude: /(?!)/}` and read them with `sse.ReadSignals` (`pageState` in `internal/web/server.go`).
- Move `tab` and `op` from `act`'s payload to `headers: {'Tab-Id': $_tab, 'Op-Id': op}`, read before the body (`sign`).
- Copy `shared`, `refresh` and `patch` from `internal/web/live.go`.
- Set `go 1.27.3` in go.mod (GO-2026-6809 in `crypto/x509`).
- `backup`: `RunMaintenanceLoop(ctx, interval)` becomes `RunMaintenanceLoop(ctx, backup.MaintenanceOptions{Interval: interval, Names: accounts})`.

- `edge`: `Upload(w, r, UploadLimits{Max, MinRate, Window, Slack})` gives an upload's body a read deadline of one window (10 s), moved on each time `MinRate` (8 KiB/s) arrived for that long, up to `Max/MinRate` plus `Slack`, and capped at `Max`: a slow honest upload finishes, a trickle is cut off. It clears the write deadline while the body arrives, and returns an error when the writer takes no deadlines. `UploadBody` is the short form; `TooLarge(err)` finds the size limit's error through form and JSON parsing. A body trickled to a route that never reads it held a connection without limit; the template's and site's `ReadTimeout` now end it.
- `live`: each `Spec.Client` refreshes one stream at a time, so a forged build can't hold the shared slots; skipped refreshes log once per 10 s; the refresh guard finds the stream's element in any spelling. The build signal now follows the first frame of every view. A tick costs the hub no allocation of its own per view, and `Tick` with 10,000 views fell from 2.73 to 2.16 ms. Under `Refuse` a refreshed stream books its larger first write, not both.
- `sse`: a hibernating stream's wake allocates 279 bytes instead of 2.8 KB.
- `backup` (tag `backup/v0.3.0`): `MaintenanceOptions.Names` are pruned once a day even when not attached (`DetachedInterval`, one at a time with 250 ms after each; no snapshot). Attached replicas stay hourly. A due snapshot is written in the background after `Attach` (`Config.SnapshotTimeout`) and cancelled by detach; a cut-off snapshot's multipart upload is aborted, and `PurgeReplica` aborts all unfinished uploads under the name. New metrics for passes, pruned objects, skips and detached failures.
- Template, example and site: refresh state as signals, `Tab-Id` and `Op-Id` headers so a rate limit answers before the body is read, tabs of one page share a refresh render for a second, and views render straight into the frame buffer. The writer race takes two races per address, the town's seek one session's worth.
- Docs and skill: notices keyed as the page acks; `$_synced` reset on every open, retry and hide; reload-only refresh as a choice; more Datastar notes (headers built once, effects that overwrite patches, missing keys, `@post`'s promise). Caddy: `read_body` leaves streams alone, and since 2.11.5 it's at most a ceiling sized to the slowest honest upload; lith leaves Caddy's timeouts to the host.

## v0.5.0 (2026-10-23)

A status code no longer carries anything a person reads. What a person causes is an outcome in the tab's row; what they must know but didn't cause is a notice on their stream; what only the browser knows the page says itself. Open tabs refresh in place after a deploy. The backup module's verification retries before it reports, and reports once per run. What to change in an app:

- `Serve` answers a stream it doesn't open with the status alone. A page that showed that text says it in its own words.
- A check a person can fail belongs in the command's `Apply`, as a refusal the tab's row records, not in `Validate` with a 400.
- A rate limit or failed write answers its status and sends a notice with `Hub.Notify`, carrying the op id.
- A page ends a pending op on its ack, on `retries-failed`, on a 4xx other than 409 and 429, or when its stream connects again without the ack. Never on a timer.
- `backup`: the per-replica callback is gone. `RunVerifyLoop(ctx, interval, func(name string, err error))` becomes `RunVerifyLoop(ctx, backup.VerifyOptions{Interval: interval, OnFail: func(failures []backup.VerifyFailure, span time.Duration)})`, called once per run: send one alert listing them. An app that attaches its tenants on demand sets `Names` to its account list, since only attached replicas are verified otherwise.

- `live`: `Hub.Notify(streamID, key, frame)` sends one stream a notice once, in the write with the frames it waited for. At most 64 wait per stream (`MaxNotices`); a stream that isn't open gets nothing. `Options.Stopping(spec)` gives each stream its last events when the hub stops. A stream that replaces one with its ID renders its own views afresh; shared views show another process's commit with the next one, or after `MarkAll`.
- `live`: refresh after a deploy. A page reports the build it was rendered by (`Spec.Build`, `Spec.Page`, `Spec.Dirty`); when it differs from `Options.Build` (the VCS revision by default), `Spec.Refresh` renders the page's container anew and the stream sends it first, then a new `_build`. Refreshes run on at most `Options.RefreshConcurrency` at once and are skipped, counted, when they fail, time out, find no slot or would replace the stream element. Metrics `live_refreshes_total`, `live_refreshes_unchanged_total` and `live_refreshes_skipped_total{reason}`.
- `backup` (tag `backup/v0.2.0`): `RunVerifyLoop` checks the failed replicas again 10 and 30 minutes after a run (`VerifyOptions.Retries`) and reports only those that failed every attempt, with their first and last error. A run starts an interval after the last one started. `VerifyOptions.Names` verifies a list of replicas, such as every account, attached or not. New metrics `<ns>_backup_replica_verify_retried_total` and `<ns>_backup_replica_verify_attempts`. `VerifyRestore` keeps no result for a cancelled restore or one that overlaps a purge (one past its deadline fails), and `Status`'s `VerifyOK` also needs a recorded time. The maintenance loop logs a replica's failure as an error from its third failed pass in a row, and still covers attached replicas only.
- Template: refusals in the tab's row, notices for a rate limit and a failed write, `Stopping` wired, ops tracked per key from a hidden `#ops`, and `#content` refreshed after a deploy (a reload notice when the person typed or the assets changed). CI tests a generated project.
- Docs and skill: outcomes, notices and the page's own words; which feedback to give; the op pattern per key; uploads; refreshing a page after a deploy; backup alerts per run; review checks. The site's demos follow the rule.

To update an app made from an earlier template: copy `internal/views/expr.go`'s op tracking and the `#ops` element into the shell; move user-facing checks from `Validate` into `Apply`; answer 429 and 500 with `Notify`; pass `Stopping` and `Build` to `live.New`; keep `#stream`, `#ops` and the page's signals outside the refreshed container, and set `Spec.Refresh`.

## v0.4.3 (2026-10-22)

- `minify`: `Bytes` no longer panics on CSS with a `data:` URI, which made `edge.NewStatic` with `edge.Minify(minify.Bytes)` crash at start. It handed tdewolff's CSS minifier no `minify.M`, which that minifier needs for a data URI; a data URI now comes out in its shorter encoding.
- `edge`: `Static` hands Minify's function a copy of each file. tdewolff's `(*minify.M).Bytes` renames JavaScript in the array it is given, so a script it saved less than a twentieth of went out as written but scrambled, and did not parse.
- `writer`: `tx.Publish(v)` hands a value to in-process listeners once the command commits, and `w.Subscribe[T](ctx, n)` returns a channel of the values of type `T`, in commit order. It is best effort: a full queue drops the value for its subscriber alone (`Stats.Dropped`), a crash between commit and delivery loses it, and nothing is replayed, so a listener that must not miss a value reconciles from the data. `Stats.Subscribers` counts the subscriptions open.
- `prom`: `writer_published_total`, `writer_publish_dropped_total` and `writer_subscribers`, and a Published values panel in the dashboard's writer row.

## v0.4.2 (2026-10-21)

- `events`: `Compact` no longer reads the events a stream keeps, and while `Since` moves on, `Compact` and `Prune` no longer read again on each call the events a `Limit` left: on a stream that keeps 100,000, a call with `Limit: 1` takes 0.06 ms instead of 9 to 14 ms, and with 40,000 waiting, `Limit: 10` takes 0.1 ms instead of 3. `LoadUntil` and `StateAt` read a stream no further than their position. A `Compact` whose `Since` moved back now folds the events after the compacted position that it would have left before.
- `sse`: `Stream.Upgrade` returns nil for a stream that will never move, instead of a channel made outside any `testing/synctest` bubble, which stopped a bubble's clock once a stream with `Reconnect` had been open for a minute.

## v0.4.1 (2026-10-20)

Fixes from an external review of v0.4.0, and a hub that allocates less. What to check in an app:

- Set `Client: edge.ClientKey(r)` in each public stream's `live.Spec`: `live.Options.MaxStreamsPerClient` (16) then answers a client's further streams with 429.
- Without GOMEMLIMIT or a cgroup limit, the streams' budget takes a quarter of the machine's memory instead of no limit, and `live.New` warns.
- `db.R` opens the file with `mode=ro`, and `sse.PatchElements` panics on a line break in a `Patch` option.
- `edge.Compress` prefers zstd to brotli: Chrome, Firefox and Safari 26.3 now get zstd.
- A context derived from a Render's ctx that timed out ends with `context.Canceled`, its cause `DeadlineExceeded`.

- `live`: `Spec.Client`, `Options.MaxStreamsPerClient` and `ErrClientFull`; `Hub.HasStream`. A tick allocates 3 times a view instead of 13, and 3 instead of 26 when `Depends` topics move. `FrameBuffer(ctx)` lets a Render format its frame without a copy.
- `sse`: `AppendPatchElements` and `NewElements` format into the caller's buffer. `Stream.Ping` sends a heartbeat without waking a hibernating stream. `ReadSignals` gives a request body 10 s (`SignalsTimeout`). `BudgetStats.From` says where the budget's limit came from.
- `writer`: a command alone in its batch skips its savepoint (a 186 MB update: 0.33 s instead of 0.47 s). `Options.SlowCommand` logs a command that runs over 5 s, and prom exports `writer_command_running_seconds`. `Options.CheckpointAside`, off by default, checkpoints beside the batches and halves the stall after a large write.
- `edge`: `Static.Warmed` for readiness, `TrustedProxies` for a log line at start.
- Template and site: `/pace` and `/ack` limited per address, `/static/` outside the sessions, 409 for a tab without a stream, tab state swept after a day, request bodies capped at 1 MB in Caddy, a 0660 socket. The site moves to a Unix socket (`site/deploy/README.md`).

To update an app made from an earlier template: add `Client` to the stream's `Spec` and `MaxStreamsPerClient` to `live.New`; put `paceAddrs` and `ackAddrs` in front of `paces` and `acks`; mount `site.Static()` outside `Routes` and add `ready.Add("static", site.Static().Warmed)`; in `sign`, refuse a tab without `s.hub.HasStream`; copy `migrations/002_tab_state_seen.sql` and set `TabTTL` to a day; chmod the socket 0660, set `RuntimeDirectoryMode=0750`, run `usermod -aG app caddy`, restart Caddy, and copy the `request_body` and `format filter` parts of `deploy/app.caddy`.

## v0.4.0 (2026-10-19)

Views can declare what their Render read, topics form a tree by their `:` segments, and the hub numbers its commits, for caches of derived values. A read can skip the statement caches, and a stream the hub stops keeps its clean end over HTTP/2. No API was removed. What to check in an app:

- Topics with `:` now count for the levels above them: a commit to `board:42` touches `board` too, so a view on a bare kind such as `board` renders at every `board:<id>` commit.
- Per-tab, session and presence state belongs under a root of its own (`tab:…`, `sid:…`, `here:…`), not under a root that shared views listen to. lith's site moved its demos' state out from under each demo's slug; the template needs no change.

- `sse`: a write under way when the hub stops its stream gets up to 250 ms to finish, like the end frame, where it had a deadline of now. Over HTTP/2 that deadline reset the stream with `INTERNAL_ERROR`, and the page lost its clean end and its `Reconnect` event on a deploy.
- `live`: `Depends(ctx, topics...)` declares, in a Render, topics the view read. They mark it dirty like `Topics` and replace those of the Render before, so a view keyed by the tab follows the tab's route without `Unwatch` and `Watch`.
- `live`: `Hub.Seq` numbers the commits, `Hub.Version(topics...)` is the last commit to touch one of them, and `Seq(ctx)` is, in a Render, the last commit its snapshot is sure to hold. A cached count stays valid while its topics' version is not above the number it was computed at. The hub keeps the versions of the `Options.Versions` topics changed last (32,768 by default, 4.3 MiB at most); a topic pushed out reads as changed then.
- `live`: topics form a tree by their `:` segments. A commit to `src:A:7` marks the views of `src:A` and `src` too and moves their versions; one to `src:A:*` marks every view at or below `src:A`, and `*` alone is `MarkAll`. `Topic(parts...)` builds one from outside ids such as `urn:uuid:…`, escaping `:`, `*` and `%`; `Below(topic)` adds the `:*`. The levels above keep their versions in a store of their own, `Options.PrefixVersions` (32,768 by default), so a sync of more items than `Options.Versions` no longer pushes out the version of a space. A topic with an empty segment or a `*` panics in `Serve`, `Watch` and `Depends`. A commit of two topics at depth 2 costs about 60 ns more (`BenchmarkChanged`).
- `sqlite`: `Uncached(ctx)` runs a query without the statement caches, on the read pool, in a Render and in a command. SQL built at runtime, such as an IN list sized to the results, no longer pushes the statements that repeat out of a connection's cache.
- Docs and skill: recipes for a topic hierarchy, a per-tab view that navigates with `Depends`, and an aggregate cached against a version; views in a shared database, keyed by the person and the route; large updates and deletes, by rowid range or in `Exclusive`; `live` without lith's writer, for an app whose own store calls `Hub.Changed` after each commit; and pinning `Readers`, `CacheKiB` and the hub's `Workers` in a desktop app, since they grow with GOMAXPROCS. New benchmarks measure large writes and the hub (`BenchmarkLargeWrite`, `BenchmarkChanged`, `BenchmarkTick`), and `bench/RESULTS.md` compares the board with v0.3.1.

## v0.3.1 (2026-10-19)

`newest-frame.js` now only drops frames in the page by default, and once a page reports that it fell behind, the server paces its stream by the page's acknowledgements until it keeps up again. The template and the site pace this way by default, and pacing is no longer experimental.

- `live`: `newest-frame.js` is the build of github.com/mbolli/datastar-attribute-newest-frame; `live/VERSION` names the commit. The template and the site leave `__reopen` off: at CPU 6x it held the Game of Life to 4 frames a second, 0.37 s behind where no fix was 0.10 s, and the page stayed on the slow stream for good. `data-newest-frame__reopen` keeps v0.3.0's behaviour. The slow-link check as the page starts is unchanged.
- `live`: a stream with `Spec.Ack` starts unpaced; `Hub.Pace` paces it once its page is behind, and then it sends a write only once the page has acknowledged the last (`Hub.Ack`). `Spec.Release` (`DefaultRelease`, 5 s) ends the pacing once the page keeps up, measured against the round trip the page reports (`Hub.RoundTrip`) with `Spec.ReleaseSlack` (`DefaultReleaseSlack`, 100 ms). `Spec.Window` paces a stream from the start.
- `live`, `prom`: `Hub.Behind(id)` counts a page's report that it fell behind its stream. prom exports it as `<namespace>_live_newest_frame_behind_total` and `<namespace>_live_newest_frame_behind_streams_total`, and the pacing as `<namespace>_live_paces_total`, `_releases_total` and `_acks_total`; the "lith apps" dashboard draws them.
- Template: `<body>` posts each `newest-frame-behind` to `POST /pace`, which counts it and paces the stream, and each paced write has the page post `POST /ack` after the paint. Both routes reach only the streams of the request's session; `/pace` is limited per session and `/ack` per stream. A slow page gets about a third of the bytes; on a slow phone on a 300 ms link it lags 0.60 s at 1.45 frames a second, against 0.47 s at 2.74 with the plugin alone. A page that keeps up pays nothing. Without `Ack` in the stream's `Spec`, `/pace` only counts.
- Template: the binary serves its metrics for Prometheus on a loopback listener of its own (`-metrics`, by default `-addr`'s port + 100). The unit now allows loopback and no other host. `lith-new` requires `lith/prom` and `lith/dbmetrics/prom`, and every release tags `prom/vX.Y.Z`.
- Docs: what a frame costs the page (mostly its elements, not its bytes), counting the pages that fall behind, and pacing a stream by the page, with what it costs. The slow-page numbers come from the corrected `TestLifeDrift`: 27.15 s behind at the median in 150 s, not 42.6 s after 2 minutes.

To update an app made from an earlier template:

- Copy `internal/web/pace.go`, add its routes `POST /pace` and `POST /ack` with their limiters (`paces`, `acks`) to the server, and add both routes to `edge.CSRF`'s `Datastar` routes.
- In the stream handler, give the `Spec` the ID `streamID(sid, tab)` and `Ack: ackEvent(tab)`. An app that calls `Watch` or `Unwatch` passes the same ID.
- Copy the template's `<body>` attributes, `data-newest-frame data-on:newest-frame-behind={ behind }`, and `behind` in `internal/views/expr.go`.
- For the metrics, copy `cmd/app/metrics.go`, the unit's network lines and `deploy/observability/app.metrics.yml`, and install the "lith apps" dashboard again. An app that calls out adds its addresses to the unit's `IPAddressAllow`.

## v0.3.0 (2026-10-16)

The new package `events` adds event sourcing to the writer, with inline and catch-up projectors, rebuilds, retention and reads as of any position. A page that is too slow for its stream now stays close to the present with `newest-frame.js`, a Datastar plugin that lith serves. It applies only the newest frame of each view, and asks for a slower stream when it skips most of them. No API was removed. What to check in an app:

- To bound a slow page's lag, serve `live.Scripts`' `newest-frame.js` under `/static/` (`static.Add("lith/"+live.NewestFrame, js)` on the app's `edge.Static`), load it after Datastar through the import map, and put `data-newest-frame` on `<body>`. Open the stream with `headers: $_slow ? {'Save-Data': 'on'} : {}` at the same URL as before, and set `live.Spec.Slow` from `edge.SlowLink(r)`. The template does all of it.
- The Grafana dashboard and alert rules for lith apps are in `deploy/observability` at the repository's root and no longer filter on a scrape job: install them again on a host that has the old ones. They match the metric names and the label `app`, and the dashboard has a row for `events`.
- Apps opt in to minified JavaScript and CSS by importing the new module `github.com/zweiundeins/lith/minify` and passing `edge.Minify(minify.Bytes)` to `edge.NewStatic`, outside development; an app that does not import it serves its files as before and pulls in nothing. The template does.
- A stream whose client falls behind no longer costs renders: a dirty view waits while every stream that watches it has a frame of it waiting, and then sends the frame that waited and the newest a tick later. Nothing to change, unless a test counts a slow stream's frames.

- `events`: a new package for event sourcing on the writer. A command calls `Execute` in its `Apply`: it reads the stream's state row, which a `Decider` folds from the stream's own events, checks the expected version (`Any`, `NoStream`, `Exactly`, or `ErrConflict`), decides, appends, saves the row and runs the inline projectors (`Handle`), all in the command's savepoint. Streams are typed by their key, `int64` or `string`, and their events' interface; each event type is defined once with `Define`, through a helper of one line per stream that makes the compiler check that the type belongs to it. Events record their time in Unix milliseconds, an actor, a correlation and a causation. `Append` and `One` append without a decision; `Load` and `Since` read as iterators over any `sqlite.Querier`; `Upcast` reads an old event type as a new one. `New` refuses a projector that neither handles nor ignores a type of its stream, and duplicate names. A `Runner` rebuilds an inline projector whose version changed into copies of the tables it names (`Tables`), a command per batch, and swaps them in with the last batch, so pages never read a table half built; a decider whose `Version` changed folds each stream again at its next command. Catch-up projectors (`After`) run after the commit from a checkpoint, woken by the writer, with the event's position as the idempotency key; an event that keeps failing parks the projector with its error in `Runner.Stats`. `Forget` and `Prune` delete events, and positions, from `AUTOINCREMENT`, are never handed out again. The tables `lith_events`, `lith_event_state` and `lith_projections` are created by the first command that needs them. `events/eventstest` tests a decider as given, when, then, and checks a JSON sample of every event type. While a projector rebuilds, new events still reach its live table through its new handlers, in a savepoint whose failure is logged and leaves the command alone; the batches drop the topics they touch, and only the swap touches the projector's topic. A projector whose table is missing fails `Runner.Run`, and in commands only those on its own stream kind. `LoadUntil`, `SinceUntil` and `StateAt` read a stream, the log and a decider's state as of a position. Through the writer with one inline projector, it appended 18,342 events a second with 200 producers and NORMAL, and rebuilt a projection of 100,000 events in about a second (`bench/RESULTS.md`).
- `events` and `prom`: `Runner.Stats` has the last position committed (`Head`) and each projector's `Lag` behind the last event of its stream kind, kept by the commits without a query, and `Store.Stats` counts the events committed by stream kind, the conflicts and the refolds. `prom.Sources` takes the runner (`Events`) and the store (`Store`) and exports `<namespace>_events_*`: `appended_total{stream}`, `conflicts_total`, `refolds_total`, `head_position`, and by projector `projector_position`, `projector_lag`, `projector_status` (a series per status, 1 for the current one) and `projector_attempts`. The lith apps dashboard has an Events row, and two alert rules fire for a projector parked for a minute and for a live catch-up projector more than 1,000 positions behind for 10 minutes.
- `events`: `Prune` takes an `events.Retention`: `Since` keeps the events stored from a time on, `Newest` the newest so many, and with both an event goes only when both let it go; `Limit` caps the events one call takes. `Compact` is `Prune` that closes the books: each stream that loses events keeps one, its last, rewritten in place with its position, version, time and metadata as a snapshot of the stream's state, an event type that the app defines on the stream and that the decider's `Evolve` and every projector handle. A rebuild after it makes the tables it made before, as-of reads stay right from the newest snapshot on, and a stream keeps one snapshot at most. It is the one place where a stored event changes; a fourth table, `lith_event_kinds`, records how far each kind was compacted. `Bounds` returns a kind's first and last position, 0 and 0 without events, the newest snapshot first after `Compact`. `Load`, `LoadUntil`, `Since`, `SinceUntil`, `StateAt` and `Bounds` read a database whose tables the first command has not made yet as one without events. `StateAt` refuses a position before a stream's snapshot.
- `writer`: `Tx.Local` and `Tx.SetLocal` keep a value per writer, for packages built on it that serve many databases, such as what `events` knows of each.
- `writer`: `Tx.Untouched(fn)` runs fn and drops the topics it touched, keeping its changes: for writes that no view reads yet.
- Docs and skill: the guide Event sourcing; the commands guide's event-sourced command and the board example run on `events`, and the review checklist has a section on events.
- Website: a ninth demo, Town in time: a town of tiles built together and event-sourced on `events`, a stream per tile with a decider and two inline projectors, and a slider that takes each tab back to any position of the log through a history table, the town as of each position a view that every tab there shares. The site runs an `events.Runner` and exports `lith_site_events_*`. The town's sweep keeps its newest 5,000 events and a snapshot of each tile from before them (`Compact`), so a rebuild makes the same town, and the badge in the stage's corner says past instead of live while a tab looks back.
- Website: a demo can be featured (`demo.Demo.Featured`): its card comes first and takes four cells, so nine cards fill every row on `/demos`, and on the landing page, which has five columns when the page is wide enough, it takes two. Town in time is featured.
- Template: the Caddy block is `deploy/app.caddy`, for `/etc/caddy/sites/`, and `deploy/observability` holds the app's blackbox probes and an Alloy file that ships its journal, with slog's level as a label, and its access log to Loki. `deploy/setup-host.sh` installs them into the folders a shared host's Prometheus and Alloy load, each only where that service is installed, and reloads Alloy, putting the old file back if Alloy refuses the new one. The CI deploy key is now optional. The guide Metrics and monitoring lists the folders and the labels; an app made from an earlier template can copy the folder and the script.
- `lith-new`: `app_` in the template becomes the app's name with `-` as `_`, for identifiers such as Alloy's component labels.
- The Grafana dashboard and alert rules for lith apps moved from `site/deploy/observability` to `deploy/observability` at the repository's root, with a README on installing them. They no longer filter on a scrape job: they match the metric names and the label `app`, the dashboard also filters by `slot`, and each alert fires for one app and slot.
- `edge`: `SlowLink` reports whether a request says its client is on a slow link: `Save-Data: on`, which browsers send when their user asked to save data, and lith's pages send on their stream's request from their own measurement; Chromium's client hints, `ECT` of slow-2g, 2g or 3g, `RTT` over 300 ms or `Downlink` under 0.8 Mbit/s, which Chromium sends once a document has asked for them with `Accept-CH: ECT, RTT, Downlink` (`NetworkHints`); the query parameter `net=slow`, which pages put in their stream's URL before they sent `Save-Data`, for the tabs still open from then.
- `live`: `Spec.Slow` marks a stream to a client on a slow link. It sends each view's newest frame 250 ms or more after the last, about four a second. A view's first frame goes out at once, and so does the frame of a view that sent nothing for 250 ms, which takes the frames that wait along: views that change together still arrive together, and an outcome is not held up. Heartbeats go out as before. On a phone with its CPU slowed four times on DevTools' Slow 4G and 3G presets, a tab of a Game of Life that steps ten times a second kept its main thread 54 to 56% busy instead of 89 to 90%, and its stream sent 2.7 to 2.9 KB/s instead of 5.2 to 6.2. A phone too slow for the page needs it on a fast link too: with the CPU slowed 15 times on an unthrottled link, the tab fell 94 to 98 s behind the board in five minutes without it, while the hub dropped no frame and no write waited, since the browser and the kernel held the frames; with it, the tab stayed within 1.2 s.
- `live`: a dirty view does not render while every stream that watches it still has a frame of it waiting. The first stream that takes its frame marks the view dirty again, and the next tick renders it as it is then, so a stream that falls behind sends the frame that waited, then the newest a tick later. A stream whose writes block costs no renders until its write deadline ends it, and a view that only slow streams watch renders about four times a second instead of at every tick: for 50 tabs with a view of their own that changes at every tick, 0.4 cores instead of 1.6 to 1.7 on slow streams, and 0.03 to 0.05 instead of 1.4 to 1.7 on streams whose client stopped reading. `Stats.RendersDeferred` counts the renders put off, and `lith/prom` exports it as `<namespace>_live_renders_deferred_total`. A view that one of its streams keeps up with renders at every change, as before.
- The template's page measures its link once as it starts, into `$_slow`: `navigator.connection`'s `saveData` or an effective type of 2g or 3g, or where that is missing, a document whose first byte came more than 300 ms after its request or that came at under 100 KB/s. Its stream's request then sends `Save-Data: on`, at the same URL as on a fast link, its documents send `Accept-CH`, and its stream handler sets `Spec.Slow` from `edge.SlowLink`.
- `live`: `NewestFrame`, `newest-frame.js` in `Scripts`, is a Datastar plugin that does in the page what the hub does for a stream: the newest frame of a view wins. A page too slow for its stream falls behind without the server noticing, since the browser holds the frames: Chromium then hands the page 2 MiB of the stream per read, which Datastar applies in one task without a paint, and Firefox keeps them in its parent process. With `data-newest-frame` on `<body>`, the page holds the stream's patch events, applies only the newest frame of each view among those that arrived together, and after a batch waits half as long as that batch took to apply. A page that keeps up applies every frame. When it drops more than half of its frames for 3 s, it sets `$_slow` and opens the stream again, which then sends `Save-Data: on` at the same URL, so Datastar aborts the old request. Serve it under `/static/` by its content's hash (`edge.Static.Add`) and load it after Datastar, through an import map that maps `'datastar'`; the template does, and its page now has that import map, with the request's CSP nonce. On lith's site, in headless Chromium 154 with its CPU slowed 15 times on an unthrottled link behind Caddy, a tab of the Game of Life asked for a slow stream within 2 s and stayed 0.68 s behind the board at the median over 2 minutes, 1.08 s at most, where it fell 42.6 s behind without the plugin; with every frame costing the page 300 ms more, Chromium 154 and Firefox 158 both asked after 2.8 s and stayed within 0.8 s.
- `edge` and the new module `minify`: `edge.Minify(fn)` has `edge.Static` minify its JavaScript and CSS, the files `NewStatic` reads and those `Add` gives it, before it names and precompresses them, so the hashed URL, the ETag and the brotli and gzip copies are all of the minified bytes. A file the function fails on, or shrinks by less than a twentieth, goes out as written, and the function never sees `*.min.js` or `*.min.css`, so a vendored build keeps the bytes its integrity hash pins: tdewolff takes 0.4% off the Datastar build, which a page that pins it would then refuse. `github.com/zweiundeins/lith/minify` has the function, `minify.Bytes`, on tdewolff/minify; an app opts in by importing it, and one that does not pulls in nothing. The template minifies unless it runs with `-dev`, which `go tool task dev` passes, so devtools show the files as written; its go.mod requires the module as it requires lith, and `lith-new` writes lith's version for both, or replaces both with `-lith`. The site minifies its CSS bundle and its scripts through it instead of its own code, and with `-dev` serves them as written. The template's stylesheet and `newest-frame.js` take 1,846 bytes under brotli instead of 3,189, `NewStatic` takes about 6 ms longer at startup, and the template's stripped binary is 644 KiB larger (`bench/RESULTS.md`).

## v0.2.0 (2026-10-14)

Streams are measured by memory: the budget books what each stream holds, sizes its window from its frames, and with `Refuse` caps the streams instead of a count. No API was removed. What to check in an app:

- A budget's `Limit` now covers each stream's encoder, 32 KiB besides and the frames the hub keeps, not only the encoders. The default, half the memory limit, needs no change; a `Limit` sized for encoders alone now lets fewer streams compress.
- `ZstdWindow` and `BrotliWindow` are the largest window a stream may get: each stream takes the smallest window that holds its frames. `MinWindow` no longer defaults to 18; set it only for pages whose frames refer back further than one write.
- With `Refuse`, a stream gets in only with room for a window that holds its frame, and its headers go out with its first frame. Open streams with `retry: 'error'` and leave `live.Options.MaxStreams` at its default, as a backstop.
- A view that one stream watches, such as a tab's own, no longer keeps its frame: a stream that joins it gets a frame rendered in the next tick.

- `sse`: `ReadSignals` reads a request's Datastar signals for any method: the `datastar` query parameter of GET, HEAD and DELETE, the JSON body of the others, `@query`'s QUERY included. It caps the body at 1 MiB (`ReadSignalsLimit` for another cap), takes a request without signals as none, and reads the body to its end, so that over HTTP/1.1 a handler that waits before it answers still notices a client that left. Called after `Open`, it returns `ErrBodyConsumed`.
- `edge`: `Compress` compresses the answers to QUERY as it does GET's.
- `sse`: `PatchElements` and the other events split HTML without a carriage return with `bytes.IndexByte`: a 230 KB page takes 40 µs instead of 342.
- `sse`: a budget books what its streams hold, not only their encoders: each stream's tier, 32 KiB for the rest of the stream (its state, its goroutines' stacks, net/http's buffers), and what `Budget.Hold` books, such as the frames a hub keeps. `Limit`, half the process's memory limit by default, now covers all of it; the other half stays for the rest of the app and for the garbage between collections. `BudgetStats.Frames` reports what `Hold` booked. Without `Refuse`, uncompressed streams may take the total beyond the limit.
- `sse`: a stream's tier is picked at its first write, from its largest write: the window must hold that frame with a sixteenth to spare, or a frame cannot refer to the one before. A brotli stream takes that window and no larger one, at quality 4 while the budget stays at most half full, then at quality 3, and only when that does not fit, quality 3 at 2^16, which compresses each frame alone; it goes out uncompressed only when even that does not fit. A zstd stream takes the largest tier within its fair share, moves down no further than its frame's window, takes 2^15 only when that window does not fit, and moves up again at a write once room frees up. `MinWindow` no longer defaults to 18: unset, the frames decide; set, it is the smallest window a stream's frames need, for pages whose frames refer back further than one write. With a limit, an unset `ZstdWindow` or `BrotliWindow` lets the budget go up to `MaxWindow`. In 150 MiB, 114 brotli tabs with a 230 KB view each hold 2^18, and 168 zstd tabs. The tiers are booked from measurements at 50 to 230 KB: brotli's 7 to 31% lower, zstd's 32 to 48 KiB higher. Apps that set `MinWindow` to their largest frame can drop it.
- `sse`: `Stream.Upgrade` returns a channel that the stream's budget closes when the stream holds a brotli window below its frames, or went out uncompressed, and a stream opened now would get a window that holds them: at most one stream a second. `BudgetStats.Reopened` counts them.
- `live`: the hub books the frames it keeps in the streams' budget, once for all the streams that watch a view: a `[]byte` frame at its length and 8 KiB, another by its `Len() int` method. A stream with `Spec.Reconnect` ends with `sse.Reconnect` when its budget has a better tier for it, and the page opens it again; the same stream ID at most once a minute, a stream without an ID after a minute.
- `live`: the hub keeps a view's newest frame only while two or more streams watch it. Of a view that one stream watches, such as a tab's own, it keeps the frame's length and hash once the stream has the frame: a render that repeats it still goes to no stream, the budget books nothing for it, and a stream that joins the view gets a frame rendered in the next tick. That saves about 235 KiB a tab with a 233 KB view of its own, 34 MiB for 150 such tabs, and a budget with `Refuse` no longer goes past its limit by the frame of a tab that `Open` has just let in. A frame that is not `[]byte` has no hash, and the hub keeps it as before. Each `[]byte` frame is hashed once as it renders, about 16 µs for 233 KB.
- `sse`: with `Refuse`, a budget lets a stream in only with room for 32 KiB and the smallest tier of its coding whose window holds its frame: `Options.Frame`, which `live`'s `Serve` sets from the stream's first frames (unset, the coding's smallest tier). It also turns away a stream that compresses nothing (its client accepts no coding, or `NoCompression` is set) when its 32 KiB do not fit. A stream let in keeps a window that holds its frame until it closes: a zstd stream keeps that tier booked before its first write and while it hibernates, and moves no lower when the budget fills or a lower limit asks it to; a brotli stream takes no window below its frame. When the budget turns a stream away, the zstd streams above their frame's window move down to it at their next write, until the stream would fit. A stream whose frames outgrow its window later keeps its tier and sends more bytes a frame until it gets a larger one; it is never cut off. So no stream the budget lets in goes out uncompressed, in raw blocks or with a window below its frame, and memory caps the streams: an app with `Refuse` leaves `live.Options.MaxStreams` at its default as a backstop, and its pages open their streams with `retry: 'error'`. In 120 MiB, 134 zstd tabs with a 233 KB view each get in, all at 2^18, or 91 brotli tabs, and the others get a 503. Before, 150 MiB let in 175 zstd tabs with a 230 KB view, most of them at 2^15 to 2^17, where a frame took 4 to 35 KB instead of about 60 bytes.
- `live`: `Serve` opens a stream once the first frames of its views are there, or the tick that renders them has ended, and gives their length to the budget (`sse.Options.Frame`), which with `Refuse` answers 503 when no window that holds them fits. The response's headers now go out with the first frame: on a hub that ticks every 50 ms, 24 ms later at the median, while the first frame comes as soon as before. A view that `Watch` gives a stream that the budget then turns away waits for the next stream with its ID, as it does while none is open.
- `prom`: `sse_budget_frames_bytes` and `sse_budget_reopened_total`; the limit and the reservation cover what the streams hold.
- `sse`: a brotli stream flushes its encoder every 16 KiB of a frame at quality 3 and every 32 KiB at 4. Without those flushes brotli extends a copy into the next input block without hashing it, so after a change in a large frame it lost the frame before and coded the rest in short pieces: a 230 KB board at quality 3 and 2^18 took 3,173 bytes a frame and now takes 259, a 230 KB data table that scrolls 5,756 and now 227 (quality 4: 2,382 and 140, 3,450 and 134). The encoder's heap no longer grows with the frame: at 230 KB, quality 3 at 2^18 held 1,554 KiB against the 1,312 its tier booked, and now holds 1,083; quality 4 at 2^18 2,370 against 2,192, now 1,603. Each flush costs a metablock header: a 230 KB list with 20 changes spread through it takes 676 bytes a frame instead of 363, and a 50 KB board at quality 4 50 instead of 34. The CPU per frame of a 230 KB frame changes by 13% less to 30% more.

## v0.1.1 (2026-10-14)

- `sse`: with `ZstdLowMemory` set and a memory budget (every `live` hub has one), a client that accepts brotli but not zstd, such as Safari, got its stream uncompressed: the low-memory filter dropped the brotli tiers too. It now narrows zstd's tiers only. Apps that set `ZstdLowMemory` should update.

## v0.1.0 (2026-10-13)

The first release: the runtime for Go, SQLite and Datastar apps, with a template for new apps, a skill for coding agents and the website at lith.zweiundeins.gmbh. It needs Go 1.27 and builds with `CGO_ENABLED=0`.

### Packages

- `sqlite`: one write connection and a `query_only` read pool; pragmas; migrations by `user_version` or a project's own runner; read-only opens; `View` and `ViewValue` in one snapshot, joining a transaction a ctx carries; `VACUUM INTO` backups. Each read connection keeps the 128 statements it ran last prepared.
- `writer`: the single writer. `Send`, `Do` and `DoValue` queue commands, which run in batches of one transaction with a savepoint each, on statements prepared once; `Once` and `OnceResult` for requests a client retries; `Flush`; `Exclusive` for work between batches; checkpoints and `PRAGMA optimize`.
- `live`: commits touch topics, topics mark views dirty, and each tick renders every dirty view once, in one read transaction per worker, for all the streams that watch it. Presence, `Every`, `Watch` and `Unwatch`, `WriteTick`, a stream cap, heartbeats, and `Spec.Reconnect`, which ends each stream with `sse.Reconnect` when the server stops, so that pages open their stream again on the next process.
- `sse`: Datastar's events, formatted once and written to many streams; zstd, brotli or gzip per stream, with a deadline on every write; a memory budget that shrinks the streams' windows as more open; idle streams that give their encoder back (`Hibernate`).
- `edge`: sessions, CSRF, the client's address behind a proxy, a CSP with a nonce, compression, precompressed static files, rate limiters, request logs, health checks.
- `tenant`: one open database per account, refcounted, evicted at a soft cap.
- `dbmetrics`: statement timing and a slow-query log through a wrapping driver.
- `loadtest`: the writer and the render loop under load, in process, without HTTP.
- `backup` (a module of its own): Litestream to S3, a restore when the file is missing, snapshots, a daily verify.
- `dbmetrics/prom` and `prom` (modules of their own): the statements', the writer's, the hub's and the stream budget's numbers in Prometheus.

### Defaults to know

- `synchronous=NORMAL`: a power loss or a kernel crash can undo the commits of the last 35 seconds or so; a crash of the process loses none. `sqlite.Options{Synchronous: "FULL"}` syncs every batch.
- The streams share a memory budget of half of GOMEMLIMIT, or of the cgroup's limit: a few streams compress with 512 KiB windows, many with 256 KiB, and the rest go out uncompressed, or not at all with `Refuse`.
- An idle stream keeps its encoder until `live.Options.Hibernate` is set.
- A page opens its stream with `retry: 'error'` from an element with an id, the one `Spec.Reconnect` names.

### Tools

- `cmd/lith-new` copies the template into a new module that requires the lith it ran from: a guestbook with tests, CI, a systemd unit, a Caddy block, a deploy script with rollback and a backup timer.
- `skills/lith`: the rules for coding agents, with review commands, Datastar notes, recipes and performance numbers.
- `bench`: the writer, render and stream benchmarks, with the commands to run them again (`bench/RESULTS.md`).

### Website

lith.zweiundeins.gmbh runs on lith, from `site/`: the landing page, the docs (guides that follow one app, Datastar notes, performance, the package reference from the doc comments, a review checklist and this changelog), and eight live demos: a guestbook, a writer race, a stream inspector, a pixel canvas, a shared board, a cursor party, a Game of Life and a million checkboxes.

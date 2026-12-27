---
title: Migrations, jobs and imports
nav: Migrations and jobs
headline: Migrations, background jobs, imports and sweeps
summary: The schema as numbered SQL files, work a transaction cannot hold, imports, large updates and deletes, background jobs, sweeps and checkpoints.
order: 3
---

## Migrations

The schema lives in numbered files, `NNN_name.sql`, embedded into the binary. `sqlite.Open` applies the files numbered above the database's `PRAGMA user_version` in order, each in a transaction of its own, and sets `user_version` to the file's number with it:

```go source=site/internal/docs/example/board/migrations/migrations.go
// Package migrations holds the board's schema: NNN_name.sql files that
// sqlite.Open applies in order, each once.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
```

```go
db, err := sqlite.Open(ctx, "data/board.db", sqlite.Options{Migrations: migrations.FS})
```

While the files run, foreign keys are off, as SQLite's procedure for changing a table's schema asks: rebuilding a table would otherwise cascade the deletes of its old copy. `PRAGMA foreign_key_check` runs before each file commits instead, and a violation fails the migration. A database whose `user_version` is above the newest file is refused: an older binary does not run on a newer schema, which matters on a rollback.

Rules that keep this working:

- Add a file for every change. Never edit a file that has shipped: databases that ran it never run it again.
- Two branches must not use the same number for different files. The second one to merge renumbers.
- Keys are `INTEGER PRIMARY KEY`, or time-ordered. A random key, such as a UUIDv4, scatters inserts over the table's B-tree; keep random tokens on small tables. A table keyed by several columns is `WITHOUT ROWID`, like the board's `tab_state`:

```sql source=site/internal/docs/example/board/migrations/002_tabs.sql
CREATE TABLE tab_state (
    sid    TEXT NOT NULL,
    tab_id TEXT NOT NULL,
    data   TEXT NOT NULL,    -- JSON of TabState
    seen   INTEGER NOT NULL, -- unix seconds, for the sweep
    PRIMARY KEY (sid, tab_id)
) WITHOUT ROWID;
```

A project that keeps its own migration runner, with a `schema_migrations` table say, passes it as `Options.Migrate` instead of `Migrations`. `Open` calls it with the write connection before the read pool opens; a runner that turns `foreign_keys` off must turn it on again, since the writer takes that connection over. `sqlite.Migrate(ctx, db, fsys)` is the built-in runner on its own, for a test or a tool.

## Work a transaction cannot hold

`PRAGMA foreign_keys` does nothing inside a transaction, and SQLite refuses `ATTACH`, `DETACH` and `VACUUM` there. A command runs inside the batch's transaction, so such work goes through `w.Exclusive(ctx, fn)`: the writer finishes the batch it is in, then runs `fn` on its own connection, outside any transaction. Commands that arrive meanwhile wait and run after it, in order.

```go source=site/internal/docs/example/board/commands.go
func ImportFile(ctx context.Context, w *writer.Writer, path string) error {
	return w.Exclusive(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS src`, path); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE src`)
		tx, err := conn.BeginTx(ctx, nil) // BEGIN IMMEDIATE, as every transaction on the write connection
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, q := range []string{
			`INSERT INTO boards SELECT * FROM src.boards`,
			`INSERT INTO lanes SELECT * FROM src.lanes`,
			`INSERT INTO cards SELECT * FROM src.cards`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}
```

What `fn` has to do:

- Restore every pragma it changes and detach what it attaches, on its error paths too. A `defer` with `context.WithoutCancel(ctx)` still runs when the request that started it is gone.
- End the transactions it begins. One left open is rolled back, and `Exclusive` returns an error that says so.
- Never wait for the writer: `Do`, `Flush` or another `Exclusive` inside `fn` waits for the writer, which waits for `fn`.
- Tell the views what changed. `Exclusive` reaches no `OnCommit`, so call `hub.Changed` with the topics, or `hub.MarkAll()`, once it returns.

`fn` may change the schema: the writer prepares its statements again afterwards. If `ctx` ends before `fn`'s turn, `fn` does not run; once it has begun, `Exclusive` waits for it. A second connection that writes beside the writer is the thing `Exclusive` replaces: a transaction on it that runs past the busy timeout makes the writer's batches fail with `SQLITE_BUSY`.

Every command waits while `fn` runs, so an import that a command's transaction can hold goes through commands instead.

## Bulk imports

A large import goes to the writer in chunks of a few thousand rows, each a command, so the commands of the people using the app get their turn between two chunks. Sort each chunk by its primary key first: sorted keys append to the table's B-tree, where random ones would land all over it.

```go source=site/internal/docs/example/board/commands.go
// Import inserts cards in commands of 2,000, sorted by id: other commands
// get their turn between two chunks, and sorted keys append to the
// table's B-tree where random ones would land all over it.
func Import(ctx context.Context, w *writer.Writer, cards []Card) error {
	slices.SortFunc(cards, func(a, b Card) int { return cmp.Compare(a.ID, b.ID) })
	for chunk := range slices.Chunk(cards, 2000) {
		if err := w.Do(ctx, ImportCards{Cards: chunk}); err != nil {
			return err
		}
	}
	return nil
}
```

Each chunk is a transaction of its own. An import that must land whole or not at all is one command, or one `Exclusive`.

## Large updates and deletes

Some writes change most of a large table at once: deleting the rows a full pass of a sync did not see, clearing every cached rendering before a one-time re-render, rebuilding a full-text index. One statement does it, but the writer runs one thing at a time, so every other command waits until it ends, and then for the checkpoint of what it wrote. Split such a write into commands by rowid range, sent one after the other:

```go
const chunk = 1000 // rows of about 4 KB: about 24 ms of writing each
var last int64
if err := db.R.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM comments`).Scan(&last); err != nil {
	return err
}
for lo := int64(1); lo <= last; lo += chunk {
	part := writer.Func(func(tx *writer.Tx) error {
		_, err := tx.Exec(`UPDATE comments SET html = NULL WHERE id BETWEEN ? AND ? AND html IS NOT NULL`, lo, lo+chunk-1)
		tx.Touch("comments")
		return err
	})
	if err := w.Do(ctx, part); err != nil {
		return err
	}
}
```

`BenchmarkLargeWrite` measured what each way costs, on 2026-10-19 and 2026-10-20 on the development machine with NORMAL: a table of 45,000 comments of about 4 KB each, 185 MB, while 200 producers sent 800 commands a second and 200 streams watched a board that rendered in every tick ([the measurements](/docs/performance/writer#large-updates-and-deletes)).

- **One command** cleared every comment's HTML in 0.33 s, then the writer checkpointed the 186 MB it had written to the WAL, for another 0.36 s. Other commands waited up to 0.68 s, half of them more than 0.52 s. The hub kept ticking, but without commits it had nothing new to render, so the pages got no frame for up to 0.66 s. The WAL stayed at 186 MB: the writer truncates it only after a second without commands. Up to v0.4.0 the command ran in a savepoint, and the same update took 0.47 s.
- **Commands of 1,000 rows** took 1.07 s in all, twice as long, and no other command waited longer than 45 ms. The board rendered in every tick, the longest gap between two frames 51 ms, and the WAL stayed at 8.3 MB. Commands of 5,000 rows took 0.89 s, held other commands up to 163 ms and the frames about 150 ms apart.
- **With `writer.Options.CheckpointAside`** the checkpoints run on a connection of their own, beside the batches. After the update in one command, other commands waited up to 0.34 s, the update's own time, and the pages 0.33 s; in commands of 1,000 rows it took 0.73 s in all, and the WAL grew to 15 MB, by what the batches wrote while a checkpoint ran.
- **`Exclusive`** with one transaction wrote the update in 0.34 s, and held commands and pages as long as one command does.

Start with a chunk that writes for about one tick, 50 ms, and size it by bytes rather than by rows: a thousand rows of 4 KB take about 24 ms. With `synchronous=FULL` the same chunks cost each waiting command a few milliseconds more.

A delete can be far cheaper than an update of the same rows: deleting all 45,000 comments in one command took 102 ms, and the WAL did not grow. Measure the app's own delete before splitting it; in commands of 5,000 rows, other commands waited at most 18 ms.

`Exclusive` is right when the change must land whole and a pause is acceptable, such as a step of a deploy or a maintenance window, and for work a transaction cannot hold. It reaches no `OnCommit`, so call `hub.Changed` or `hub.MarkAll()` once it returns. A chunked write is visible half done between its chunks; one that must not be is one command or one `Exclusive`.

An FTS5 index rebuild (`INSERT INTO fts (fts) VALUES ('rebuild')`) of the 45,000 comments took 2.77 s, one statement with no range: every command waited, and the pages got no frame for 2.9 s. Where that pause is too long, fill a new index in rowid chunks instead; the benchmark does not measure that.

## Background jobs

A job does its slow part outside the writer and hands the result over as a command. The board's mail sender reads the outbox from the read pool, sends each mail over the network, and deletes its row with a command:

```go source=site/internal/docs/example/board/outbox.go
// Run sends what the outbox holds whenever Wake is called, and once a
// minute besides, until ctx ends. Start it from main, like every job.
func (o *Outbox) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := o.flush(ctx); err != nil && ctx.Err() == nil {
			o.log.Warn("outbox", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-o.wake:
		case <-t.C:
		}
	}
}
```

```go source=site/internal/docs/example/board/outbox.go
for _, m := range waiting {
	if err := o.send(ctx, m.to, m.subject); err != nil {
		return err
	}
	sent := writer.Func(func(tx *writer.Tx) error {
		_, err := tx.Exec(`DELETE FROM outbox WHERE id = ?`, m.id)
		return err
	})
	if err := o.w.Do(ctx, sent); err != nil {
		return err
	}
}
```

A mail whose row the job could not delete goes out again on the next pass: the receiver may get it twice, and never zero times. Start every job from `main`, on a context that ends at shutdown, and wait for it before the writer closes. A job that nothing starts does nothing.

The outbox above shows the pattern. For an app's mail, take the package that lith brings.

## Sending mail

[`lith/mail/outbox`](/docs/reference/mail-outbox) keeps the queue in a table of its own, `lith_mail`, and [`lith/mail`](/docs/reference/mail) speaks SMTP. A command queues the mail in the transaction of the change that causes it, so an invitation that was refused mails nobody, and a stored one is mailed even if the process stops a moment later:

```go source=mail/outbox/example_test.go
func (c Invite) Apply(tx *writer.Tx) error {
	if _, err := tx.Exec(`INSERT INTO invites (board, email) VALUES (?, ?)`, c.Board, c.Email); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = outbox.Queue(tx, outbox.Mail{To: c.Email, Kind: "invite", Data: data, Expires: time.Now().Add(72 * time.Hour)})
	return err
}
```

The row holds what the mail is about, not the finished mail. `Render` writes it just before it goes out, from one read snapshot, and returns `outbox.Skip` when it has lost its point:

```go source=mail/outbox/example_test.go
// render writes a mail as its row and the database stand now.
func render(ctx context.Context, q sqlite.Querier, m outbox.Mail) (mail.Message, error) {
	var c Invite
	if err := json.Unmarshal(m.Data, &c); err != nil {
		return mail.Message{}, err
	}
	var name string
	var open bool
	err := q.QueryRowContext(ctx, `SELECT name, EXISTS (SELECT 1 FROM invites WHERE board = b.id AND email = ?) FROM boards b WHERE id = ?`,
		c.Email, c.Board).Scan(&name, &open)
	if errors.Is(err, sql.ErrNoRows) {
		return mail.Message{}, outbox.Skip("the board was deleted")
	}
	if err != nil {
		return mail.Message{}, err
	}
	if !open {
		return mail.Message{}, outbox.Skip("the invitation was withdrawn")
	}
	return mail.Message{To: m.To, Subject: "Join " + name, Text: "You are invited to the board " + name + "."}, nil
}
```

```go source=mail/outbox/example_test.go
box, err := outbox.New(db, w, outbox.Options{
	Sender: mail.SMTP{Host: "smtp.example.com", Port: 587, User: "board", Password: password,
		From: netmail.Address{Name: "Board", Address: "hello@example.com"}},
	Render: render,
	Limits: outbox.Limits{PerHour: 200, PerRecipientHour: 10},
})
if err != nil {
	return err
}
return box.Run(ctx)
```

- **Failures.** A mail that fails is tried again after a minute, then after twice that, up to every two hours, for three days (`Options.GiveUp`). An unknown recipient or a mail that is too large is given up at once, and so is one for which `Render` returns a `*mail.Refused`. A refused login, a closed relay or a used-up quota is not, as the mail goes out once that is settled. After a few failures in a row the rest waits for the next look at the queue, a minute later or when a command queues another mail. A mail whose attempts each end the process, such as a report that does not fit in memory, is given up in the same time.
- **Addresses.** An umlaut domain is stored and sent in its `xn--` form. An address with quotes, `%` or `!` before the `@` fails: a server may pass such a mail on to another domain than the one after the `@`.
- **The greeting.** `SMTP` greets the server with the host name if that is a full domain name, else with the connection's address, as a container's name is refused by many servers. `SMTP.Hello` sets another name.
- **Limits.** `Limits` hold mails back per hour, day and recipient, counted from the database's table, so a restart changes nothing, and tenants with a database each do not share them. The last tenth of the hour's and the day's is for `Urgent` mails: a sign-in link does not wait behind a newsletter. Give a mail that goes stale an `Expires`.
- **Twice, never zero times.** After a crash between the server's answer and the commit that records it, the mail goes out again, under the same Message-ID. A stop is no crash: `Run` gives the mail under way five more seconds. A server that takes a mail and never answers gets two more copies, hours apart, and then none. One that hangs up instead of answering most often has not taken the mail, so it gets up to seven more, over 63 hours: a proxy in front of it that closes slow connections can make each a delivered copy, so its timeout belongs above the server's.
- **Secrets.** `Secret` wipes a sign-in link's data from its row once the mail is done. The database file keeps the bytes until SQLite reuses their space, and the WAL and a backup's replica as long as they keep old pages, so the link itself has to run out. Or keep it out of the row: `Render` may wait for a command that stores the hash of a new token, and put the token in the mail. `mail.Log`, which prints mails instead of sending them, is for development.
- **An operator's page.** `outbox.List` shows each mail's state and why it waits or failed. A column that refers to `lith_mail` needs `ON DELETE SET NULL` or `CASCADE`, or the old mails it names are never deleted. A view over it names `outbox.Topic`.
- **Tests.** `box.Flush(ctx)` sends what is due and returns, without `Run`: give the Outbox a `mail.SenderFunc` that keeps the mails, and look at them.

Run one Outbox per database, start it from `main`, and wait for `Run` before the writer closes.

## Sweeps

Every table that grows needs a rule for what it keeps, and a sweep that enforces it. The board's sweep forgets quiet tabs, old preferences and long-archived cards, with their event streams ([Event sourcing](/docs/guides/events#retention) has `forgetCards`):

```go source=site/internal/docs/example/board/commands.go
func (c Sweep) Apply(tx *writer.Tx) error {
	month := c.At.AddDate(0, -1, 0).Unix()
	if err := forgetCards(tx, month); err != nil {
		return err
	}
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{`DELETE FROM tab_state WHERE seen < ?`, c.At.Add(-TabTTL).Unix()},
		{`DELETE FROM prefs WHERE seen < ?`, c.At.AddDate(-1, 0, 0).Unix()},
		{`DELETE FROM card_history WHERE card_id IN (SELECT id FROM cards WHERE archived < ?)`, month},
		{`DELETE FROM cards WHERE archived < ?`, month},
	} {
		if _, err := tx.Exec(q.sql, q.arg); err != nil {
			return err
		}
	}
	return nil // archived cards show on no board: no topic changed
}
```

A sweep that deletes rows a page shows touches their topics, so the pages drop them in the next tick. The template starts its sweep from `main`, every hour, together with `writer.PruneOnce`, which forgets the op ids of [`Once` and `OnceResult`](/docs/guides/commands#op-ids-and-retries):

```go source=template/cmd/app/main.go
func sweep(ctx context.Context, w *writer.Writer, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, cmd := range []writer.Command{guestbook.Sweep{At: time.Now()}, writer.PruneOnce(24 * time.Hour)} {
			if err := w.Do(ctx, cmd); err != nil && ctx.Err() == nil {
				log.Warn("sweep", "err", err)
			}
		}
	}
}
```

## Checkpoints and optimize

In WAL mode, SQLite appends commits to the `-wal` file and a checkpoint copies them back into the database file. `sqlite.Options.Checkpoint` says who does that:

| Mode | Who checkpoints | For |
| --- | --- | --- |
| `CheckpointAuto` (the default) | SQLite, inside the commit that brings the WAL past 1000 pages | tools and tests |
| `CheckpointWriter` | the writer, between batches (or beside them, with `writer.Options.CheckpointAside`): a passive checkpoint every 1000 pages written, and one that truncates the WAL after a second without commands | apps without Litestream |
| `CheckpointExternal` | another process, such as Litestream | apps that replicate ([Backups](/docs/guides/backups)) |

With `CheckpointAuto`, the commit that runs the checkpoint takes longer: in lith's writer benchmark the slowest 1% of transactions took 7 to 26 ms, against 3.0 to 5.3 ms with `CheckpointWriter` ([Performance](/docs/performance/writer#checkpoints)). The template and this site use `CheckpointWriter`. Give checkpoints one owner: with Litestream attached, a checkpoint it did not make can remove WAL frames it has not copied yet.

The writer also runs `PRAGMA optimize` every six hours between batches (`writer.Options.OptimizeEvery`) and once more on `Close`.

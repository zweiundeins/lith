---
title: mail/outbox
headline: lith/mail/outbox: a durable mail queue on SQLite
summary: Queues mails in the app's database and sends them outside the writer.
description: Reference for lith/mail/outbox: queue mails in the command that causes them, then send them with retries, limits and a recorded state for each mail.
order: 11
---

Import path `github.com/zweiundeins/lith/mail/outbox`. Generated from the doc comments in [mail/outbox/](https://github.com/zweiundeins/lith/tree/main/mail/outbox).

A command queues a mail with Queue, so the mail is stored if and only if the command's change is. An Outbox renders each due row and hands it to a mail.Sender, tries again after a failure, and keeps to the limits of the mail server.

```go
err := w.Do(ctx, writer.Func(func(tx *writer.Tx) error {
	// ... the change ...
	_, err := outbox.Queue(tx, outbox.Mail{To: email, Kind: "welcome", Data: data})
	return err
}))

box, err := outbox.New(db, w, outbox.Options{Sender: smtp, Render: render})
go box.Run(ctx) // cancel ctx and wait for Run before closing the writer
```

The limits are per database. An app with a database per tenant and one mail server for all of them keeps the queue in a database that they share.

#### At least once {#hdr-At_least_once}

A mail can go out twice: after a crash between the server's answer and the commit that records it, the row is due again. Both copies carry the same Message-ID. An ordinary stop does not do it: Run waits for the answer of the mail under way, for up to five seconds. A server that takes a mail and does not answer within three minutes gets it again after an hour, and once more two hours later: then the mail ends as Failed. One that hangs up instead gets at most eight, spread over 63 hours.

Run one Outbox per database. While two processes overlap in a deploy both may run: each mail is claimed in a command before it is sent, so only one of them sends it.

#### Secrets {#hdr-Secrets}

A Secret mail's Data is wiped from its row once the mail is done, and Forget deletes rows, but their bytes stay in the database file until SQLite reuses the space, and in the WAL and a replica as long as those keep old pages. What protects a sign-in link is that the link itself runs out, or that it never is in Data: Options.Render can make the token as the mail goes out.

Sent says that the mail server accepted the mail, not that the address exists: many servers accept any recipient from a signed-in sender, and a bounce comes later, as a mail to the sender, which the outbox never sees.

## Constants

```go
const (
	Waiting = "waiting" // to be sent, perhaps after a failed attempt or a limit
	Sent    = "sent"    // the mail server accepted it
	Skipped = "skipped" // Render returned Skip, or it expired
	Failed  = "failed"  // refused, or given up after Options.GiveUp
)
```

A mail's state. Every mail starts as Waiting and ends as one of the others.

```go
const Topic = "lith:mail"
```

Topic is touched by every command that changes a mail: a view over List names it.

## Functions

### func Forget {#Forget}

```go
func Forget(tx *writer.Tx, key, to string) error
```

Forget deletes every mail of key and every mail to the address to, in any state: for a person whose account is deleted. An empty key or address matches nothing, and a name beside an address makes no difference. The deleted mails no longer count towards the Limits.

### func LastSent {#LastSent}

```go
func LastSent(ctx context.Context, q sqlite.Querier, key, kind string) (time.Time, error)
```

LastSent returns when a mail of key and kind last went out, as far back as Options.Keep, or the zero time.

### func Queue {#Queue}

```go
func Queue(tx *writer.Tx, m Mail) (int64, error)
```

Queue stores m in the command's transaction and wakes the Outbox once the command has committed. It returns the mail's ID. An empty To or Kind is an error, which undoes the command: check for a person without an address first. A malformed address is no error here: that mail ends as Failed.

### func SetData {#SetData}

```go
func SetData(tx *writer.Tx, id int64, data []byte) error
```

SetData replaces the Data of a mail that Pending returned in the same command. It fails for any mail that an attempt has started on.

### func Skip {#Skip}

```go
func Skip(reason string) error
```

Skip is what Render returns for a mail that is not to be sent any more, such as one about messages that were read meanwhile. List shows the reason.

## Types

### type Entry {#Entry}

```go
type Entry struct {
	ID       int64
	To       string
	Kind     string
	Key      string
	State    string
	Reason   string // the last error, the limit that holds the mail, or why it was skipped
	Attempts int
	Queued   time.Time
	Due      time.Time // when a Waiting mail is tried next, limits aside
	Ended    time.Time // when it was sent, skipped or given up
}
```

Entry is a mail as List shows it, without its Data.

#### func List {#List}

```go
func List(ctx context.Context, q sqlite.Querier, f Filter) ([]Entry, error)
```

List returns the newest mails first, for an operator's page. Finished mails stay for Options.Keep.

### type Filter {#Filter}

```go
type Filter struct {
	State  string
	To     string
	Kind   string
	Key    string
	Before int64 // only IDs below this: the last ID of the page before
	Limit  int   // 100 if zero
}
```

Filter narrows List; zero fields do not filter.

### type Limits {#Limits}

```go
type Limits struct {
	// PerHour and PerDay are over the last 60 minutes and 24 hours. The
	// last tenth of each, rounded down, is for Urgent mails.
	PerHour, PerDay int
	// PerRecipientHour counts per address, for Urgent mails too.
	PerRecipientHour int
	// Gap is the least time between two sends.
	Gap time.Duration
}
```

Limits hold mails back until they fit; they drop none. Zero is no limit. They count the mails sent as this database's table has them, so a restart changes nothing, and Outboxes of several databases do not share them.

### type Mail {#Mail}

```go
type Mail struct {
	ID   int64  // Queue ignores it and returns the new one
	To   string // "ada@example.com" or "Ada <ada@example.com>"
	Kind string // which mail it is, for Render
	// Key is the app's own reference, such as "person:7", for Pending,
	// LastSent and Forget. It may be empty. Name the person, not a group or
	// an account: Pending takes two mails of one key and kind for the same.
	Key  string
	Data []byte // JSON, or any other text
	// Urgent mails go first and may use the last tenth of the limits: for
	// a person who waits for the mail, such as at the sign-in.
	Urgent bool
	// Secret wipes Data once the mail is sent, skipped or failed.
	Secret    bool
	NotBefore time.Time // zero for now
	// Expires skips the mail if it is still waiting then; zero for never.
	Expires time.Time
}
```

Mail is a mail in the queue: what Render needs to write it, not the finished mail.

#### func Pending {#Pending}

```go
func Pending(tx *writer.Tx, key, kind string) (m Mail, ok bool, err error)
```

Pending returns the newest mail of key and kind that no attempt has started on and that has not expired, so that a command can add to it with SetData instead of queueing another. ok is false if there is none, and for an empty key, whose mails may be to anybody.

### type Options {#Options}

```go
type Options struct {
	// Sender gets four minutes for a mail, Render included, or as long as a
	// mail.SMTP with a longer Timeout needs. The Timeout of an SMTP inside a
	// SenderFunc is not seen: keep it at 30s or less there, or a slow answer
	// is cut off and the mail goes out again.
	Sender mail.Sender
	// Render writes a mail from its row. q is a read transaction of its
	// own, so all of Render reads one state of the database, the one of
	// now rather than of when the mail was queued. It returns Skip for a
	// mail that is no longer worth sending, and a *mail.Refused for one that
	// it can never write. Any other error is logged and tried again. Render
	// must not call the network. It leaves the Message's ID to the Outbox,
	// and may leave out To: the limits, List and Forget go by the row's.
	//
	// Render may wait for a command (Writer.Do), such as one that stores the
	// hash of a new sign-in token, so that the token itself is in no row. q
	// need not see what that command wrote, and every attempt calls Render
	// again: each makes a token of its own.
	Render func(ctx context.Context, q sqlite.Querier, m Mail) (mail.Message, error)
	Limits Limits
	// GiveUp is how long a mail that keeps failing is tried (default 72h):
	// the waits between its attempts, added up. They double from a minute up
	// to two hours. Time that a limit holds the mail or the app does not run
	// is not counted.
	GiveUp time.Duration
	// Keep is how long sent, skipped and failed mails stay in the table
	// (default 30 days, at least 24h). A column of the app's that refers to
	// lith_mail needs ON DELETE SET NULL or CASCADE, or no mail that it names
	// can be deleted.
	Keep time.Duration
	Log  *slog.Logger     // slog.Default() if nil
	Now  func() time.Time // time.Now if nil; Queue always stamps with time.Now
}
```

Options configure an Outbox. Sender and Render are required.

### type Outbox {#Outbox}

```go
type Outbox struct {
	// contains filtered or unexported fields
}
```

Outbox sends the queued mails of one database.

#### func New {#New}

```go
func New(db *sqlite.DB, w *writer.Writer, o Options) (*Outbox, error)
```

New returns an Outbox for db, whose writer is w. It touches neither: Run does the work.

##### Example {#example-New}

main starts the Outbox like any job, and waits for it before it closes the writer.

```go
package outbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	netmail "net/mail"
	"time"

	"github.com/zweiundeins/lith/mail"
	"github.com/zweiundeins/lith/mail/outbox"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

// Invite adds a person to a board and mails them. The mail exists if and
// only if the invitation does.
type Invite struct {
	Board int64
	Email string
}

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

// main starts the Outbox like any job, and waits for it before it closes the
// writer.
func ExampleNew() {
	run := func(ctx context.Context, db *sqlite.DB, w *writer.Writer, password string) error {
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
	}
	_ = run
}
```

#### func (*Outbox) Flush {#Outbox.Flush}

```go
func (b *Outbox) Flush(ctx context.Context) error
```

Flush sends the mails that are due and returns once nothing more can go now, as Run does at each look. It is for tests and one-off commands, which need no Run, and may be called beside it: it waits for a look under way, until ctx ends. A mail that fails is no error of Flush: List has its state and reason.

#### func (*Outbox) Run {#Outbox.Run}

```go
func (b *Outbox) Run(ctx context.Context) error
```

Run sends due mails, one at a time, whenever a command queues one and once a minute besides, and logs what goes wrong. It returns nil when ctx ends, and an error only if it is called twice. A send under way when ctx ends has five more seconds; after them it is cut off, and its mail is due again. Cancel ctx and wait for Run before closing the writer: the outcome of the last mail is still to be recorded.

#### func (*Outbox) Stats {#Outbox.Stats}

```go
func (b *Outbox) Stats() Stats
```

Stats returns the numbers for monitoring.

#### func (*Outbox) Wake {#Outbox.Wake}

```go
func (b *Outbox) Wake()
```

Wake has the Outbox look at the queue now. Queue does that itself: Wake is for after a change of the mail settings. It never blocks.

### type Stats {#Stats}

```go
type Stats struct {
	Waiting int       // mails not finished yet, those with a later NotBefore included
	Held    int       // those of Waiting that a limit holds back
	Oldest  time.Time // the NotBefore of the longest-waiting due mail, zero if none is due
	Sent    int64
	Skipped int64
	Failed  int64 // mails refused or given up
	Retries int64 // failed attempts whose mail is tried again
}
```

Stats are an Outbox's numbers. Waiting, Held and Oldest are as of the last look at the queue, the rest count since the process started.

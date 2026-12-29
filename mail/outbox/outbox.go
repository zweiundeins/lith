// Package outbox queues mails in the app's database and sends them outside
// the writer. A command queues a mail with Queue, so the mail is stored if
// and only if the command's change is. An Outbox renders each due row and
// hands it to a mail.Sender, tries again after a failure, and keeps to the
// limits of the mail server.
//
//	err := w.Do(ctx, writer.Func(func(tx *writer.Tx) error {
//		// ... the change ...
//		_, err := outbox.Queue(tx, outbox.Mail{To: email, Kind: "welcome", Data: data})
//		return err
//	}))
//
//	box, err := outbox.New(db, w, outbox.Options{Sender: smtp, Render: render})
//	go box.Run(ctx) // cancel ctx and wait for Run before closing the writer
//
// The limits are per database. An app with a database per tenant and one mail
// server for all of them keeps the queue in a database that they share.
//
// # At least once
//
// A mail can go out twice: after a crash between the server's answer and
// the commit that records it, the row is due again. Both copies carry the
// same Message-ID. An ordinary stop does not do it: Run waits for the answer
// of the mail under way, for up to five seconds. A server that takes a mail
// and does not answer within three minutes gets it again after an hour, and
// once more two hours later: then the mail ends as Failed. One that hangs up
// instead gets at most eight, spread over 63 hours.
//
// Run one Outbox per database.
// While two processes overlap in a deploy both may run: each mail is
// claimed in a command before it is sent, so only one of them sends it.
//
// # Secrets
//
// A Secret mail's Data is wiped from its row once the mail is done, and Forget
// deletes rows, but their bytes stay in the database file until SQLite reuses
// the space, and in the WAL and a replica as long as those keep old pages. What
// protects a sign-in link is that the link itself runs out, or that it never
// is in Data: Options.Render can make the token as the mail goes out.
//
// Sent says that the mail server accepted the mail, not that the address
// exists: many servers accept any recipient from a signed-in sender, and a
// bounce comes later, as a mail to the sender, which the outbox never sees.
package outbox

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zweiundeins/lith/internal/mailaddr"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

// Topic is touched by every command that changes a mail: a view over List
// names it.
const Topic = "lith:mail"

// A mail's state. Every mail starts as Waiting and ends as one of the
// others.
const (
	Waiting = "waiting" // to be sent, perhaps after a failed attempt or a limit
	Sent    = "sent"    // the mail server accepted it
	Skipped = "skipped" // Render returned Skip, or it expired
	Failed  = "failed"  // refused, or given up after Options.GiveUp
)

// The table: address is Mail.To as given, recipient its bare address, for the
// limit, Forget and List; attempts of which the server never confirmed the mail
// are also counted in unconfirmed. A later version adds a column in tables, with
// ALTER TABLE where it is missing, and with a DEFAULT: after a rollback the
// binary before it goes on inserting. The table is created in the first command that needs it,
// as writer.Once creates lith_ops. Times are unix seconds; 0 is none.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS lith_mail (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	message   TEXT NOT NULL,
	address   TEXT NOT NULL,
	recipient TEXT NOT NULL COLLATE NOCASE,
	kind      TEXT NOT NULL,
	key       TEXT NOT NULL,
	data      TEXT NOT NULL,
	urgent    INTEGER NOT NULL,
	secret    INTEGER NOT NULL,
	state     TEXT NOT NULL,
	reason    TEXT NOT NULL DEFAULT '',
	attempts    INTEGER NOT NULL DEFAULT 0,
	unconfirmed INTEGER NOT NULL DEFAULT 0,
	queued      INTEGER NOT NULL,
	not_before  INTEGER NOT NULL,
	due         INTEGER NOT NULL,
	expires     INTEGER NOT NULL,
	ended       INTEGER NOT NULL DEFAULT 0
) STRICT`,
	`CREATE INDEX IF NOT EXISTS lith_mail_waiting ON lith_mail (urgent, due, id) WHERE state = 'waiting'`,
	`CREATE INDEX IF NOT EXISTS lith_mail_expires ON lith_mail (expires) WHERE state = 'waiting' AND expires != 0`,
	`CREATE INDEX IF NOT EXISTS lith_mail_ended ON lith_mail (state, ended)`,
	`CREATE INDEX IF NOT EXISTS lith_mail_recipient ON lith_mail (recipient, state, ended)`,
	`CREATE INDEX IF NOT EXISTS lith_mail_key ON lith_mail (key, kind, state)`,
}

type tablesKey struct{}

// tables creates the table in this command, once per writer, and again
// after an Exclusive, which may have dropped it.
func tables(tx *writer.Tx) error {
	gen := tx.SchemaGen()
	made, _ := tx.Local(tablesKey{}).(*int)
	if made == nil {
		made = new(int)
		*made = gen - 1
		tx.SetLocal(tablesKey{}, made)
	}
	if *made == gen {
		return nil
	}
	for _, s := range schema {
		if _, err := tx.ExecUncached(s); err != nil {
			return err
		}
	}
	tx.AfterCommit(func() { *made = gen })
	return nil
}

// noTable reports the error of a read before the first command made the
// table: such a database has no mails.
func noTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table: lith_mail")
}

// queued is published by Queue, for the Outbox to look now.
type queued struct{}

// Mail is a mail in the queue: what Render needs to write it, not the
// finished mail.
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

// Queue stores m in the command's transaction and wakes the Outbox once the
// command has committed. It returns the mail's ID. An empty To or Kind is an
// error, which undoes the command: check for a person without an address
// first. A malformed address is no error here: that mail ends as Failed.
func Queue(tx *writer.Tx, m Mail) (int64, error) {
	if m.To == "" || m.Kind == "" {
		return 0, errors.New("outbox: a mail needs To and Kind")
	}
	if err := tables(tx); err != nil {
		return 0, err
	}
	now := time.Now()
	notBefore := cmp.Or(unix(m.NotBefore), now.Unix())
	res, err := tx.Exec(`INSERT INTO lith_mail (message, address, recipient, kind, key, data, urgent, secret, state, queued, not_before, due, expires)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'waiting', ?, ?, ?, ?)`,
		rand.Text(), m.To, bare(m.To), m.Kind, m.Key, string(m.Data), m.Urgent, m.Secret, now.Unix(), notBefore, notBefore, unix(m.Expires))
	if err != nil {
		return 0, err
	}
	tx.Touch(Topic)
	tx.Publish(queued{})
	return res.LastInsertId()
}

// bare returns the address of to without a name, its domain in ASCII. One
// that a send refuses stays as it is, and List shows why.
func bare(to string) string {
	if a, err := mailaddr.Parse(to); err == nil {
		return a.Address
	}
	return to
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(s int64) time.Time {
	if s == 0 {
		return time.Time{}
	}
	return time.Unix(s, 0)
}

const mailColumns = `id, address, kind, key, data, urgent, secret, not_before, expires`

func scanMail(row *sql.Row, more ...any) (m Mail, ok bool, err error) {
	var notBefore, expires int64
	err = row.Scan(append([]any{&m.ID, &m.To, &m.Kind, &m.Key, &m.Data, &m.Urgent, &m.Secret, &notBefore, &expires}, more...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Mail{}, false, nil
	}
	m.NotBefore, m.Expires = fromUnix(notBefore), fromUnix(expires)
	return m, err == nil, err
}

// Pending returns the newest mail of key and kind that no attempt has
// started on and that has not expired, so that a command can add to it with SetData instead of
// queueing another. ok is false if there is none, and for an empty key, whose
// mails may be to anybody.
func Pending(tx *writer.Tx, key, kind string) (m Mail, ok bool, err error) {
	if err := tables(tx); err != nil {
		return m, false, err
	}
	return scanMail(tx.QueryRow(`SELECT `+mailColumns+` FROM lith_mail
		WHERE key = ? AND key != '' AND kind = ? AND state = 'waiting' AND attempts = 0 AND (expires = 0 OR expires > ?) ORDER BY id DESC LIMIT 1`, key, kind, time.Now().Unix()))
}

// SetData replaces the Data of a mail that Pending returned in the same
// command. It fails for any mail that an attempt has started on.
func SetData(tx *writer.Tx, id int64, data []byte) error {
	if err := tables(tx); err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE lith_mail SET data = ? WHERE id = ? AND state = 'waiting' AND attempts = 0`, string(data), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, fmt.Errorf("outbox: mail %d is not pending", id))
	}
	tx.Touch(Topic)
	return nil
}

// LastSent returns when a mail of key and kind last went out, as far back as
// Options.Keep, or the zero time.
func LastSent(ctx context.Context, q sqlite.Querier, key, kind string) (time.Time, error) {
	var at int64
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(ended), 0) FROM lith_mail WHERE key = ? AND kind = ? AND state = 'sent'`, key, kind).Scan(&at)
	if noTable(err) {
		err = nil
	}
	return fromUnix(at), err
}

// Forget deletes every mail of key and every mail to the address to, in any
// state: for a person whose account is deleted. An empty key or address
// matches nothing, and a name beside an address makes no difference.
// The deleted mails no longer count towards the Limits.
func Forget(tx *writer.Tx, key, to string) error {
	if err := tables(tx); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM lith_mail WHERE (?1 != '' AND key = ?1) OR (?2 != '' AND recipient = ?2)`, key, bare(to))
	tx.Touch(Topic)
	return err
}

// Filter narrows List; zero fields do not filter.
type Filter struct {
	State  string
	To     string
	Kind   string
	Key    string
	Before int64 // only IDs below this: the last ID of the page before
	Limit  int   // 100 if zero
}

// Entry is a mail as List shows it, without its Data.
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

// List returns the newest mails first, for an operator's page. Finished
// mails stay for Options.Keep.
func List(ctx context.Context, q sqlite.Querier, f Filter) ([]Entry, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	rows, err := q.QueryContext(ctx, `SELECT id, address, kind, key, state, reason, attempts, queued, due, ended FROM lith_mail
		WHERE (?1 = '' OR state = ?1) AND (?2 = '' OR recipient = ?2) AND (?3 = 0 OR id < ?3)
			AND (?5 = '' OR kind = ?5) AND (?6 = '' OR key = ?6) ORDER BY id DESC LIMIT ?4`,
		f.State, bare(f.To), f.Before, f.Limit, f.Kind, f.Key)
	if noTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Entry
	for rows.Next() {
		var e Entry
		var queued, due, ended int64
		if err := rows.Scan(&e.ID, &e.To, &e.Kind, &e.Key, &e.State, &e.Reason, &e.Attempts, &queued, &due, &ended); err != nil {
			return nil, err
		}
		e.Queued, e.Due, e.Ended = fromUnix(queued), fromUnix(due), fromUnix(ended)
		list = append(list, e)
	}
	return list, rows.Err()
}

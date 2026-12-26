package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zweiundeins/lith/mail"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

const (
	// lease is how long a claimed mail is out of reach of other claims. An
	// attempt ends within attempt, well before it.
	lease   = 5 * time.Minute
	attempt = 4 * time.Minute
	// grace is how long a send under way may still take once Run is to stop.
	// Cut off while the server answers, a delivered mail would go out again.
	grace = 5 * time.Second
	// pauseAfter sends in a row that failed without a refusal, the mail
	// server is taken to be down and the rest waits for the next look.
	pauseAfter = 3
	held       = "held: "
)

// Options configure an Outbox. Sender and Render are required.
type Options struct {
	Sender mail.Sender
	// Render writes a mail from its row. q is a read transaction of its
	// own, so all of Render reads one state of the database, the one of
	// now rather than of when the mail was queued. It returns Skip for a
	// mail that is no longer worth sending. Any other error is logged and
	// tried again. Render must not call the network, and leaves the
	// Message's ID to the Outbox.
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
	// (default 30 days, at least 24h).
	Keep time.Duration
	Log  *slog.Logger     // slog.Default() if nil
	Now  func() time.Time // time.Now if nil
}

// Limits hold mails back until they fit; they drop none. Zero is no limit.
// They count the mails sent as the table has them, so a restart changes
// nothing.
type Limits struct {
	// PerHour and PerDay are over the last 60 minutes and 24 hours. The
	// last tenth of each is for Urgent mails.
	PerHour, PerDay int
	// PerRecipientHour counts per address, for Urgent mails too.
	PerRecipientHour int
	// Gap is the least time between two sends.
	Gap time.Duration
}

type skip string

func (s skip) Error() string { return "outbox: skipped: " + string(s) }

// Skip is what Render returns for a mail that is not to be sent any more,
// such as one about messages that were read meanwhile. List shows the
// reason.
func Skip(reason string) error { return skip(reason) }

// Outbox sends the queued mails of one database.
type Outbox struct {
	db   *sqlite.DB
	w    *writer.Writer
	o    Options
	wake chan struct{}

	grace time.Duration // the constant, shorter in tests

	started   atomic.Bool
	pass      sync.Mutex // held by a flush: guards failures and lastSweep
	failures  int        // sends in a row that failed without a refusal
	mu        sync.Mutex
	stats     Stats
	lastSweep time.Time
}

// Stats are an Outbox's numbers. Waiting, Held and Oldest are as of the last
// look at the queue, the rest count since the process started.
type Stats struct {
	Waiting int       // mails not finished yet, those with a later NotBefore included
	Held    int       // those of Waiting that a limit holds back
	Oldest  time.Time // the NotBefore of the longest-waiting due mail, zero if none is due
	Sent    int64
	Skipped int64
	Failed  int64 // mails refused or given up
	Retries int64 // failed attempts whose mail is tried again
}

// New returns an Outbox for db, whose writer is w. It touches neither: Run
// does the work.
func New(db *sqlite.DB, w *writer.Writer, o Options) (*Outbox, error) {
	if db == nil || w == nil || o.Sender == nil || o.Render == nil {
		return nil, errors.New("outbox: New needs a database, its writer, a Sender and Render")
	}
	if o.GiveUp <= 0 {
		o.GiveUp = 72 * time.Hour
	}
	if o.Keep <= 0 {
		o.Keep = 30 * 24 * time.Hour
	}
	if o.Keep < 24*time.Hour {
		return nil, errors.New("outbox: Keep is under 24h, which the limit per day counts")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Outbox{db: db, w: w, o: o, grace: grace, wake: make(chan struct{}, 1)}, nil
}

// Wake has the Outbox look at the queue now. Queue does that itself: Wake is
// for after a change of the mail settings. It never blocks.
func (b *Outbox) Wake() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Stats returns the numbers for monitoring.
func (b *Outbox) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stats
}

func (b *Outbox) count(f func(*Stats)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(&b.stats)
}

// Run sends due mails, one at a time, whenever a command queues one and once
// a minute besides. It returns when ctx ends, with nil, or at once if it
// cannot create the table. A send under way when ctx ends has five more
// seconds; after them it is cut off, and its mail is due again. Cancel ctx
// and wait for Run before closing the writer: the outcome of the last mail
// is still to be recorded.
func (b *Outbox) Run(ctx context.Context) error {
	if !b.started.CompareAndSwap(false, true) {
		return errors.New("outbox: Run called twice")
	}
	news := b.w.Subscribe[queued](ctx, 1)
	if err := b.do(ctx, func(*writer.Tx) error { return nil }); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := b.Flush(ctx); err != nil && ctx.Err() == nil {
			b.o.Log.Error("outbox", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-news:
			if !ok {
				news = nil // the writer stopped
			}
		case <-b.wake:
		case <-t.C:
		}
	}
}

// Flush sends the mails that are due and returns once nothing more can go
// now, as Run does at each look. It is for tests and one-off commands, which
// need no Run, and may be called beside it. A mail that fails is no error of
// Flush: List has its state and reason.
func (b *Outbox) Flush(ctx context.Context) error {
	b.pass.Lock()
	defer b.pass.Unlock()
	b.failures = 0
	if now := b.o.Now(); now.Sub(b.lastSweep) >= time.Hour {
		if err := b.sweep(ctx, now); err != nil {
			return err
		}
		b.lastSweep = now
	}
	for ctx.Err() == nil {
		more, err := b.step(ctx)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}
	return b.gauge(ctx)
}

// do runs a command of the Outbox. It is recorded even while ctx ends.
func (b *Outbox) do(ctx context.Context, fn func(tx *writer.Tx) error) error {
	return b.w.Do(context.WithoutCancel(ctx), writer.Func(func(tx *writer.Tx) error {
		if err := tables(tx); err != nil {
			return err
		}
		return fn(tx)
	}))
}

// exec runs one statement and touches Topic if it changed a mail.
func (b *Outbox) exec(ctx context.Context, query string, args ...any) (n int64, err error) {
	err = b.do(ctx, func(tx *writer.Tx) error {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); n > 0 {
			tx.Touch(Topic)
		}
		return err
	})
	return n, err
}

// next is what one look at the queue finds.
type next struct {
	id      int64 // 0 if no mail is due
	expired bool
	urgent  bool
	hold    string    // the limit that holds the mail, "" if none does
	until   time.Time // when a held recipient has room again, zero for the other limits
}

// look finds the mail to send next, and what stands in its way.
func (b *Outbox) look(ctx context.Context, now time.Time) (next, error) {
	return b.db.ViewValue(ctx, func(tx *sql.Tx) (n next, err error) {
		at := now.Unix()
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM lith_mail INDEXED BY lith_mail_expires
			WHERE state = 'waiting' AND expires != 0 AND expires <= ?1 AND (attempts = 0 OR due <= ?1))`, at).Scan(&n.expired); err != nil || n.expired {
			return n, err
		}
		var to string
		err = tx.QueryRowContext(ctx, `SELECT id, recipient, urgent FROM lith_mail INDEXED BY lith_mail_waiting
			WHERE state = 'waiting' AND due <= ? ORDER BY urgent DESC, id LIMIT 1`, at).Scan(&n.id, &to, &n.urgent)
		if errors.Is(err, sql.ErrNoRows) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		l := b.o.Limits
		for _, w := range []struct {
			limit  int
			window time.Duration
			reason string
		}{{l.PerDay, 24 * time.Hour, "limit per day"}, {l.PerHour, time.Hour, "limit per hour"}} {
			if w.limit <= 0 {
				continue
			}
			var used int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lith_mail WHERE state = 'sent' AND ended > ?`, now.Add(-w.window).Unix()).Scan(&used); err != nil {
				return n, err
			}
			room := w.limit
			if !n.urgent {
				room -= w.limit / 10
			}
			if used >= room {
				n.hold = w.reason
				return n, nil
			}
		}
		if l.PerRecipientHour > 0 {
			// The oldest of the newest PerRecipientHour mails to them.
			var ended int64
			err := tx.QueryRowContext(ctx, `SELECT ended FROM lith_mail WHERE recipient = ? AND state = 'sent' AND ended > ?
				ORDER BY ended DESC LIMIT 1 OFFSET ?`, to, now.Add(-time.Hour).Unix(), l.PerRecipientHour-1).Scan(&ended)
			if err == nil {
				n.hold, n.until = "limit per recipient", time.Unix(ended, 0).Add(time.Hour)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return n, err
			}
		}
		return n, nil
	})
}

// step handles one mail, and reports whether there may be more to do now.
func (b *Outbox) step(ctx context.Context) (more bool, err error) {
	now := b.o.Now()
	n, err := b.look(ctx, now)
	switch {
	case err != nil:
		return false, err
	case n.expired:
		c, err := b.exec(ctx, `UPDATE lith_mail INDEXED BY lith_mail_expires SET state = 'skipped', ended = ?1, data = iif(secret, '', data),
			reason = iif(reason = '', 'expired', 'expired, before that ' || reason)
			WHERE state = 'waiting' AND expires != 0 AND expires <= ?1 AND (attempts = 0 OR due <= ?1)`, now.Unix())
		b.count(func(s *Stats) { s.Skipped += c })
		return true, err
	case n.id == 0:
		return false, nil
	case !n.until.IsZero():
		_, err := b.exec(ctx, `UPDATE lith_mail SET due = ?, reason = ? WHERE id = ? AND state = 'waiting'`, n.until.Unix(), held+n.hold, n.id)
		return true, err
	case n.hold != "":
		// Every mail that the limit holds, so that List can say why.
		_, err := b.exec(ctx, `UPDATE lith_mail SET reason = ?1 WHERE state = 'waiting' AND due <= ?2 AND urgent <= ?3 AND reason != ?1`,
			held+n.hold, now.Unix(), n.urgent)
		return false, err
	}

	m, id, ok, err := b.claim(ctx, n.id, now)
	if err != nil || !ok {
		return true, err
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attempt)
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(b.grace, cancel) })()
	msg, err := b.render(sendCtx, m)
	sending := err == nil
	if sending {
		msg.ID = id
		err = b.o.Sender.Send(sendCtx, msg)
	}
	cut := err != nil && ctx.Err() != nil && sendCtx.Err() != nil
	if err := b.record(ctx, m, sending, cut, err); err != nil {
		return false, err
	}
	if sending && b.o.Limits.Gap > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(b.o.Limits.Gap):
		}
	}
	return b.failures < pauseAfter, nil
}

// claim takes the mail for one attempt, unless another Outbox did.
func (b *Outbox) claim(ctx context.Context, id int64, now time.Time) (m Mail, message string, ok bool, err error) {
	err = b.do(ctx, func(tx *writer.Tx) error {
		var queued int64
		var err error
		m, ok, err = scanMail(tx.QueryRow(`UPDATE lith_mail SET attempts = attempts + 1, due = ?1, reason = ''
			WHERE id = ?2 AND state = 'waiting' AND due <= ?3 RETURNING `+mailColumns+`, message, queued`,
			now.Add(lease).Unix(), id, now.Unix()), &message, &queued)
		m.NotBefore = time.Unix(queued, 0)
		if ok {
			tx.Touch(Topic)
		}
		return err
	})
	return m, message, ok, err
}

// render calls Render on a read transaction. A panic is its error: one bad
// mail does not take the process down.
func (b *Outbox) render(ctx context.Context, m Mail) (mail.Message, error) {
	return b.db.ViewValue(ctx, func(tx *sql.Tx) (msg mail.Message, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("outbox: Render panicked: %v", r)
			}
		}()
		return b.o.Render(ctx, tx, m)
	})
}

// record stores how an attempt ended. cut is an attempt that Run broke off
// to stop.
func (b *Outbox) record(ctx context.Context, m Mail, sending, cut bool, outcome error) error {
	now := b.o.Now()
	end := func(state, reason string) (int64, error) {
		return b.exec(ctx, `UPDATE lith_mail SET state = ?, reason = ?, ended = ?, data = iif(secret, '', data) WHERE id = ? AND state = 'waiting'`,
			state, reason, now.Unix(), m.ID)
	}
	if outcome == nil {
		b.failures = 0
		b.count(func(s *Stats) { s.Sent++ })
		_, err := end(Sent, "")
		return err
	}
	if s, ok := errors.AsType[skip](outcome); ok {
		b.count(func(s *Stats) { s.Skipped++ })
		_, err := end(Skipped, string(s))
		return err
	}
	if cut {
		// The attempt does not count, and the mail is due.
		_, err := b.exec(ctx, `UPDATE lith_mail SET attempts = attempts - 1, due = ? WHERE id = ? AND state = 'waiting'`, now.Unix(), m.ID)
		return err
	}
	reason := strings.ToValidUTF8(outcome.Error(), "")
	if len(reason) > 500 {
		reason = strings.ToValidUTF8(reason[:500], "")
	}
	permanent := mail.Permanent(outcome)
	if sending && !permanent {
		b.failures++
	}
	retry := false
	err := b.do(ctx, func(tx *writer.Tx) error {
		var attempts int
		err := tx.QueryRow(`SELECT attempts FROM lith_mail WHERE id = ? AND state = 'waiting'`, m.ID).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // forgotten meanwhile
		}
		if err != nil {
			return err
		}
		tx.Touch(Topic)
		if retry = !permanent && waited(attempts) <= b.o.GiveUp; retry {
			_, err = tx.Exec(`UPDATE lith_mail SET due = ?, reason = ? WHERE id = ?`, now.Add(backoff(attempts)).Unix(), reason, m.ID)
			return err
		}
		_, err = tx.Exec(`UPDATE lith_mail SET state = 'failed', reason = ?, ended = ?, data = iif(secret, '', data) WHERE id = ?`, reason, now.Unix(), m.ID)
		return err
	})
	b.count(func(s *Stats) {
		if retry {
			s.Retries++
		} else {
			s.Failed++
		}
	})
	b.o.Log.Warn("mail failed", "id", m.ID, "kind", m.Kind, "retry", retry, "err", reason)
	return err
}

// backoff is the wait after a mail's nth attempt.
func backoff(n int) time.Duration {
	if n >= 8 {
		return 2 * time.Hour
	}
	return time.Minute << max(n-1, 0)
}

// waited is the sum of the waits after a mail's first n attempts.
func waited(n int) (d time.Duration) {
	for i := range n {
		d += backoff(i + 1)
	}
	return d
}

// sweep deletes the finished mails older than Keep, a thousand a command.
func (b *Outbox) sweep(ctx context.Context, now time.Time) error {
	for ctx.Err() == nil {
		n, err := b.exec(ctx, `DELETE FROM lith_mail WHERE id IN (SELECT id FROM lith_mail
			WHERE state IN ('sent', 'skipped', 'failed') AND ended < ? LIMIT 1000)`, now.Add(-b.o.Keep).Unix())
		if err != nil || n < 1000 {
			return err
		}
	}
	return nil
}

func (b *Outbox) gauge(ctx context.Context) error {
	var waiting, heldBack int
	var oldest int64
	err := b.db.R.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE reason LIKE 'held: %'), coalesce(min(queued) FILTER (WHERE queued <= ?), 0)
		FROM lith_mail WHERE state = 'waiting'`, b.o.Now().Unix()).Scan(&waiting, &heldBack, &oldest)
	if err != nil {
		return err
	}
	b.count(func(s *Stats) { s.Waiting, s.Held, s.Oldest = waiting, heldBack, fromUnix(oldest) })
	return nil
}

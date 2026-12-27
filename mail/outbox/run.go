package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zweiundeins/lith/internal/mailaddr"
	"github.com/zweiundeins/lith/mail"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

const (
	// attempt is how long an attempt may take, Render included. A claimed
	// mail is out of reach of other claims for spare longer, in which the
	// outcome is recorded.
	attempt = 4 * time.Minute
	spare   = time.Minute
	// answer is what mail.SMTP gives the server on top of its Timeout, and
	// half a minute for Render.
	answer = 3*time.Minute + 30*time.Second
	// grace is how long a send under way may still take once Run is to stop.
	// Cut off while the server answers, a delivered mail would go out again.
	grace = 5 * time.Second
	// recordFor is how long the outcome of an attempt is tried to be stored.
	recordFor = 30 * time.Second
	// After pauseAfter failures in a row the server is taken to be down, and
	// the rest waits for the next look. Mails that it answered with a no
	// show that it works, but pauseAnswered of them in a row look like a no
	// to every mail.
	pauseAfter    = 3
	pauseAnswered = 20
	// maxUnconfirmed is how many copies of a mail may go to a server that
	// takes it and does not answer. The second waits an hour after the
	// first, the third two more.
	maxUnconfirmed = 3
	// maxHungUp is the same for a server that hangs up instead. Most often
	// it is down and has none of them, so there are more, over 63 hours:
	// after a minute, and then after 1, 2, 4, 8, 16 and 32 hours.
	maxHungUp = 8
	held      = "held: "
	batch     = 1000 // rows a command changes at most
)

// Options configure an Outbox. Sender and Render are required.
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

// Limits hold mails back until they fit; they drop none. Zero is no limit.
// They count the mails sent as this database's table has them, so a restart
// changes nothing, and Outboxes of several databases do not share them.
type Limits struct {
	// PerHour and PerDay are over the last 60 minutes and 24 hours. The
	// last tenth of each, rounded down, is for Urgent mails.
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

	attempt time.Duration // the constant, or longer for the Sender
	grace   time.Duration // the constant, shorter in tests
	tick    time.Duration // a minute, another in tests

	started   atomic.Bool
	pass      chan struct{} // full during a flush: guards failures, noes and lastSweep
	failures  int           // sends in a row that found no working server
	noes      [2]int        // by urgent, sends in a row that the server answered with a no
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
	limit := attempt
	switch s := o.Sender.(type) {
	case mail.SMTP:
		limit = max(limit, s.Timeout+answer)
	case *mail.SMTP:
		limit = max(limit, s.Timeout+answer)
	}
	return &Outbox{db: db, w: w, o: o, attempt: limit, grace: grace, tick: time.Minute, wake: make(chan struct{}, 1), pass: make(chan struct{}, 1)}, nil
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
// a minute besides, and logs what goes wrong. It returns nil when ctx ends,
// and an error only if it is called twice. A send under way when ctx ends has five more
// seconds; after them it is cut off, and its mail is due again. Cancel ctx
// and wait for Run before closing the writer: the outcome of the last mail
// is still to be recorded.
func (b *Outbox) Run(ctx context.Context) error {
	if !b.started.CompareAndSwap(false, true) {
		return errors.New("outbox: Run called twice")
	}
	// Values without a size take no memory, however many the channel holds.
	// One that found it full would count as lost (writer.Stats.Dropped).
	news := b.w.Subscribe[queued](ctx, 1<<20)
	t := time.NewTicker(b.tick)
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
			for len(news) > 0 {
				<-news
			}
		case <-b.wake:
		case <-t.C:
		}
	}
}

// Flush sends the mails that are due and returns once nothing more can go
// now, as Run does at each look. It is for tests and one-off commands, which
// need no Run, and may be called beside it: it waits for a look under way,
// until ctx ends. A mail that fails is no error of
// Flush: List has its state and reason.
func (b *Outbox) Flush(ctx context.Context) error {
	select {
	case b.pass <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-b.pass }()
	b.failures, b.noes = 0, [2]int{}
	for ctx.Err() == nil {
		more, err := b.step(ctx)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}
	err := b.gauge(ctx)
	if now := b.o.Now(); now.Sub(b.lastSweep) >= time.Hour {
		b.lastSweep = now // after an error too: it would only fail again at every look
		if e := b.sweep(ctx, now); e != nil {
			err = errors.Join(err, fmt.Errorf("outbox: delete old mails: %w", e))
		}
	}
	return err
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
	unsaid  bool      // some mail that this limit holds has another reason
	until   time.Time // when a held recipient has room again, zero for the other limits
}

const (
	// nextDue goes by due, not by id: a mail that failed gets behind those
	// that have waited longer.
	nextDue = `SELECT id, recipient FROM lith_mail INDEXED BY lith_mail_waiting
		WHERE state = 'waiting' AND urgent = ? AND due <= ? ORDER BY due, id LIMIT 1`
	// unsaid finds the mails that a limit holds and whose reason is another.
	unsaid = `SELECT id FROM lith_mail WHERE state = 'waiting' AND reason != ?1 AND due <= ?2 AND urgent <= ?3`
	// labelEnd finds the last mail of a batch of label, and labelUpTo gives
	// the batch its reason.
	labelWhere = ` WHERE state = 'waiting' AND reason != ?1 AND urgent = ?2 AND (due, id) > (?3, ?4) AND (due, id) <= (?5, ?6)`
	labelEnd   = `SELECT due, id FROM lith_mail INDEXED BY lith_mail_waiting` + labelWhere + ` ORDER BY due, id LIMIT 1 OFFSET ?7`
	labelUpTo  = `UPDATE lith_mail INDEXED BY lith_mail_waiting SET reason = ?1` + labelWhere
)

// look finds the mail to send next, and what stands in its way.
func (b *Outbox) look(ctx context.Context, now time.Time) (next, error) {
	n, err := b.find(ctx, now)
	if noTable(err) {
		return next{}, nil
	}
	return n, err
}

func (b *Outbox) find(ctx context.Context, now time.Time) (next, error) {
	return b.db.ViewValue(ctx, func(tx *sql.Tx) (n next, err error) {
		at := now.Unix()
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM lith_mail INDEXED BY lith_mail_expires
			WHERE state = 'waiting' AND expires != 0 AND expires <= ?1 AND (attempts = 0 OR due <= ?1))`, at).Scan(&n.expired); err != nil || n.expired {
			return n, err
		}
		var to string
		err = sql.ErrNoRows
		for _, n.urgent = range []bool{true, false} {
			if b.noes[index(n.urgent)] >= pauseAnswered {
				continue
			}
			err = tx.QueryRowContext(ctx, nextDue, n.urgent, at).Scan(&n.id, &to)
			if !errors.Is(err, sql.ErrNoRows) {
				break
			}
		}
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
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lith_mail WHERE state = 'sent' AND ended > ? AND ended <= ?`, now.Add(-w.window).Unix(), at).Scan(&used); err != nil {
				return n, err
			}
			room := w.limit
			if !n.urgent {
				room -= w.limit / 10
			}
			if used >= room {
				n.hold = w.reason
				err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+unsaid+`)`, held+n.hold, at, n.urgent).Scan(&n.unsaid)
				return n, err
			}
		}
		if l.PerRecipientHour > 0 {
			// The oldest of the newest PerRecipientHour mails to them.
			var ended int64
			err := tx.QueryRowContext(ctx, `SELECT ended FROM lith_mail WHERE recipient = ? AND state = 'sent' AND ended > ? AND ended <= ?
				ORDER BY ended DESC LIMIT 1 OFFSET ?`, to, now.Add(-time.Hour).Unix(), at, l.PerRecipientHour-1).Scan(&ended)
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
		_, err := b.exec(ctx, `UPDATE lith_mail SET due = ?, reason = ? WHERE id = ? AND state = 'waiting' AND due <= ?`, n.until.Unix(), held+n.hold, n.id, now.Unix())
		return true, err
	case n.hold != "":
		// Every mail that the limit holds, so that List can say why.
		if n.unsaid {
			err = b.label(ctx, held+n.hold, now, n.urgent)
		}
		return false, err
	}

	m, id, ok, err := b.claim(ctx, n.id)
	if err != nil || !ok {
		return true, err
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.attempt)
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(b.grace, cancel) })()
	msg, err := b.render(sendCtx, m)
	sending := err == nil
	if sending {
		msg.ID = id
		if msg.To == "" {
			msg.To = m.To
		}
		err = b.send(sendCtx, msg)
		b.judge(m.Urgent, err)
	}
	if err != nil {
		b.logFailure(m, sending && answered(err), err)
	}
	cut := err != nil && ctx.Err() != nil && sendCtx.Err() != nil
	if err := b.record(ctx, m, cut, err); err != nil {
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

// label gives the mails that a limit holds their reason. It walks the index
// of the waiting mails, which leaves out the finished ones, and each batch
// starts where the one before it ended.
func (b *Outbox) label(ctx context.Context, reason string, now time.Time, urgent bool) error {
	for u := range index(urgent) + 1 {
		var due, id int64 // the last mail of the batch before
		for more := true; more && ctx.Err() == nil; {
			err := b.do(ctx, func(tx *writer.Tx) error {
				endDue, endID := now.Unix(), int64(math.MaxInt64)
				err := tx.QueryRow(labelEnd, reason, u, due, id, endDue, endID, batch-1).Scan(&endDue, &endID)
				more = err == nil
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				res, err := tx.Exec(labelUpTo, reason, u, due, id, endDue, endID)
				if err != nil {
					return err
				}
				due, id = endDue, endID
				n, err := res.RowsAffected()
				if n > 0 {
					tx.Touch(Topic)
				}
				return err
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// send calls the Sender. A panic is its error, as in render.
func (b *Outbox) send(ctx context.Context, msg mail.Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("outbox: the Sender panicked: %v", r)
		}
	}()
	return b.o.Sender.Send(ctx, msg)
}

// answered reports whether err is the server's no to this mail.
func answered(err error) bool {
	_, deferred := errors.AsType[*mail.Deferred](err)
	return deferred || mail.Permanent(err)
}

// unwritable reports whether lith refused the mail without asking the server.
func unwritable(err error) bool {
	_, ok := errors.AsType[*mailaddr.Unwritable](err)
	return ok
}

func index(urgent bool) int {
	if urgent {
		return 1
	}
	return 0
}

// judge counts what a send says about the server. The noes to urgent mails
// count on their own, so that those leave the others their turn.
func (b *Outbox) judge(urgent bool, err error) {
	switch {
	case err == nil:
		b.failures, b.noes[index(urgent)] = 0, 0
	case unwritable(err): // says nothing about the server
	case answered(err):
		b.failures = 0
		b.noes[index(urgent)]++
	default:
		b.failures++
	}
}

// logFailure leaves out a server's answer to the mail, which tends to name
// the recipient: List has it, and Forget reaches it there.
func (b *Outbox) logFailure(m Mail, answered bool, err error) {
	if _, ok := errors.AsType[skip](err); ok {
		return
	}
	text := reason(err)
	if unwritable(err) {
		text = "lith cannot write this mail, see List"
	} else if answered {
		text = "answered with a no, see List"
	} else if tp, ok := errors.AsType[*textproto.Error](err); ok {
		text = strings.Replace(err.Error(), tp.Error(), fmt.Sprintf("%d, see List", tp.Code), 1)
	}
	b.o.Log.Warn("mail not sent", "id", m.ID, "kind", m.Kind, "err", text)
}

// claim takes the mail for one attempt, unless another Outbox did or it has
// expired since the look. The next
// is due after the lease or the usual wait, whichever is longer, and after
// GiveUp there is none: an attempt that takes the process down with it never
// gets to record, and would restart the app for ever.
func (b *Outbox) claim(ctx context.Context, id int64) (m Mail, message string, ok bool, err error) {
	ended := false
	err = b.do(ctx, func(tx *writer.Tx) error {
		now := b.o.Now() // the writer may have been busy since the look
		ended = false
		var attempts int
		err := tx.QueryRow(`SELECT attempts FROM lith_mail WHERE id = ?1 AND state = 'waiting' AND due <= ?2 AND (expires = 0 OR expires > ?2)`, id, now.Unix()).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if waited(attempts) > b.o.GiveUp {
			ended = true
			tx.Touch(Topic)
			_, err := tx.Exec(`UPDATE lith_mail SET state = 'failed', ended = ?, data = iif(secret, '', data),
				reason = iif(reason = '', 'the process ended during each attempt', reason) WHERE id = ?`, now.Unix(), id)
			return err
		}
		m, ok, err = scanMail(tx.QueryRow(`UPDATE lith_mail SET attempts = attempts + 1, due = ?1, reason = ''
			WHERE id = ?2 AND state = 'waiting' AND due <= ?3 RETURNING `+mailColumns+`, message`,
			now.Add(max(b.attempt+spare, backoff(attempts+1))).Unix(), id, now.Unix()), &message)
		if ok {
			tx.Touch(Topic)
		}
		return err
	})
	if ended && err == nil {
		b.count(func(s *Stats) { s.Failed++ })
		b.o.Log.Error("mail given up: the process ended during its attempts", "id", id)
	}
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
// to stop. A database that is busy, as when two processes overlap in a
// deploy, is asked again for a while: a mail whose outcome is lost goes out
// once more.
func (b *Outbox) record(ctx context.Context, m Mail, cut bool, outcome error) error {
	giveUp := time.NewTimer(recordFor)
	defer giveUp.Stop()
	defer context.AfterFunc(ctx, func() { giveUp.Reset(b.grace) })()
	for wait := 100 * time.Millisecond; ; wait *= 2 {
		counted, err := b.recordOnce(ctx, m, cut, outcome)
		if err == nil {
			b.count(counted)
			return nil
		}
		if errors.Is(err, writer.ErrClosed) {
			return err
		}
		select {
		case <-giveUp.C:
			return err
		case <-time.After(wait):
		}
	}
}

// recordOnce is one try of record. counted adds the outcome to the Stats.
func (b *Outbox) recordOnce(ctx context.Context, m Mail, cut bool, outcome error) (counted func(*Stats), err error) {
	now := b.o.Now()
	counted = func(*Stats) {}
	skipped, isSkip := errors.AsType[skip](outcome)
	u, unsure := errors.AsType[*mail.Unconfirmed](outcome)
	hungUp := unsure && u.HungUp
	err = b.do(ctx, func(tx *writer.Tx) error {
		var attempts, unconfirmed int
		err := tx.QueryRow(`SELECT attempts, unconfirmed FROM lith_mail WHERE id = ? AND state = 'waiting'`, m.ID).Scan(&attempts, &unconfirmed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // forgotten meanwhile
		}
		if err != nil {
			return err
		}
		if unsure {
			unconfirmed++
		}
		end := func(state, reason string, count func(*Stats)) error {
			counted = count
			_, err := tx.Exec(`UPDATE lith_mail SET state = ?, reason = ?, ended = ?, data = iif(secret, '', data) WHERE id = ?`, state, reason, now.Unix(), m.ID)
			return err
		}
		again := func(attempts int, due time.Time, reason string) error {
			_, err := tx.Exec(`UPDATE lith_mail SET attempts = ?, unconfirmed = ?, due = ?, reason = ? WHERE id = ?`, attempts, unconfirmed, due.Unix(), reason, m.ID)
			return err
		}
		tx.Touch(Topic)
		switch {
		case outcome == nil:
			return end(Sent, "", func(s *Stats) { s.Sent++ })
		case isSkip:
			return end(Skipped, string(skipped), func(s *Stats) { s.Skipped++ })
		case mail.Permanent(outcome) || unconfirmed >= maxHungUp || unsure && !hungUp && unconfirmed >= maxUnconfirmed || !cut && waited(attempts) > b.o.GiveUp:
			return end(Failed, reason(outcome), func(s *Stats) { s.Failed++ })
		case cut && !unsure:
			return again(attempts-1, now, "")
		}
		counted = func(s *Stats) { s.Retries++ }
		wait := backoff(attempts)
		if unsure {
			wait = time.Duration(unconfirmed) * time.Hour
		}
		if hungUp && unconfirmed == 1 {
			wait = time.Minute
		} else if hungUp {
			wait = time.Hour << (unconfirmed - 2)
		}
		return again(attempts, now.Add(wait), reason(outcome))
	})
	return counted, err
}

// reason is an error as the table keeps it.
func reason(err error) string {
	s := strings.ToValidUTF8(err.Error(), "")
	if len(s) > 500 {
		s = strings.ToValidUTF8(s[:500], "")
	}
	return s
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

// sweep deletes the finished mails older than Keep.
func (b *Outbox) sweep(ctx context.Context, now time.Time) error {
	for ctx.Err() == nil {
		n, err := b.exec(ctx, `DELETE FROM lith_mail WHERE id IN (SELECT id FROM lith_mail
			WHERE state IN ('sent', 'skipped', 'failed') AND ended < ? LIMIT ?)`, now.Add(-b.o.Keep).Unix(), batch)
		if err != nil || n < batch {
			return err
		}
	}
	return nil
}

func (b *Outbox) gauge(ctx context.Context) error {
	var waiting, heldBack int
	var oldest int64
	err := b.db.R.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE reason LIKE 'held: %'), coalesce(min(not_before) FILTER (WHERE not_before <= ?), 0)
		FROM lith_mail WHERE state = 'waiting'`, b.o.Now().Unix()).Scan(&waiting, &heldBack, &oldest)
	if err != nil && !noTable(err) {
		return err
	}
	b.count(func(s *Stats) { s.Waiting, s.Held, s.Oldest = waiting, heldBack, fromUnix(oldest) })
	return nil
}

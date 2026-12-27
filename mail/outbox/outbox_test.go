package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	netmail "net/mail"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zweiundeins/lith/mail"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

var start = time.Unix(1_800_000_000, 0)

// env is a database with an Outbox whose clock stands still.
type env struct {
	t      *testing.T
	db     *sqlite.DB
	w      *writer.Writer
	b      *Outbox
	mu     sync.Mutex
	now    time.Time
	sent   []mail.Message
	send   func(ctx context.Context, m mail.Message) error // nil: accept
	render func(ctx context.Context, q sqlite.Querier, m Mail) (mail.Message, error)
	topics []string
}

func setup(t *testing.T, o Options) *env {
	t.Helper()
	e := &env{t: t, now: start}
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "app.db"), sqlite.Options{Synchronous: "OFF"})
	if err != nil {
		t.Fatal(err)
	}
	e.db = db
	e.w, err = writer.New(db, writer.Options{OnCommit: func(topics []string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.topics = append(e.topics, topics...)
	}})
	if err != nil {
		t.Fatal(err)
	}
	go e.w.Run(context.Background())
	t.Cleanup(func() {
		if err := errors.Join(e.w.Close(), db.Close()); err != nil {
			t.Error(err)
		}
	})
	e.b = e.outbox(o)
	return e
}

func (e *env) outbox(o Options) *Outbox {
	e.t.Helper()
	o.Log, o.Now = slog.New(slog.DiscardHandler), func() time.Time { return e.now }
	o.Sender = mail.SenderFunc(func(ctx context.Context, m mail.Message) error {
		if e.send != nil {
			if err := e.send(ctx, m); err != nil {
				return err
			}
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.sent = append(e.sent, m)
		return nil
	})
	o.Render = func(ctx context.Context, q sqlite.Querier, m Mail) (mail.Message, error) {
		if e.render != nil {
			return e.render(ctx, q, m)
		}
		return mail.Message{To: m.To, Subject: m.Kind, Text: string(m.Data)}, nil
	}
	b, err := New(e.db, e.w, o)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *env) do(fn func(tx *writer.Tx) error) {
	e.t.Helper()
	if err := e.w.Do(e.t.Context(), writer.Func(fn)); err != nil {
		e.t.Fatal(err)
	}
}

// queue queues m, due at the env's clock, with the defaults of a test.
func (e *env) queue(m Mail) (id int64) {
	e.t.Helper()
	if m.To == "" {
		m.To = "ada@example.com"
	}
	if m.Kind == "" {
		m.Kind = "test"
	}
	if m.NotBefore.IsZero() {
		m.NotBefore = e.now
	}
	e.do(func(tx *writer.Tx) (err error) {
		id, err = Queue(tx, m)
		return err
	})
	return id
}

// flush lets the Outbox work after d has passed.
func (e *env) flush(d time.Duration) {
	e.t.Helper()
	e.now = e.now.Add(d)
	if err := e.b.Flush(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

// texts returns the texts sent since the last call.
func (e *env) texts() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var s []string
	for _, m := range e.sent {
		s = append(s, m.Text)
	}
	e.sent = nil
	return strings.Join(s, " ")
}

func (e *env) entry(id int64) Entry {
	e.t.Helper()
	list, err := List(e.t.Context(), e.db.R, Filter{Before: id + 1, Limit: 1})
	if err != nil || len(list) != 1 || list[0].ID != id {
		e.t.Fatalf("mail %d: %+v %v", id, list, err)
	}
	return list[0]
}

func (e *env) data(id int64) (s string) {
	e.t.Helper()
	if err := e.db.R.QueryRow(`SELECT data FROM lith_mail WHERE id = ?`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) want(what, got, want string) {
	e.t.Helper()
	if got != want {
		e.t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func TestEmptyDatabase(t *testing.T) {
	e := setup(t, Options{})
	if list, err := List(t.Context(), e.db.R, Filter{}); err != nil || len(list) != 0 {
		t.Errorf("List: %v %v", list, err)
	}
	if at, err := LastSent(t.Context(), e.db.R, "k", "test"); err != nil || !at.IsZero() {
		t.Errorf("LastSent: %v %v", at, err)
	}
	e.do(func(tx *writer.Tx) error {
		if _, ok, err := Pending(tx, "k", "test"); ok || err != nil {
			t.Errorf("Pending: %v %v", ok, err)
		}
		return Forget(tx, "k", "")
	})
}

func TestQueueRollsBack(t *testing.T) {
	e := setup(t, Options{})
	refused := errors.New("refused")
	err := e.w.Do(t.Context(), writer.Func(func(tx *writer.Tx) error {
		if _, err := Queue(tx, Mail{To: "ada@example.com", Kind: "test"}); err != nil {
			t.Error(err)
		}
		return refused
	}))
	if !errors.Is(err, refused) {
		t.Fatal(err)
	}
	// The table went with the command, so the next one creates it again.
	id := e.queue(Mail{Data: []byte("a")})
	e.flush(0)
	e.want("sent", e.texts(), "a")
	e.want("state", e.entry(id).State, Sent)
	if !slices.Contains(e.topics, Topic) {
		t.Errorf("topics %v", e.topics)
	}
}

func TestOrderAndTime(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{Data: []byte("a")})
	e.queue(Mail{Data: []byte("later"), NotBefore: start.Add(time.Hour)})
	e.queue(Mail{Data: []byte("urgent"), Urgent: true})
	old := e.queue(Mail{Data: []byte("expired"), Expires: start.Add(time.Hour), NotBefore: start.Add(time.Hour), Secret: true})
	e.flush(0)
	e.want("now", e.texts(), "urgent a")
	if s := e.b.Stats(); s.Waiting != 2 || s.Sent != 2 || !s.Oldest.IsZero() {
		t.Errorf("stats %+v", s)
	}
	e.flush(time.Hour)
	e.want("in an hour", e.texts(), "later")
	got := e.entry(old)
	e.want("expired", got.State+" "+got.Reason, "skipped expired")
	e.want("its secret", e.data(old), "")
}

func TestRetry(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{Data: []byte("a"), Secret: true})
	var ids []string
	e.send = func(_ context.Context, m mail.Message) error {
		ids = append(ids, m.ID)
		return errors.New("451 try later")
	}
	for i, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		e.flush(0)
		if got := e.entry(id); got.State != Waiting || got.Attempts != i+1 || got.Reason != "451 try later" || !got.Due.Equal(e.now.Add(wait)) {
			t.Errorf("attempt %d: %+v", i+1, got)
		}
		e.flush(wait - time.Second) // too early
		e.now = e.now.Add(time.Second)
	}
	e.want("secret while it waits", e.data(id), "a")
	e.send = nil
	e.flush(0)
	if got := e.entry(id); got.State != Sent || got.Reason != "" || got.Attempts != 4 || !got.Ended.Equal(e.now) {
		t.Errorf("sent: %+v", got)
	}
	e.want("secret once sent", e.data(id), "")
	if len(ids) != 3 || ids[0] == "" || ids[1] != ids[0] || ids[2] != ids[0] || e.sent[0].ID != ids[0] {
		t.Errorf("Message-IDs %q", ids)
	}
	if s := e.b.Stats(); s.Retries != 3 || s.Sent != 1 || s.Failed != 0 || s.Waiting != 0 {
		t.Errorf("stats %+v", s)
	}
}

func TestGiveUp(t *testing.T) {
	e := setup(t, Options{})
	refused := e.queue(Mail{Data: []byte("a"), Secret: true})
	e.send = func(context.Context, mail.Message) error { return &mail.Refused{Err: errors.New("550 no such person")} }
	e.flush(0)
	got := e.entry(refused)
	e.want("refused", got.State+" "+got.Reason+" "+e.data(refused), "failed 550 no such person ")

	id := e.queue(Mail{Data: []byte("b")})
	e.send = func(context.Context, mail.Message) error { return errors.New("no route") }
	for e.entry(id).State == Waiting && e.now.Before(start.Add(100*time.Hour)) {
		e.flush(max(0, e.entry(id).Due.Sub(e.now)))
	}
	if got := e.entry(id); got.State != Failed || got.Ended.Sub(start) < 69*time.Hour || got.Ended.Sub(start) > 73*time.Hour {
		t.Errorf("given up after %v: %+v", got.Ended.Sub(start), got)
	}
}

// TestServerDown: a dead mail server costs a few attempts per look, not one
// per waiting mail, and refused mails in between do not count.
func TestServerDown(t *testing.T) {
	e := setup(t, Options{})
	for range 10 {
		e.queue(Mail{})
	}
	tries := 0
	e.send = func(context.Context, mail.Message) error { tries++; return errors.New("no route") }
	e.flush(0)
	if tries != pauseAfter {
		t.Errorf("%d tries", tries)
	}
	e.send = func(context.Context, mail.Message) error { return &mail.Refused{Err: errors.New("550 no")} }
	e.flush(0)
	if s := e.b.Stats(); s.Failed != 7 || s.Waiting != 3 {
		t.Errorf("stats %+v", s)
	}
}

func TestRender(t *testing.T) {
	e := setup(t, Options{})
	e.do(func(tx *writer.Tx) error {
		_, err := tx.Exec(`CREATE TABLE unread (n INTEGER)`)
		return err
	})
	e.render = func(ctx context.Context, q sqlite.Querier, m Mail) (mail.Message, error) {
		switch m.Kind {
		case "skip":
			return mail.Message{}, Skip("read meanwhile")
		case "panic":
			panic("oops")
		case "error":
			return mail.Message{}, errors.New("no template")
		}
		var n int
		err := q.QueryRowContext(ctx, `SELECT count(*) FROM unread`).Scan(&n)
		if m.Key != "person:7" || !m.NotBefore.Equal(start) || n != 0 {
			t.Errorf("Render got %+v, %d", m, n)
		}
		return mail.Message{To: m.To, Text: "ok"}, err
	}
	skipped := e.queue(Mail{Kind: "skip", Data: []byte("s"), Secret: true})
	var broken []int64
	for range pauseAfter {
		broken = append(broken, e.queue(Mail{Kind: "panic"}), e.queue(Mail{Kind: "error"}))
	}
	e.queue(Mail{Key: "person:7"})
	e.flush(0)
	e.want("the mail behind the broken ones", e.texts(), "ok")
	got := e.entry(skipped)
	e.want("skipped", got.State+" "+got.Reason+" "+e.data(skipped), "skipped read meanwhile ")
	e.want("panic", e.entry(broken[0]).Reason, "outbox: Render panicked: oops")
	e.want("error", e.entry(broken[1]).State+" "+e.entry(broken[1]).Reason, "waiting no template")
}

func TestLimits(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerHour: 10, PerDay: 15}})
	var ids []int64
	for range 20 {
		ids = append(ids, e.queue(Mail{Data: []byte("n")}))
	}
	e.flush(0)
	e.want("nine of ten", e.texts(), strings.TrimSpace(strings.Repeat("n ", 9)))
	e.want("held", e.entry(ids[9]).Reason, "held: limit per hour")
	if s := e.b.Stats(); s.Held != 11 || s.Waiting != 11 || !s.Oldest.Equal(start) {
		t.Errorf("stats %+v", s)
	}
	e.queue(Mail{Data: []byte("u"), Urgent: true})
	late := e.queue(Mail{Data: []byte("u"), Urgent: true})
	e.flush(time.Minute)
	e.want("the reserve", e.texts(), "u")
	e.want("urgent held", e.entry(late).State+" "+e.entry(late).Reason, "waiting held: limit per hour")

	// Another Outbox, as after a restart, counts what the first one sent.
	e.b = e.outbox(Options{Limits: Limits{PerHour: 10, PerDay: 15}})
	e.flush(time.Minute)
	e.want("after a restart", e.texts(), "")
	e.flush(time.Hour)
	e.want("an hour later, up to the day's limit less its tenth", e.texts(), "u n n n")
	e.want("held by the day", e.entry(ids[19]).Reason, "held: limit per day")
	e.flush(24 * time.Hour)
	e.want("a day later", e.texts(), strings.TrimSpace(strings.Repeat("n ", 8)))
	if s := e.b.Stats(); s.Held != 0 || s.Waiting != 0 {
		t.Errorf("stats %+v", s)
	}
}

func TestLimitPerRecipient(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerRecipientHour: 2}})
	e.queue(Mail{Data: []byte("a1")})
	e.flush(0)
	e.queue(Mail{Data: []byte("a2"), To: "ADA@example.com"})
	third := e.queue(Mail{Data: []byte("a3"), Urgent: true})
	e.queue(Mail{Data: []byte("b1"), To: "bob@example.com"})
	e.flush(10 * time.Minute)
	e.want("two each", e.texts(), "a1 a3 b1")
	list, _ := List(t.Context(), e.db.R, Filter{State: Waiting, To: "ada@example.com"})
	if len(list) != 1 || list[0].ID != third-1 || list[0].Reason != "held: limit per recipient" || !list[0].Due.Equal(start.Add(time.Hour)) || list[0].Attempts != 0 {
		t.Errorf("held %+v", list)
	}
	e.flush(50 * time.Minute)
	e.want("once the first is an hour old", e.texts(), "a2")
}

// TestTwoOutboxes: a mail that another process has claimed is not sent
// again, unless that process never says how it went.
func TestTwoOutboxes(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{Data: []byte("a"), Expires: start.Add(time.Minute)})
	if _, _, ok, err := e.b.claim(t.Context(), id); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, _, ok, err := e.outbox(Options{}).claim(t.Context(), id); ok || err != nil {
		t.Errorf("claimed twice: %v", err)
	}
	e.flush(2 * time.Minute)
	e.want("while claimed", e.texts()+e.entry(id).State, Waiting)
	id = e.queue(Mail{Data: []byte("b")})
	e.b.claim(t.Context(), id)
	e.flush(e.b.attempt + spare)
	e.want("after the lease", e.texts(), "b")
}

func TestPending(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{Key: "person:7", Data: []byte("1"), NotBefore: start.Add(time.Minute)})
	e.queue(Mail{Key: "person:8", Data: []byte("other"), NotBefore: start.Add(time.Hour)})
	e.do(func(tx *writer.Tx) error {
		m, ok, err := Pending(tx, "person:7", "test")
		if err != nil || !ok || m.ID != id || string(m.Data) != "1" || m.To != "ada@example.com" || !m.NotBefore.Equal(start.Add(time.Minute)) {
			t.Errorf("Pending: %+v %v %v", m, ok, err)
		}
		return SetData(tx, id, []byte("1+2"))
	})
	e.flush(time.Minute)
	e.want("sent", e.texts(), "1+2")
	if at, err := LastSent(t.Context(), e.db.R, "person:7", "test"); err != nil || !at.Equal(e.now) {
		t.Errorf("LastSent %v %v", at, err)
	}
	err := e.w.Do(t.Context(), writer.Func(func(tx *writer.Tx) error {
		if _, ok, err := Pending(tx, "person:7", "test"); ok || err != nil {
			t.Errorf("Pending once sent: %v %v", ok, err)
		}
		return SetData(tx, id, []byte("3"))
	}))
	if err == nil {
		t.Error("SetData changed a sent mail")
	}
}

func TestForget(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{Key: "person:7", To: "old@example.com"})
	e.queue(Mail{To: "Ada@Example.com"})
	keep := e.queue(Mail{To: "bob@example.com"})
	e.flush(0)
	e.queue(Mail{Key: "person:7"})
	e.do(func(tx *writer.Tx) error { return Forget(tx, "", "") })
	if list, _ := List(t.Context(), e.db.R, Filter{}); len(list) != 4 {
		t.Errorf("an empty Forget left %d", len(list))
	}
	e.do(func(tx *writer.Tx) error { return Forget(tx, "person:7", "ada@example.com") })
	if list, _ := List(t.Context(), e.db.R, Filter{}); len(list) != 1 || list[0].ID != keep {
		t.Errorf("left %+v", list)
	}
}

func TestSweep(t *testing.T) {
	e := setup(t, Options{Keep: 48 * time.Hour})
	e.queue(Mail{})
	waiting := e.queue(Mail{NotBefore: start.Add(1000 * time.Hour)})
	e.flush(0)
	e.flush(47 * time.Hour)
	if list, _ := List(t.Context(), e.db.R, Filter{}); len(list) != 2 {
		t.Errorf("before Keep: %+v", list)
	}
	e.flush(2 * time.Hour)
	if list, _ := List(t.Context(), e.db.R, Filter{}); len(list) != 1 || list[0].ID != waiting {
		t.Errorf("after Keep: %+v", list)
	}
}

// TestRun: a queued mail goes out at once, without a Wake, and Run ends
// with the send under way cut off and its mail due again.
func TestRun(t *testing.T) {
	e := setup(t, Options{})
	e.b.grace = 50 * time.Millisecond
	sending := make(chan string)
	e.send = func(ctx context.Context, m mail.Message) error {
		sending <- m.Text
		if m.Text == "slow" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error)
	go func() { done <- e.b.Run(ctx) }()
	for _, text := range []string{"a", "b", "slow"} {
		id := e.queue(Mail{Data: []byte(text)})
		select {
		case got := <-sending:
			e.want("sending", got, text)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was not sent", text)
		}
		if text != "slow" {
			continue
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if got := e.entry(id); got.State != Waiting || got.Attempts != 0 || !got.Due.Equal(e.now) {
			t.Errorf("cut off: %+v", got)
		}
	}
	if err := e.b.Run(t.Context()); err == nil {
		t.Error("Run ran twice")
	}
}

func TestNew(t *testing.T) {
	e := setup(t, Options{})
	ok := e.b.o
	ok.Keep = time.Hour
	if _, err := New(e.db, e.w, ok); err == nil {
		t.Error("a Keep of an hour")
	}
	if _, err := New(e.db, e.w, Options{Sender: mail.Log{}}); err == nil {
		t.Error("no Render")
	}
	if err := e.w.Do(t.Context(), writer.Func(func(tx *writer.Tx) error {
		_, err := Queue(tx, Mail{Kind: "test"})
		return err
	})); err == nil {
		t.Error("a mail to nobody")
	}
}

// TestPlans: what runs for every mail reads an index.
func TestPlans(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{})
	for _, q := range []string{
		nextDue,
		unsaid,
		labelEnd,
		labelUpTo,
		`SELECT 1 FROM lith_mail INDEXED BY lith_mail_expires WHERE state = 'waiting' AND expires != 0 AND expires <= 1 AND (attempts = 0 OR due <= 1)`,
		`SELECT count(*) FROM lith_mail WHERE state = 'sent' AND ended > 1`,
		`SELECT ended FROM lith_mail WHERE recipient = 'a' AND state = 'sent' AND ended > 1 ORDER BY ended DESC LIMIT 1 OFFSET 2`,
		`SELECT id FROM lith_mail WHERE key = 'a' AND kind = 'b' AND state = 'waiting' AND attempts = 0 ORDER BY id DESC LIMIT 1`,
		`SELECT coalesce(max(ended), 0) FROM lith_mail WHERE key = 'a' AND kind = 'b' AND state = 'sent'`,
		`SELECT count(*) FROM lith_mail WHERE state = 'waiting'`,
		`SELECT id FROM lith_mail WHERE state IN ('sent', 'skipped', 'failed') AND ended < 1 LIMIT 1000`,
	} {
		rows, err := e.db.R.Query("EXPLAIN QUERY PLAN "+q, make([]any, strings.Count(q, "?"))...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a, b, c int
			var plan string
			if err := rows.Scan(&a, &b, &c, &plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, "INDEX") || strings.Contains(plan, "TEMP") {
				t.Errorf("%s\n%s", q, plan)
			}
		}
		rows.Close()
	}
}

// TestStopWaitsForAnswer: a mail that the server takes while Run stops is
// recorded as sent, and a refusal as one.
func TestStopWaitsForAnswer(t *testing.T) {
	for _, c := range []struct {
		answer error
		state  string
	}{{nil, Sent}, {&mail.Refused{Err: errors.New("550 no")}, Failed}} {
		e := setup(t, Options{})
		id := e.queue(Mail{})
		ctx, cancel := context.WithCancel(t.Context())
		e.send = func(ctx context.Context, _ mail.Message) error {
			cancel()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
				return c.answer
			}
		}
		if err := e.b.Run(ctx); err != nil {
			t.Error(err)
		}
		e.want("state", e.entry(id).State, c.state)
	}
}

// TestGiveUpCountsAttempts: the days a limit held a mail are no attempts.
func TestGiveUpCountsAttempts(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerDay: 1}})
	for range 4 {
		e.queue(Mail{})
	}
	last := e.queue(Mail{Data: []byte("last")})
	for range 4 {
		e.flush(25 * time.Hour)
	}
	e.texts()
	e.send = func(context.Context, mail.Message) error { return errors.New("no route") }
	e.flush(25 * time.Hour)
	if got := e.entry(last); got.State != Waiting || got.Attempts != 1 {
		t.Errorf("after one failure: %+v", got)
	}
	e.send = nil
	e.flush(time.Minute)
	e.want("tried again", e.texts(), "last")
}

func TestAddressWithName(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerRecipientHour: 1}})
	const named = "Ada <ada@example.com>"
	e.queue(Mail{To: named})
	e.queue(Mail{})
	odd := e.queue(Mail{To: "no address"})
	e.flush(0)
	if len(e.sent) != 2 || e.sent[0].To != named {
		t.Errorf("sent %+v", e.sent)
	}
	if list, err := List(t.Context(), e.db.R, Filter{To: named}); err != nil || len(list) != 2 || list[1].To != named {
		t.Errorf("list %+v %v", list, err)
	}
	e.do(func(tx *writer.Tx) error { return Forget(tx, "", "ada@example.com") })
	if list, _ := List(t.Context(), e.db.R, Filter{}); len(list) != 1 || list[0].ID != odd {
		t.Errorf("left %+v", list)
	}
}

// TestRenderMakesToken: Render may wait for a command while it holds its
// read transaction.
func TestRenderMakesToken(t *testing.T) {
	e := setup(t, Options{})
	e.do(func(tx *writer.Tx) error {
		_, err := tx.Exec(`CREATE TABLE tokens (hash TEXT)`)
		return err
	})
	e.render = func(ctx context.Context, q sqlite.Querier, m Mail) (mail.Message, error) {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM tokens`).Scan(&n); err != nil {
			return mail.Message{}, err
		}
		err := e.w.Do(ctx, writer.Func(func(tx *writer.Tx) error {
			_, err := tx.Exec(`INSERT INTO tokens VALUES ('hash')`)
			return err
		}))
		return mail.Message{To: m.To, Text: "token"}, err
	}
	e.queue(Mail{})
	e.queue(Mail{})
	e.flush(0)
	e.want("sent", e.texts(), "token token")
	var n int
	if err := e.db.R.QueryRow(`SELECT count(*) FROM tokens`).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d tokens, %v", n, err)
	}
}

// TestFlushBesideRun: both send, each mail once.
func TestFlushBesideRun(t *testing.T) {
	e := setup(t, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- e.b.Run(ctx) }()
	for range 20 {
		e.queue(Mail{Data: []byte("m")})
		if err := e.b.Flush(t.Context()); err != nil {
			t.Error(err)
		}
	}
	e.want("sent", e.texts(), strings.TrimSpace(strings.Repeat("m ", 20)))
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// TestOneBadMail: mails that the server says no to do not hold up the others,
// and a server that says no to all of them is left alone for a while.
func TestOneBadMail(t *testing.T) {
	e := setup(t, Options{})
	tries := 0
	e.send = func(_ context.Context, m mail.Message) error {
		tries++
		if m.Text == "bad" {
			return &mail.Deferred{Err: errors.New("450 greylisted")}
		}
		return nil
	}
	for range pauseAnswered + 5 {
		e.queue(Mail{Data: []byte("bad")})
	}
	e.queue(Mail{Data: []byte("good")})
	e.flush(0)
	if tries != pauseAnswered {
		t.Errorf("%d tries", tries)
	}
	e.flush(time.Minute)
	e.want("a look later", e.texts(), "good")
}

// TestUnwritable: mails that lith cannot write say nothing about the server.
func TestUnwritable(t *testing.T) {
	e := setup(t, Options{})
	server := mail.SMTP{Host: "127.0.0.1", Port: 1, From: netmail.Address{Address: "app@example.com"}}
	e.send = func(ctx context.Context, m mail.Message) error {
		if m.To == "ada" {
			return server.Send(ctx, m)
		}
		return nil
	}
	var bad int64
	for range pauseAnswered + 1 {
		bad = e.queue(Mail{To: "ada"})
	}
	e.queue(Mail{Data: []byte("good")})
	e.flush(0)
	e.want("behind them", e.texts(), "good")
	if got := e.entry(bad); got.State != Failed || !strings.Contains(got.Reason, "missing") {
		t.Errorf("%+v", got)
	}
}

// TestUnconfirmed: a server that takes the mail and never answers gets three
// copies, hours apart, not one for each of the retries.
func TestUnconfirmed(t *testing.T) {
	e := setup(t, Options{})
	tries := 0
	e.send = func(context.Context, mail.Message) error {
		if tries++; tries == 1 {
			return errors.New("no route")
		}
		return &mail.Unconfirmed{Err: errors.New("no answer")}
	}
	id := e.queue(Mail{})
	for range 10 {
		e.flush(time.Hour)
	}
	if got := e.entry(id); tries != 1+maxUnconfirmed || got.State != Failed || got.Reason != "no answer" {
		t.Errorf("%d tries, %+v", tries, got)
	}
}

// TestCutUnconfirmed: a mail that the server may have when Run is cut off
// counts as tried, so nothing is added to it under the same Message-ID.
func TestCutUnconfirmed(t *testing.T) {
	e := setup(t, Options{})
	e.b.grace = 10 * time.Millisecond
	id := e.queue(Mail{Key: "a"})
	ctx, cancel := context.WithCancel(t.Context())
	e.send = func(ctx context.Context, _ mail.Message) error {
		cancel()
		<-ctx.Done()
		return &mail.Unconfirmed{Err: ctx.Err()}
	}
	if err := e.b.Run(ctx); err != nil {
		t.Error(err)
	}
	if got := e.entry(id); got.State != Waiting || got.Attempts != 1 || !got.Due.Equal(start.Add(time.Hour)) {
		t.Errorf("%+v", got)
	}
}

// TestUrgentNoes: urgent mails that the server says no to leave the others
// their turn.
func TestUrgentNoes(t *testing.T) {
	e := setup(t, Options{})
	e.send = func(_ context.Context, m mail.Message) error {
		if m.Text == "bad" {
			return &mail.Deferred{Err: errors.New("450 greylisted")}
		}
		return nil
	}
	for range 2 * pauseAnswered {
		e.queue(Mail{Data: []byte("bad"), Urgent: true})
	}
	e.queue(Mail{Data: []byte("good")})
	e.flush(0)
	e.want("in the same look", e.texts(), "good")
}

// TestLabelBatches: a limit gives every mail it holds its reason.
func TestLabelBatches(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerHour: 1}})
	e.queue(Mail{})
	e.flush(0)
	e.do(func(tx *writer.Tx) error {
		for range 2*batch + 1 {
			if _, err := Queue(tx, Mail{To: "ada@example.com", Kind: "test", NotBefore: e.now}); err != nil {
				return err
			}
		}
		return nil
	})
	later := e.queue(Mail{NotBefore: start.Add(time.Hour)})
	e.flush(0)
	if s := e.b.Stats(); s.Held != 2*batch+1 || e.entry(later).Reason != "" {
		t.Errorf("stats %+v, later %+v", s, e.entry(later))
	}
}

// TestStopWhileRecording: a stop ends the tries to store an outcome soon.
func TestStopWhileRecording(t *testing.T) {
	e := setup(t, Options{})
	e.b.grace = 50 * time.Millisecond
	e.do(func(tx *writer.Tx) error {
		if err := tables(tx); err != nil {
			return err
		}
		_, err := tx.Exec(`CREATE TRIGGER busy BEFORE UPDATE OF state ON lith_mail BEGIN SELECT raise(ABORT, 'busy'); END`)
		return err
	})
	e.queue(Mail{})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	if err := e.b.Run(ctx); err != nil || time.Since(begun) > 5*time.Second {
		t.Errorf("%v after %v", err, time.Since(begun))
	}
}

// TestBusyDatabase: another process holds the write lock as Run starts and
// as an outcome is to be stored. Run goes on, and the mail goes out once.
func TestBusyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(t.Context(), path, sqlite.Options{BusyTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w, err := writer.New(db, writer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(context.Background())
	defer w.Close()
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	lock := func(q string) {
		if _, err := conn.ExecContext(context.Background(), q); err != nil {
			t.Error(err)
		}
	}
	sent := make(chan struct{}, 9)
	b, err := New(db, w, Options{Log: slog.New(slog.DiscardHandler),
		Render: func(context.Context, sqlite.Querier, Mail) (mail.Message, error) { return mail.Message{}, nil },
		Sender: mail.SenderFunc(func(_ context.Context, m mail.Message) error {
			if m.To != "ada@example.com" {
				t.Errorf("To %q", m.To)
			}
			lock("BEGIN IMMEDIATE")
			time.AfterFunc(200*time.Millisecond, func() { lock("ROLLBACK") })
			sent <- struct{}{}
			return nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	lock("BEGIN IMMEDIATE")
	if err := b.Flush(t.Context()); err == nil {
		t.Error("no error from a locked database")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- b.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	lock("ROLLBACK")
	if err := w.Do(t.Context(), writer.Func(func(tx *writer.Tx) error {
		_, err := Queue(tx, Mail{To: "ada@example.com", Kind: "test"})
		return err
	})); err != nil {
		t.Fatal(err)
	}
	<-sent
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	list, err := List(t.Context(), db.R, Filter{})
	if err != nil || len(list) != 1 || list[0].State != Sent || b.Stats().Sent != 1 {
		t.Errorf("%+v %v, stats %+v", list, err, b.Stats())
	}
}

// TestRenderRefuses: a mail that can never be written is given up at once.
func TestRenderRefuses(t *testing.T) {
	e := setup(t, Options{})
	e.render = func(context.Context, sqlite.Querier, Mail) (mail.Message, error) {
		return mail.Message{}, &mail.Refused{Err: errors.New("no such invoice")}
	}
	id := e.queue(Mail{})
	e.flush(0)
	e.want("refused", e.entry(id).State+" "+e.entry(id).Reason, "failed no such invoice")
}

func TestSenderPanics(t *testing.T) {
	e := setup(t, Options{})
	e.send = func(context.Context, mail.Message) error { panic("oops") }
	id := e.queue(Mail{})
	e.flush(0)
	e.want("reason", e.entry(id).State+" "+e.entry(id).Reason, "waiting outbox: the Sender panicked: oops")
}

// TestForgetUnderWay: a mail forgotten while it is sent is no failure.
func TestForgetUnderWay(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{})
	e.send = func(context.Context, mail.Message) error {
		e.do(func(tx *writer.Tx) error { return Forget(tx, "", "ada@example.com") })
		return errors.New("no route")
	}
	e.flush(0)
	if s := e.b.Stats(); s.Failed != 0 || s.Retries != 0 || s.Waiting != 0 {
		t.Errorf("stats %+v", s)
	}
}

// TestPendingOnlyUntried: neither Pending nor SetData reaches a mail that an
// attempt has started on, or Pending one that has expired.
func TestPendingOnlyUntried(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{Key: "expired", NotBefore: time.Now(), Expires: time.Now().Add(-time.Minute)})
	id := e.queue(Mail{Key: "tried"})
	e.do(func(tx *writer.Tx) error {
		if _, ok, err := Pending(tx, "expired", "test"); ok || err != nil {
			t.Errorf("an expired mail is pending: %v", err)
		}
		return nil
	})
	e.send = func(context.Context, mail.Message) error { return errors.New("no route") }
	e.flush(0)
	err := e.w.Do(t.Context(), writer.Func(func(tx *writer.Tx) error {
		if _, ok, err := Pending(tx, "tried", "test"); ok || err != nil {
			t.Errorf("a tried mail is pending: %v", err)
		}
		return SetData(tx, id, []byte("new"))
	}))
	if err == nil || e.entry(id).State != Waiting {
		t.Errorf("SetData on a tried mail: %v", err)
	}
}

// TestQueued: an entry says when its mail was queued, also one for later.
func TestQueued(t *testing.T) {
	e := setup(t, Options{})
	later := time.Now().Add(48 * time.Hour)
	id := e.queue(Mail{Kind: "reminder", Key: "person:7", NotBefore: later})
	e.queue(Mail{})
	if got := e.entry(id); time.Since(got.Queued) > time.Minute || got.Due.Unix() != later.Unix() {
		t.Errorf("%+v", got)
	}
	for _, f := range []Filter{{Kind: "reminder"}, {Key: "person:7"}} {
		if list, err := List(t.Context(), e.db.R, f); err != nil || len(list) != 1 || list[0].ID != id {
			t.Errorf("%+v: %+v %v", f, list, err)
		}
	}
}

// TestTopic: every command that changes a mail touches Topic.
func TestTopic(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerHour: 1}})
	touched := func(what string, want bool) {
		t.Helper()
		e.mu.Lock()
		defer e.mu.Unlock()
		if slices.Contains(e.topics, Topic) != want {
			t.Errorf("%s: topics %q", what, e.topics)
		}
		e.topics = nil
	}
	e.flush(0)
	touched("nothing to do", false)
	e.queue(Mail{Key: "a", Data: []byte("x")})
	touched("Queue", true)
	e.do(func(tx *writer.Tx) error { return SetData(tx, 1, []byte("y")) })
	touched("SetData", true)
	e.send = func(context.Context, mail.Message) error { return errors.New("no route") }
	if _, _, _, err := e.b.claim(t.Context(), 1); err != nil {
		t.Error(err)
	}
	touched("claim", true)
	if err := e.b.record(t.Context(), Mail{ID: 1}, false, errors.New("no route")); err != nil {
		t.Error(err)
	}
	touched("a retry", true)
	e.send = nil
	e.flush(time.Hour)
	touched("sent", true)
	e.queue(Mail{Key: "b"})
	touched("Queue", true)
	e.flush(0)
	touched("held", true)
	e.flush(0)
	touched("still held", false)
	e.do(func(tx *writer.Tx) error { return Forget(tx, "b", "") })
	touched("Forget", true)
}

func TestGap(t *testing.T) {
	const gap = 60 * time.Millisecond
	e := setup(t, Options{Limits: Limits{Gap: gap}})
	var at []time.Time
	e.send = func(context.Context, mail.Message) error { at = append(at, time.Now()); return nil }
	for range 3 {
		e.queue(Mail{})
	}
	e.flush(0)
	if len(at) != 3 || at[1].Sub(at[0]) < gap || at[2].Sub(at[1]) < gap {
		t.Errorf("sent at %v", at)
	}
}

// TestWake: Run looks again at a Wake, and at its tick.
func TestWake(t *testing.T) {
	for _, tick := range []time.Duration{time.Hour, 20 * time.Millisecond} {
		e := setup(t, Options{})
		e.b.tick = tick
		var broken atomic.Bool
		broken.Store(true)
		tried := make(chan bool, 1000)
		e.b.o.Sender = mail.SenderFunc(func(context.Context, mail.Message) error {
			tried <- broken.Load()
			if broken.Load() {
				return errors.New("bad settings")
			}
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- e.b.Run(ctx) }()
		id := e.queue(Mail{})
		<-tried
		for e.entry(id).Reason == "" {
			time.Sleep(time.Millisecond)
		}
		broken.Store(false)
		e.do(func(tx *writer.Tx) error {
			_, err := tx.Exec(`UPDATE lith_mail SET due = 0`)
			return err
		})
		if tick == time.Hour {
			e.b.Wake()
		}
		select {
		case <-tried:
		case <-time.After(5 * time.Second):
			t.Errorf("tick %v: no second look", tick)
		}
		cancel()
		<-done
	}
}

func TestOwnGiveUp(t *testing.T) {
	e := setup(t, Options{GiveUp: 2 * time.Minute})
	e.send = func(context.Context, mail.Message) error { return errors.New(strings.Repeat("no route ", 100)) }
	id := e.queue(Mail{})
	e.flush(0)
	e.want("after one attempt", e.entry(id).State, Waiting)
	e.flush(time.Minute)
	if got := e.entry(id); got.State != Failed || len(got.Reason) != 500 {
		t.Errorf("after the second: %+v", got)
	}
}

// TestClockCameBack: mails sent while the clock ran ahead hold nobody up.
func TestClockCameBack(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerHour: 2, PerRecipientHour: 1}})
	e.queue(Mail{Data: []byte("a")})
	e.flush(1000 * time.Hour)
	e.now = start
	e.queue(Mail{Data: []byte("b")})
	e.flush(0)
	e.want("sent", e.texts(), "a b")
}

// TestCrashes: a mail whose every attempt takes the process down ends too,
// and the attempts get rarer.
func TestCrashes(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{Data: []byte("a"), Secret: true})
	crashes := 0
	for e.entry(id).State == Waiting && crashes < 100 {
		e.now = e.entry(id).Due
		if _, _, ok, err := e.b.claim(t.Context(), id); err != nil {
			t.Fatal(err)
		} else if ok {
			crashes++
		}
	}
	if got := e.entry(id); got.State != Failed || got.Reason == "" || crashes > 50 || e.data(id) != "" || e.now.Sub(start) > 80*time.Hour {
		t.Errorf("%d crashes in %v: %+v", crashes, e.now.Sub(start), got)
	}
	if s := e.b.Stats(); s.Failed != 1 {
		t.Errorf("stats %+v", s)
	}
}

// TestSweepFails: a table of the app's that refers to old mails stops
// their clean-up, not the mail.
func TestSweepFails(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{})
	e.flush(0)
	e.do(func(tx *writer.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE invites (mail INTEGER REFERENCES lith_mail(id))`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO invites VALUES (?)`, id)
		return err
	})
	e.now = e.now.Add(31 * 24 * time.Hour)
	next := e.queue(Mail{})
	if err := e.b.Flush(t.Context()); err == nil {
		t.Error("no error")
	}
	if got := e.entry(next); got.State != Sent {
		t.Errorf("%+v", got)
	}
	if err := e.b.Flush(t.Context()); err != nil {
		t.Errorf("swept again at the next look: %v", err)
	}
}

// TestTablesDropped: an Exclusive may drop every table of the app.
func TestTablesDropped(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{})
	e.flush(0)
	err := e.w.Exclusive(t.Context(), func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DROP TABLE lith_mail`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	e.flush(0)
	e.texts()
	e.queue(Mail{Data: []byte("a")})
	e.flush(0)
	e.want("after the reset", e.texts(), "a")
}

// TestHungUp: a server that hangs up after every finished mail may have
// delivered each, so the copies are few and spread out.
func TestHungUp(t *testing.T) {
	e := setup(t, Options{})
	tries := 0
	e.send = func(context.Context, mail.Message) error {
		tries++
		return &mail.Unconfirmed{Err: errors.New("hung up"), HungUp: true}
	}
	id := e.queue(Mail{})
	for e.entry(id).State == Waiting && e.now.Before(start.Add(100*time.Hour)) {
		e.flush(max(0, e.entry(id).Due.Sub(e.now)))
		if tries == 1 && !e.entry(id).Due.Equal(start.Add(time.Minute)) {
			t.Errorf("after the first: %+v", e.entry(id))
		}
	}
	if d := e.now.Sub(start); tries != maxHungUp || d < 60*time.Hour || d > 72*time.Hour {
		t.Errorf("%d copies in %v", tries, d)
	}
}

// behind runs before in a command that keeps the writer busy until each of
// fns, started in turn, waits for it: they looked at the database as it was.
func (e *env) behind(before func(tx *writer.Tx), fns ...func()) {
	e.t.Helper()
	busy, free := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		e.do(func(tx *writer.Tx) error {
			close(busy)
			<-free
			before(tx)
			return nil
		})
	})
	<-busy
	for i, fn := range fns {
		wg.Go(fn)
		for end := time.Now().Add(10 * time.Second); e.w.Stats().Queue <= i && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
	}
	close(free)
	wg.Wait()
}

// TestHoldLeavesClaim: a hold for a recipient does not end the claim that
// another Outbox made since the look.
func TestHoldLeavesClaim(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerRecipientHour: 1}})
	e.queue(Mail{})
	e.flush(0)
	id := e.queue(Mail{})
	e.now = e.now.Add(time.Hour - time.Second)
	other := e.outbox(Options{})
	e.behind(func(*writer.Tx) {}, func() {
		if _, _, ok, err := other.claim(context.Background(), id); !ok || err != nil {
			t.Errorf("claim: %v %v", ok, err)
		}
	}, func() {
		if err := e.b.Flush(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if got := e.entry(id); !got.Due.Equal(e.now.Add(attempt + spare)) {
		t.Errorf("claimed until %v, not %v: %+v", got.Due, e.now.Add(attempt+spare), got)
	}
}

// TestExpiresBeforeClaim: a mail that expires while its claim waits for the
// writer is not sent.
func TestExpiresBeforeClaim(t *testing.T) {
	e := setup(t, Options{})
	id := e.queue(Mail{Data: []byte("code"), Expires: start.Add(time.Minute)})
	var late atomic.Int64 // the flush reads the clock while the command sets it
	e.b.o.Now = func() time.Time { return start.Add(time.Duration(late.Load())) }
	e.behind(func(*writer.Tx) { late.Store(int64(2 * time.Minute)) }, func() {
		if err := e.b.Flush(context.Background()); err != nil {
			t.Error(err)
		}
	})
	e.want("sent", e.texts(), "")
	e.want("state", e.entry(id).State+" "+e.entry(id).Reason, "skipped expired")
}

// TestPendingNotBefore: Pending returns the time that Queue was given, not
// the end of a hold.
func TestPendingNotBefore(t *testing.T) {
	e := setup(t, Options{Limits: Limits{PerRecipientHour: 1}})
	e.queue(Mail{})
	id := e.queue(Mail{Key: "person:7"})
	e.flush(0)
	if got := e.entry(id); !got.Due.Equal(start.Add(time.Hour)) {
		t.Fatalf("not held: %+v", got)
	}
	e.do(func(tx *writer.Tx) error {
		m, ok, err := Pending(tx, "person:7", "test")
		if !ok || !m.NotBefore.Equal(start) {
			t.Errorf("%v %+v", ok, m)
		}
		return err
	})
}

// TestPendingWithoutKey: mails without a key belong to nobody in particular.
func TestPendingWithoutKey(t *testing.T) {
	e := setup(t, Options{})
	e.queue(Mail{})
	e.do(func(tx *writer.Tx) error {
		m, ok, err := Pending(tx, "", "test")
		if ok {
			t.Errorf("found %+v", m)
		}
		return err
	})
}

// TestLogWithoutAnswer: the log has the server's code, not its words, which
// may name the recipient.
func TestLogWithoutAnswer(t *testing.T) {
	e := setup(t, Options{})
	var log strings.Builder
	e.b.o.Log = slog.New(slog.NewTextHandler(&log, nil))
	e.send = func(context.Context, mail.Message) error {
		return fmt.Errorf("mail: recipient: %w", &textproto.Error{Code: 421, Msg: "4.7.0 <ada@example.com> try again later"})
	}
	id := e.queue(Mail{})
	e.flush(0)
	if s := log.String(); strings.Contains(s, "ada@") || !strings.Contains(s, "mail: recipient: 421") {
		t.Error(s)
	}
	e.want("List", e.entry(id).Reason, `mail: recipient: 421 "4.7.0 <ada@example.com> try again later"`)
}

// TestNothingDropped: mails queued while one is sent do not count as values
// that a subscriber lost.
func TestNothingDropped(t *testing.T) {
	e := setup(t, Options{})
	sending, answer := make(chan struct{}, 10), make(chan struct{})
	e.send = func(context.Context, mail.Message) error { sending <- struct{}{}; <-answer; return nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- e.b.Run(ctx) }()
	e.queue(Mail{})
	<-sending
	for range 3 {
		e.queue(Mail{})
	}
	close(answer)
	for range 3 {
		<-sending
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if n := e.w.Stats().Dropped; n != 0 {
		t.Errorf("%d dropped", n)
	}
}

// TestFlushContext: a Flush that waits for another ends with its context.
func TestFlushContext(t *testing.T) {
	e := setup(t, Options{})
	sending, answer := make(chan struct{}), make(chan struct{})
	e.send = func(context.Context, mail.Message) error { close(sending); <-answer; return nil }
	e.queue(Mail{})
	done := make(chan error)
	go func() { done <- e.b.Flush(context.Background()) }()
	<-sending
	late := time.AfterFunc(2*time.Second, func() { close(answer) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := e.b.Flush(ctx); !errors.Is(err, context.DeadlineExceeded) || !late.Stop() {
		t.Errorf("not at its deadline: %v", err)
	} else {
		close(answer)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// TestSlowSender: an attempt lasts as long as an SMTP with a long Timeout may
// take, and the claim longer than that.
func TestSlowSender(t *testing.T) {
	e := setup(t, Options{})
	s := mail.SMTP{Timeout: 10 * time.Minute}
	for _, sender := range []mail.Sender{s, &s} {
		o := e.b.o
		o.Sender = sender
		b, err := New(e.db, e.w, o)
		if err != nil {
			t.Fatal(err)
		}
		if b.attempt < 13*time.Minute {
			t.Errorf("an attempt of %v", b.attempt)
		}
		id := e.queue(Mail{})
		if _, _, ok, err := b.claim(t.Context(), id); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if got := e.entry(id); !got.Due.After(e.now.Add(b.attempt)) {
			t.Errorf("claimed until %v", got.Due)
		}
	}
}

package outbox

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	if _, _, ok, err := e.b.claim(t.Context(), id, e.now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, _, ok, err := e.outbox(Options{}).claim(t.Context(), id, e.now); ok || err != nil {
		t.Errorf("claimed twice: %v", err)
	}
	e.flush(2 * time.Minute)
	e.want("while claimed", e.texts()+e.entry(id).State, Waiting)
	id = e.queue(Mail{Data: []byte("b")})
	e.b.claim(t.Context(), id, e.now)
	e.flush(lease)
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
		`SELECT id, recipient, urgent FROM lith_mail INDEXED BY lith_mail_waiting WHERE state = 'waiting' AND due <= 1 ORDER BY urgent DESC, id LIMIT 1`,
		`SELECT 1 FROM lith_mail INDEXED BY lith_mail_expires WHERE state = 'waiting' AND expires != 0 AND expires <= 1 AND (attempts = 0 OR due <= 1)`,
		`SELECT count(*) FROM lith_mail WHERE state = 'sent' AND ended > 1`,
		`SELECT ended FROM lith_mail WHERE recipient = 'a' AND state = 'sent' AND ended > 1 ORDER BY ended DESC LIMIT 1 OFFSET 2`,
		`SELECT id FROM lith_mail WHERE key = 'a' AND kind = 'b' AND state = 'waiting' AND attempts = 0 ORDER BY id DESC LIMIT 1`,
		`SELECT coalesce(max(ended), 0) FROM lith_mail WHERE key = 'a' AND kind = 'b' AND state = 'sent'`,
		`SELECT count(*) FROM lith_mail WHERE state = 'waiting'`,
		`SELECT id FROM lith_mail WHERE state IN ('sent', 'skipped', 'failed') AND ended < 1 LIMIT 1000`,
	} {
		rows, err := e.db.R.Query("EXPLAIN QUERY PLAN " + q)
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

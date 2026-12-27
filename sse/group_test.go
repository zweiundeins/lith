package sse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/zweiundeins/lith/internal/share"
	"github.com/zweiundeins/lith/internal/shutdown"
)

// plain decodes what a stream has sent so far, which may end in the middle
// of a zstd frame but not in the middle of an event.
func plain(t testing.TB, coding string, body []byte) string {
	t.Helper()
	if coding == "" {
		return string(body)
	}
	if coding != Zstd {
		t.Fatalf("plain: coding %q", coding)
	}
	d, err := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	out, err := io.ReadAll(d)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("decoding %d bytes: %v", len(body), err)
	}
	return string(out)
}

// beats matches the heartbeats in a decoded stream: the
// numbered comments of groupModel.
var beats = regexp.MustCompile(`: beat (\d+)\n\n`)

// modelStream is a stream of groupModel and what an unshared stream would
// have delivered.
type modelStream struct {
	s      *Stream
	rec    *recorder
	cancel context.CancelFunc
	id     int
	want   strings.Builder
	src    []byte // the view's n-th frame, which it has yet to write
	n      uint64
	coding string
}

// groupModel drives a group and streams of every kind through the steps
// that script picks, and checks the streams' bodies, now and then while
// they are open and as each closes. It reports how many writes were shared.
func groupModel(t *testing.T, script []byte) (shared int) {
	next := func(n int) int {
		if len(script) == 0 {
			return 0
		}
		b := script[0]
		script = script[1:]
		return int(b) % n
	}
	window := 15 + next(6)
	budget := []*Budget{nil, NewBudget(BudgetOptions{Limit: -1}), NewBudget(BudgetOptions{Limit: 3 << 20}), NewBudget(BudgetOptions{Limit: 64 << 20}), NewBudget(BudgetOptions{Limit: 64 << 20, Refuse: true})}[next(5)]
	o := Options{ZstdWindow: window, ZstdLowMemory: next(2) == 1, Budget: budget}
	rows := []int{1, 20, 200, 20, 1, 1500}[next(6)]
	least, every := 1+next(4), 1+next(20)
	g := share.New(o, least, every)
	var streams []*modelStream
	var ping, ids, checks int
	var version uint64
	beat := func() []byte { ping++; return Comment(fmt.Sprintf("beat %d", ping)) }
	closing := false // check every body
	check := func(m *modelStream) {
		t.Helper()
		if checks++; m.coding == Brotli || checks%16 != 0 && !closing {
			return // brotli's last bytes come with Close
		}
		all := plain(t, m.s.Encoding(), m.rec.body.Bytes())
		newest := 0
		for _, b := range beats.FindAllStringSubmatch(all, -1) {
			n, _ := strconv.Atoi(b[1])
			if n <= newest {
				t.Fatalf("stream %d got heartbeat %d after %d", m.id, n, newest)
			}
			newest = n
		}
		got := beats.ReplaceAllString(all, "")
		if got != m.want.String() {
			t.Fatalf("stream %d has %d bytes of events, want %d", m.id, len(got), m.want.Len())
		}
	}
	finish := func(m *modelStream) {
		t.Helper()
		if m.coding == Brotli {
			b, err := io.ReadAll(decoder(t, Brotli, m.rec.body.Bytes()))
			if err != nil || beats.ReplaceAllString(string(b), "") != m.want.String() {
				t.Fatalf("brotli stream %d: %v", m.id, err)
			}
			return
		}
		closing = true
		check(m)
		closing = false
		if m.coding == Zstd {
			// A stream closed cleanly ends its last frame.
			d, _ := zstd.NewReader(bytes.NewReader(m.rec.body.Bytes()), zstd.WithDecoderConcurrency(1))
			defer d.Close()
			if _, err := io.Copy(io.Discard, d); err != nil {
				t.Fatalf("stream %d, closed: %v", m.id, err)
			}
		}
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	take := func(m *modelStream) {
		src, n := m.src, m.n
		m.src = nil
		if src == nil {
			return
		}
		share.Offer(m.s, g, n, src)
		switch next(24) {
		case 0: // tailored: the frame and more
			extra := Comment(fmt.Sprintf("private %d %d", m.id, n))
			ok(m.s.Write(src, extra))
			m.want.Write(src)
			m.want.Write(extra)
		case 1: // a write of its own first
			extra := Comment(fmt.Sprintf("private %d %d", m.id, version))
			ok(m.s.Write(extra))
			ok(m.s.Write(src))
			m.want.Write(extra)
			m.want.Write(src)
		case 2: // the same bytes, but not the frame itself
			ok(m.s.Write(bytes.Clone(src)))
			m.want.Write(src)
		default:
			ok(m.s.Write(src))
			m.want.Write(src)
		}
		if m.s.open {
			shared++
			if m.s.enc != nil || m.s.tier.coding != "" {
				t.Fatal("a stream in a group holds an encoder")
			}
		}
		check(m)
	}
	for len(script) > 0 {
		switch op := next(16); {
		case op < 2 && len(streams) < 12:
			ids++
			ctx, cancel := context.WithCancel(context.Background())
			m := &modelStream{rec: newRecorder(), cancel: cancel, id: ids, coding: []string{Zstd, Zstd, Zstd, Zstd, "", Brotli}[next(6)]}
			s, err := Open(m.rec, request(ctx, m.coding), o)
			if errors.Is(err, ErrNoRoom) {
				cancel()
				continue
			}
			ok(err)
			m.s, m.coding = s, s.Encoding()
			streams = append(streams, m)
		case op < 8: // a new frame; some streams are slow to take it
			version++
			src := table(rows, int(version))
			for _, m := range streams {
				m.src, m.n = src, version
				if next(6) > 0 {
					take(m)
				}
			}
		case op == 8: // heartbeats fall due
			for _, m := range streams {
				if next(3) == 0 {
					continue
				}
				if next(16) == 0 { // it no longer watches the view
					share.Recheck(m.s, func(share.Group) bool { return false })
				}
				in := m.s.epoch != 0
				again, err := share.Beat(m.s, time.Duration(next(2))*time.Hour, beat)
				ok(err)
				if again == 0 {
					ok(m.s.Ping(beat()))
				} else if !in {
					t.Fatal("a stream outside a group left its heartbeat to one")
				}
				check(m)
			}
		case op == 15 && next(4) == 0: // the view goes, and another comes
			g = share.New(o, least, every)
			version = 0
			for _, m := range streams {
				m.src = nil
			}
		case len(streams) == 0:
		default:
			i := next(len(streams))
			m := streams[i]
			switch op {
			case 9:
				take(m)
			case 10:
				e := Comment(fmt.Sprintf("private %d notice %d", m.id, version))
				ok(m.s.Write(e))
				m.want.Write(e)
				check(m)
			case 11:
				if budget != nil {
					budget.SetLimit(int64(1+next(64)) << 20)
				}
			case 12:
				ok(m.s.Ping(beat()))
				check(m)
			case 13:
				ok(m.s.Hibernate())
				check(m)
			case 14, 15: // it ends, with last events or without, or its client leaves
				switch next(3) {
				case 0:
					last := Reconnect(fmt.Sprint("stream", m.id))
					ok(m.s.CloseWith(last))
					m.want.Write(last)
					finish(m)
				case 1:
					ok(m.s.Close())
					finish(m)
				default:
					m.cancel()
					m.s.Close()
				}
				m.cancel()
				streams = append(streams[:i], streams[i+1:]...)
			}
		}
	}
	for _, m := range streams {
		ok(m.s.Close())
		finish(m)
		m.cancel()
		if dir := os.Getenv("LITH_GROUP_BODIES"); dir != "" && m.coding == Zstd {
			// For another decoder: the body and its events.
			name := filepath.Join(dir, fmt.Sprintf("%d-%d", len(m.want.String()), m.id))
			os.WriteFile(name+".zst", m.rec.body.Bytes(), 0o644)
			os.WriteFile(name+".txt", []byte(m.want.String()), 0o644)
		}
	}
	if budget != nil {
		if st := budget.Stats(); st.Reserved != 0 || st.Frames != 0 || len(st.Streams) != 0 {
			t.Fatalf("the budget after every stream closed: %+v", st)
		}
	}
	return shared
}

func groupScript(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// Streams that share a group's frames deliver exactly what each would have
// delivered alone, whatever else they do between them: they join late, miss
// frames, write their own events, hibernate, end.
func TestGroupDecodes(t *testing.T) {
	shared := 0
	for seed := range uint64(60) {
		shared += groupModel(t, groupScript(seed, 600))
	}
	if shared < 1000 {
		t.Errorf("only %d writes were shared", shared)
	}
	t.Logf("%d writes shared", shared)
}

func FuzzGroup(f *testing.F) {
	for seed := range uint64(8) {
		f.Add(groupScript(seed, 200))
	}
	f.Fuzz(func(t *testing.T, script []byte) {
		if len(script) > 4000 {
			return
		}
		groupModel(t, script)
	})
}

// writeFrame writes src, the n-th frame of g's view, and reports whether
// the stream shared it.
func writeFrame(t testing.TB, s *Stream, g share.Group, n int, src []byte) bool {
	t.Helper()
	share.Offer(s, g, uint64(n), src)
	if err := s.Write(src); err != nil {
		t.Fatal(err)
	}
	return s.open
}

func openTest(t *testing.T, o Options) (*Stream, *recorder) {
	t.Helper()
	rec := newRecorder()
	s, err := Open(rec, request(t.Context(), Zstd), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, rec
}

// A group's bytes hold the view's frames and heartbeats alone: what its
// streams write besides never enters them, compressed or as history.
func TestGroupHoldsNothingPrivate(t *testing.T) {
	g := share.New(Options{}, 2, 3).(*group)
	const secret = "token-5f1d9c0b7a"
	s, rec := openTest(t, Options{})
	other, _ := openTest(t, Options{})
	pure := new(bytes.Buffer) // a decoder that gets the group's parts alone
	var want strings.Builder
	shared, seq := 0, uint64(0)
	for i := 1; i <= 60; i++ {
		src := table(20, i)
		if writeFrame(t, s, g, i, src) {
			shared++
		}
		writeFrame(t, other, g, i, src)
		if i%7 == 0 {
			if err := s.Write(PatchSignals([]byte(`{"secret":"`+secret+`"}`), false)); err != nil {
				t.Fatal(err)
			}
		}
		if len(g.log) == 0 {
			continue
		}
		p := g.log[len(g.log)-1]
		if p.seq != seq+1 {
			t.Fatalf("frame %d is part %d after %d", i, p.seq, seq)
		}
		seq = p.seq
		if p.start && pure.Len() > 0 {
			pure.Write(endFrame)
		}
		pure.Write(p.bytes)
		want.Write(src)
		if bytes.Contains(p.bytes, []byte(secret[:8])) {
			t.Fatal("the group's bytes hold a stream's own event")
		}
	}
	if shared < 20 || shared == 60 {
		t.Fatalf("%d of 60 writes were shared", shared)
	}
	if got := plain(t, Zstd, pure.Bytes()); got != want.String() {
		t.Fatal("the group's parts alone don't decode to the view's frames")
	}
	if n := strings.Count(plain(t, Zstd, rec.body.Bytes()), secret); n != 8 {
		t.Fatalf("the stream delivered %d of its 8 own events", n)
	}
}

// A budget books a group's encoder once, and its streams' encoders not at
// all, and the encoder follows the limit as a stream's does.
func TestGroupBudget(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 64 << 20})
	o := Options{Budget: b}
	g := share.New(o, 8, 100).(*group)
	var ss []*Stream
	for range 10 {
		s, _ := openTest(t, o)
		ss = append(ss, s)
	}
	frames := 0
	round := func() (shared int) {
		frames++
		src := frame(frames)
		for _, s := range ss {
			if writeFrame(t, s, g, frames, src) {
				shared++
			}
		}
		return shared
	}
	round()
	if n := round(); n != len(ss) {
		t.Fatalf("%d of %d streams share", n, len(ss))
	}
	st := b.Stats()
	if st.Frames != g.tier.heap || g.tier.window < 19 || st.Streams["zstd asleep"] != len(ss) {
		t.Fatalf("the budget with a group: %+v, it holds %v", st, g.tier)
	}
	b.SetLimit(1200 << 10)
	if n := round(); n != len(ss) {
		t.Errorf("%d of %d streams share under a lower limit", n, len(ss))
	}
	if st := b.Stats(); st.Reserved > st.Limit || st.Frames != g.tier.heap || !g.tier.holds(g.frame) {
		t.Errorf("under a lower limit: %+v for a group of %v", st, g.tier)
	}
	b.SetLimit(500 << 10)
	if n := round(); n != 0 || g.enc != nil {
		t.Errorf("%d streams share without room for an encoder", n)
	}
	if st := b.Stats(); st.Reserved > st.Limit {
		t.Errorf("without room: %+v", st)
	}
	b.SetLimit(1200 << 10)
	round()
	if n := round(); n != len(ss) {
		t.Errorf("%d of %d streams share once there is room again", n, len(ss))
	}
}

// With Refuse, streams that share an encoder leave the budget's room for
// new ones as streams that each hold the least do.
func TestGroupCostsNoAdmission(t *testing.T) {
	for limit, views := range map[int64]int{8 << 20: 1, 12 << 20: 1, 24 << 20: 3} {
		var open [2]int
		for i, least := range []int{8, 1 << 30} {
			b := NewBudget(BudgetOptions{Limit: limit, Refuse: true})
			o := Options{Budget: b, Frame: 40 << 10}
			var gs []*group // each tab watches one view
			for range views {
				gs = append(gs, share.New(o, least, 100).(*group))
			}
			var ss []*Stream
			frames := 0
			for range 400 {
				if s, err := Open(newRecorder(), request(t.Context(), Zstd), o); err == nil {
					ss = append(ss, s)
				}
				frames++
				src := table(400, frames)
				for j, s := range ss {
					writeFrame(t, s, gs[j%views], frames, src)
				}
				if st := b.Stats(); st.Reserved > st.Limit {
					t.Fatalf("booked past the limit: %+v", st)
				}
			}
			open[i] = len(ss)
			if least == 8 && gs[0].enc == nil {
				t.Error("no group")
			}
			for _, s := range ss {
				s.Close()
			}
			if st := b.Stats(); st.Reserved != 0 {
				t.Errorf("at the end: %+v", st)
			}
		}
		if open[0] < open[1] {
			t.Errorf("limit %d MiB: %d streams with groups, %d without", limit>>20, open[0], open[1])
		}
	}
}

// A stream takes only the parts that follow what its decoder has: not
// another group's, nor its own group's past one it missed.
func TestGroupOutOfStep(t *testing.T) {
	for _, c := range []struct {
		name  string
		n     int  // the frame it writes, after 1 to 3
		other bool // of another view
		takes bool
	}{{"the next frame", 4, false, true}, {"another view's", 4, true, false}, {"the one after the next", 5, false, false}, {"one it has", 3, false, false}} {
		a, b := share.New(Options{}, 2, 100), share.New(Options{}, 2, 100)
		s, rec := openTest(t, Options{})
		var on [3]*Stream // on a, a and s; on b, two
		for i := range on {
			on[i], _ = openTest(t, Options{})
		}
		var want bytes.Buffer
		for i := 1; i <= 5; i++ {
			writeFrame(t, on[0], a, i, table(5, i))
			writeFrame(t, on[1], b, i, table(5, i))
			writeFrame(t, on[2], b, i, table(5, i))
			if i <= 3 {
				if in := writeFrame(t, s, a, i, table(5, i)); in != (i > 1) {
					t.Fatalf("frame %d shared: %v", i, in)
				}
				want.Write(table(5, i))
			}
		}
		g := a
		if c.other {
			g = b
		}
		if in := writeFrame(t, s, g, c.n, table(5, c.n)); in != c.takes {
			t.Errorf("%s: shared %v", c.name, in)
		}
		want.Write(table(5, c.n))
		if plain(t, Zstd, rec.body.Bytes()) != want.String() {
			t.Errorf("%s: the body doesn't decode to its events", c.name)
		}
	}
}

// A group whose frames outgrow its window begins a zstd frame with a
// larger one.
func TestGroupOutgrowsItsWindow(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 800 << 10}) // room for a window of 2^17
	o := Options{Budget: b}
	g := share.New(o, 1, 100).(*group)
	s, _ := openTest(t, o)
	for i, rows := range []int{20, 20, 21, 1000, 1000} {
		if i == 2 {
			b.SetLimit(950 << 10) // and of 2^18, which it takes once it needs it
		}
		if in := writeFrame(t, s, g, i+1, table(rows, i)); in != (i > 0) {
			t.Fatalf("frame %d shared: %v", i, in)
		}
		if i == 0 {
			continue
		}
		if start := g.log[len(g.log)-1].start; start != (i == 1 || i == 3) || !g.tier.holds(g.frame) {
			t.Errorf("frame %d of %d bytes: begins a zstd frame %v, with %v", i, g.frame, start, g.tier)
		}
	}
}

// Streams that keep coming make a group begin a zstd frame ever more
// rarely, and one that waits still gets one within every frames.
func TestGroupRestarts(t *testing.T) {
	g := share.New(Options{}, 2, 100).(*group)
	a, _ := openTest(t, Options{})
	b, _ := openTest(t, Options{})
	starts, waits, longest := 0, 0, 0
	var late *Stream
	for i := 1; i <= 1000; i++ {
		src := table(5, i)
		writeFrame(t, a, g, i, src)
		writeFrame(t, b, g, i, src)
		if late == nil {
			late, _ = openTest(t, Options{})
			waits = 0
		}
		waits++
		if writeFrame(t, late, g, i, src) {
			late.Close()
			late, longest = nil, max(longest, waits)
		}
		if len(g.log) > 0 && g.log[len(g.log)-1].start {
			starts++
		}
	}
	if starts < 10 || starts > 18 || longest > 101 {
		t.Errorf("%d zstd frames in 1000 frames, a stream waited %d", starts, longest)
	}
}

// A shared write that fails breaks the stream, and an encoder that panics
// does so in one handler alone: the next stream goes on with another.
func TestGroupFailures(t *testing.T) {
	o := Options{Compress: make(chan struct{}, 1)}
	g := share.New(o, 1, 1).(*group)
	s, _ := openTest(t, o)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bad, err := Open(&failing{recorder: newRecorder(), after: 3}, request(ctx, Zstd), o)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	for i := 1; i <= 3; i++ {
		writeFrame(t, s, g, i, table(5, i))
		src := table(5, i)
		share.Offer(bad, g, uint64(i), src)
		if err := bad.Write(src); (err != nil) != (i == 3) {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	bad.Close()
	g.enc = &zstd.Encoder{} // unusable
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		writeFrame(t, s, g, 4, table(5, 4))
	}()
	if g.enc != nil || len(o.Compress) != 0 {
		t.Error("the group keeps the encoder that panicked, or its slot")
	}
	s.Close()
	s, rec := openTest(t, o)
	for i := 5; i < 8; i++ {
		writeFrame(t, s, g, i, table(5, i))
	}
	if !s.open || !strings.HasSuffix(plain(t, Zstd, rec.body.Bytes()), string(table(5, 7))) {
		t.Error("no group after the panic")
	}
}

// failing is a recorder whose writes fail after some.
type failing struct {
	*recorder
	after int
}

func (f *failing) Write(p []byte) (int, error) {
	if f.after--; f.after < 0 {
		return 0, io.ErrClosedPipe
	}
	return f.recorder.Write(p)
}

// Options.Compress bounds the group's encoder too.
func TestGroupCompressSlots(t *testing.T) {
	o := Options{Compress: make(chan struct{}, 1)}
	g := share.New(o, 1, 100)
	ctx, cancel := context.WithCancel(t.Context())
	s, err := Open(newRecorder(), request(ctx, Zstd), o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	writeFrame(t, s, g, 1, table(5, 1))
	writeFrame(t, s, g, 2, table(5, 2))
	o.Compress <- struct{}{}
	src := table(5, 3)
	share.Offer(s, g, 3, src)
	wrote := make(chan error)
	go func() { wrote <- s.Write(src) }()
	select {
	case err := <-wrote:
		t.Fatalf("a write without a slot: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	if err := <-wrote; err == nil {
		t.Error("a write after its request ended")
	}
}

// A stream that the server ends while it waits for a slot, for the group's
// part or a heartbeat, still ends its body, in step with the group or not.
func TestGroupEndsWhileItWaits(t *testing.T) {
	for _, joined := range []bool{false, true} {
		for _, beat := range []bool{false, true} {
			o := Options{Compress: make(chan struct{}, 1)}
			g := share.New(o, 1, 100)
			ctx, cancel := context.WithCancelCause(t.Context())
			rec := newRecorder()
			s, err := Open(rec, request(ctx, Zstd), o)
			if err != nil {
				t.Fatal(err)
			}
			n := 1
			if joined {
				n = 2
			}
			var want strings.Builder
			for i := 1; i <= n; i++ {
				writeFrame(t, s, g, i, table(5, i))
				want.Write(table(5, i))
			}
			o.Compress <- struct{}{}
			time.AfterFunc(20*time.Millisecond, func() { cancel(shutdown.ErrShutdown) })
			if beat {
				_, err = share.Beat(s, time.Nanosecond, func() []byte { return Comment("beat") })
			} else {
				src := table(5, n+1)
				share.Offer(s, g, uint64(n+1), src)
				err = s.Write(src)
			}
			if (err == nil) != (beat && !joined) {
				t.Fatalf("a write that waits as the server ends the stream: %v", err)
			}
			<-o.Compress
			<-ctx.Done()
			last := Reconnect("stream")
			if err := s.CloseWith(last); err != nil {
				t.Errorf("the end: %v", err)
			}
			want.Write(last)
			d, _ := zstd.NewReader(bytes.NewReader(rec.body.Bytes()), zstd.WithDecoderConcurrency(1))
			got, err := io.ReadAll(d)
			d.Close()
			if err != nil || string(got) != want.String() {
				t.Errorf("joined %v, heartbeat %v: the body ends with %v after %d of %d bytes", joined, beat, err, len(got), want.Len())
			}
		}
	}
}

// A stream in step whose own write waits for a slot when the server ends it
// ends its body too, although its new encoder has nothing to write.
func TestGroupEndsWhileItsOwnWriteWaits(t *testing.T) {
	o := Options{Compress: make(chan struct{}, 1)}
	g := share.New(o, 1, 100)
	ctx, cancel := context.WithCancelCause(t.Context())
	rec := newRecorder()
	s, err := Open(rec, request(ctx, Zstd), o)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		writeFrame(t, s, g, i, table(5, i))
	}
	if !s.open {
		t.Fatal("the stream doesn't share")
	}
	o.Compress <- struct{}{}
	time.AfterFunc(20*time.Millisecond, func() { cancel(shutdown.ErrShutdown) })
	if err := s.Write(Comment("own")); !errors.Is(err, shutdown.ErrShutdown) {
		t.Fatalf("a write that waits as the server ends the stream: %v", err)
	}
	<-o.Compress
	if err := s.Close(); err != nil {
		t.Errorf("the end: %v", err)
	}
	d, _ := zstd.NewReader(bytes.NewReader(rec.body.Bytes()), zstd.WithDecoderConcurrency(1))
	defer d.Close()
	got, err := io.ReadAll(d)
	if want := string(table(5, 1)) + string(table(5, 2)); err != nil || string(got) != want {
		t.Errorf("the body ends with %v after %d of %d bytes", err, len(got), len(want))
	}
}

// A stream that has yet to get a frame of the view sends no heartbeat past
// it: it leaves one out, then sends its own.
func TestGroupHeartbeatBehindAFrame(t *testing.T) {
	g := share.New(Options{}, 2, 100)
	a, _ := openTest(t, Options{})
	b, rec := openTest(t, Options{})
	for i := 1; i <= 2; i++ {
		writeFrame(t, a, g, i, table(5, i))
		writeFrame(t, b, g, i, table(5, i))
	}
	pings := 0
	beat := func() []byte { pings++; return Comment(fmt.Sprintf("beat %d", pings)) }
	ping := func(s *Stream, want bool) {
		t.Helper()
		if next, err := share.Beat(s, time.Nanosecond, beat); err != nil || (next > 0) != want {
			t.Fatalf("the group's heartbeat: %v %v", next, err)
		}
	}
	ping(a, true) // b gets it with frame 3
	writeFrame(t, a, g, 3, table(5, 3))
	if !writeFrame(t, b, g, 3, table(5, 3)) || !strings.Contains(plain(t, Zstd, rec.body.Bytes()), "beat 1") {
		t.Error("the heartbeat before a frame is lost")
	}
	writeFrame(t, a, g, 4, table(5, 4))
	ping(b, true)
	ping(b, false)
	if err := b.Ping(beat()); err != nil || b.open || pings != 2 {
		t.Errorf("its own heartbeat: %v, in the group's frame %v, %d made", err, b.open, pings)
	}
}

// A stream that writes something else of the frame's length sends that.
func TestGroupSendsWhatIsWritten(t *testing.T) {
	g := share.New(Options{}, 1, 100)
	s, rec := openTest(t, Options{})
	for i := 1; i <= 2; i++ {
		writeFrame(t, s, g, i, table(5, i))
	}
	src := table(5, 3)
	own := bytes.ToUpper(src)
	share.Offer(s, g, 3, src)
	if err := s.Write(own); err != nil {
		t.Fatal(err)
	}
	if s.open || !strings.HasSuffix(plain(t, Zstd, rec.body.Bytes()), string(own)) {
		t.Error("the stream sent the view's frame in place of its own")
	}
}

// A stream does not take up a zstd frame that a heartbeat follows, which
// may be older than its own last one.
func TestGroupHeartbeatOrder(t *testing.T) {
	g := share.New(Options{}, 1, 1)
	a, _ := openTest(t, Options{})
	s, rec := openTest(t, Options{})
	pings := 0
	beat := func() []byte { pings++; return Comment(fmt.Sprintf("beat %d", pings)) }
	writeFrame(t, a, g, 1, table(5, 1))
	writeFrame(t, s, g, 1, table(5, 1))
	writeFrame(t, a, g, 2, table(5, 2)) // begins a zstd frame
	if _, err := share.Beat(a, time.Hour, beat); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(beat()); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, s, g, 2, table(5, 2))
	if _, err := share.Beat(s, time.Hour, beat); err != nil {
		t.Fatal(err)
	}
	if out := plain(t, Zstd, rec.body.Bytes()); pings != 2 || !strings.Contains(out, "beat 2") || strings.Contains(out, "beat 1") {
		t.Errorf("after %d heartbeats the stream has %q", pings, beats.FindAllString(out, -1))
	}
}

// A client that leaves while it waits for a slot leaves the others in step.
func TestGroupOutlivesAWaitingLeaver(t *testing.T) {
	o := Options{Compress: make(chan struct{}, 1)}
	g := share.New(o, 1, 100)
	ctx, cancel := context.WithCancel(t.Context())
	var streams []*Stream
	stays, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	for _, c := range []context.Context{ctx, stays} {
		s, err := Open(newRecorder(), request(c, Zstd), o)
		if err != nil {
			t.Fatal(err)
		}
		streams = append(streams, s)
	}
	for i := 1; i <= 3; i++ {
		for _, s := range streams {
			writeFrame(t, s, g, i, table(5, i))
		}
	}
	if joined, _ := g.Streams(); joined != 2 {
		t.Fatalf("%d of 2 streams share", joined)
	}
	o.Compress <- struct{}{}
	time.AfterFunc(20*time.Millisecond, cancel)
	src := table(5, 4)
	share.Offer(streams[0], g, 4, src)
	if err := streams[0].Write(src); err == nil {
		t.Error("a write after its client left")
	}
	_ = streams[0].Close()
	<-o.Compress
	if joined, _ := g.Streams(); joined != 1 {
		t.Errorf("%d streams share, want the one that stayed", joined)
	}
	if !writeFrame(t, streams[1], g, 4, src) {
		t.Error("the stream that stayed no longer shares")
	}
}

// When the budget has no room for the group, a stream that gave its encoder
// up for it goes on alone, its own zstd frame ended.
func TestGroupWithoutRoom(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 64 << 20})
	o := Options{Budget: b}
	g := share.New(o, 1, 100)
	s, rec := openTest(t, o)
	want := ""
	for i := 1; i <= 3; i++ {
		if i == 2 {
			b.SetLimit(1) // the group's first frame finds no room
		}
		writeFrame(t, s, g, i, table(5, i))
		want += string(table(5, i))
	}
	if s.open {
		t.Error("shared without room")
	}
	if got := plain(t, Zstd, rec.body.Bytes()); got != want {
		t.Errorf("%d bytes of events, want %d", len(got), len(want))
	}
}

// After a quiet spell streams that come take the group up at once again.
func TestGroupForgetsRestarts(t *testing.T) {
	const every = 8
	g := share.New(Options{}, 1, every).(*group)
	a, _ := openTest(t, Options{})
	n := 0
	next := func(streams ...*Stream) {
		n++
		src := table(5, n)
		for _, s := range streams {
			writeFrame(t, s, g, n, src)
		}
	}
	come := func() (frames int) { // until a stream that comes now shares
		s, _ := openTest(t, Options{})
		defer s.Close()
		for !s.open {
			next(a, s)
			frames++
		}
		return frames
	}
	for range 10 {
		come()
	}
	if busy := come(); busy < every-1 {
		t.Fatalf("a stream among many waited %d frames", busy)
	}
	for range 2 * every {
		next(a)
	}
	if first, second := come(), come(); first > 2 || second > 2 {
		t.Errorf("after a quiet spell two streams waited %d and %d frames", first, second)
	}
}

// A stream that gets only some of the view's frames doesn't wait for the
// group, and one behind with an older frame doesn't break it.
func TestGroupSlowStream(t *testing.T) {
	g := share.New(Options{}, 1, 1).(*group)
	fast, _ := openTest(t, Options{})
	slow, _ := openTest(t, Options{})
	behind, _ := openTest(t, Options{})
	var srcs [12][]byte
	for i := 1; i < len(srcs); i++ {
		srcs[i] = table(5, i)
		writeFrame(t, fast, g, i, srcs[i])
		if i%2 == 0 {
			writeFrame(t, slow, g, i, srcs[i])
			if _, waiting := g.Streams(); waiting > 0 && i > 2 {
				t.Errorf("frame %d: a stream that gets every second frame waits for the group", i)
			}
		}
	}
	slow.Close()
	writeFrame(t, behind, g, 5, srcs[5]) // it now waits
	writeFrame(t, behind, g, 6, srcs[6])
	if src := table(5, 12); !writeFrame(t, fast, g, 12, src) || g.last != 12 || g.log[len(g.log)-1].n != 12 {
		t.Error("an older frame broke the group")
	}
	for i, p := range g.log[1:] {
		if p.n > 0 && p.n < g.log[i].n {
			t.Errorf("the group made frame %d after %d", p.n, g.log[i].n)
		}
	}
}

// Hibernate ends the zstd frame a stream shares, so that what the client
// has is whole while the stream rests.
func TestGroupHibernateEndsTheFrame(t *testing.T) {
	g := share.New(Options{}, 1, 100)
	s, rec := openTest(t, Options{})
	for i := 1; i <= 3; i++ {
		writeFrame(t, s, g, i, table(5, i))
	}
	if !s.open {
		t.Fatal("the stream doesn't share")
	}
	if err := s.Hibernate(); err != nil {
		t.Fatal(err)
	}
	d, _ := zstd.NewReader(bytes.NewReader(rec.body.Bytes()), zstd.WithDecoderConcurrency(1))
	defer d.Close()
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Errorf("the body of a stream at rest: %v", err)
	}
}

// A group in a full budget, whose frame outgrows its window, keeps that
// window: a smaller one, or an encoder for each stream, would cost more.
func TestGroupKeepsItsWindowInAFullBudget(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 1000 << 10})
	o := Options{Budget: b}
	g := share.New(o, 1, 2).(*group)
	s, _ := openTest(t, o)
	writeFrame(t, s, g, 1, large)
	if !writeFrame(t, s, g, 2, large) || g.tier.window != 18 {
		t.Fatalf("the group holds %v", g.tier)
	}
	writeFrame(t, s, g, 3, huge) // needs 2^19
	if g.tier.window != 18 {
		t.Errorf("after a frame that needs more: %v", g.tier)
	}
	late, _ := openTest(t, o)
	for i := 4; i < 9; i++ { // late asks for a new start
		writeFrame(t, s, g, i, large)
		writeFrame(t, late, g, i, large)
	}
	if g.tier.window != 18 || !late.open {
		t.Errorf("after a new start: %v, the late stream shares: %v", g.tier, late.open)
	}
	b.Hold(500 << 10)
	writeFrame(t, s, g, 9, large)
	if g.tier.window != 18 || !s.open {
		t.Errorf("past the limit: %v, shared: %v", g.tier, s.open)
	}
	b.Hold(-500 << 10)
}

// A group whose window is below its frame takes a larger one once room
// frees up.
func TestGroupGrowsWhenRoomFreesUp(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 3 << 20})
	o := Options{Budget: b}
	g := share.New(o, 1, 100).(*group)
	s, _ := openTest(t, o)
	const taken = 2300 << 10
	b.Hold(taken)
	for i := 1; i < 5; i++ {
		writeFrame(t, s, g, i, large)
	}
	if g.enc == nil || g.tier.holds(len(large)) {
		t.Fatalf("no room, yet the group holds %v", g.tier)
	}
	b.Hold(-taken)
	writeFrame(t, s, g, 5, large)
	if !g.tier.holds(len(large)) {
		t.Errorf("after room freed up: %v", g.tier)
	}
}

// One frame that no window holds leaves the group and its streams the
// windows their other frames need.
func TestGroupForgetsAFrameNoWindowHolds(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 64 << 20})
	o := Options{Budget: b}
	g := share.New(o, 1, 2).(*group)
	s, _ := openTest(t, o)
	writeFrame(t, s, g, 1, large)
	writeFrame(t, s, g, 2, large)
	if giant := table(6000, 0); !writeFrame(t, s, g, 3, giant) || len(giant) < 1<<20 {
		t.Fatalf("a frame of %d bytes was not shared", len(giant))
	}
	late, _ := openTest(t, o)
	for i := 4; i < 9; i++ {
		writeFrame(t, s, g, i, large)
		writeFrame(t, late, g, i, large)
	}
	if !g.tier.holds(len(large)) || s.frame != len(large) {
		t.Errorf("afterwards the group holds %v, and its stream's largest frame is %d", g.tier, s.frame)
	}
}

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
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/zweiundeins/lith/internal/share"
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

// beats matches the heartbeats in a decoded stream: the comments and the
// numbered ones of groupModel.
var beats = regexp.MustCompile(`: ?(beat \d+)?\n\n`)

// modelStream is a stream of groupModel and what an unshared stream would
// have delivered.
type modelStream struct {
	s       *Stream
	rec     *recorder
	cancel  context.CancelFunc
	id      int
	want    strings.Builder
	src     []byte       // a frame of the view it has yet to write
	pending *share.Frame // with src: the frame compressed; alone: a heartbeat
	coding  string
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
	g := share.New(o)
	var streams []*modelStream
	var version, ping, ids, checks int
	closing := false // check every body
	check := func(m *modelStream) {
		t.Helper()
		if checks++; m.coding == Brotli || checks%16 != 0 && !closing {
			return // brotli's last bytes come with Close
		}
		got := beats.ReplaceAllString(plain(t, m.s.Encoding(), m.rec.body.Bytes()), "")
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
		src, f := m.src, m.pending
		m.src, m.pending = nil, nil
		if src == nil {
			if f != nil {
				_, err := share.Beat(m.s, f)
				ok(err)
				check(m)
			}
			return
		}
		share.Offer(m.s, src, f)
		switch next(24) {
		case 0: // tailored: the frame and more
			extra := Comment(fmt.Sprintf("private %d %d", m.id, version))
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
		if _, in := share.Wrote(m.s); in {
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
			src := table(rows, version)
			f := g.Compress(next(8) == 0, src)
			for _, m := range streams {
				m.src, m.pending = src, f
				if next(6) > 0 {
					take(m)
				}
			}
		case op == 8: // a heartbeat of the group
			ping++
			f := g.Compress(false, nil, Comment(fmt.Sprintf("beat %d", ping)))
			for _, m := range streams {
				if m.s.group == g || m.src != nil && m.pending != nil {
					m.pending = f
				}
				if next(3) > 0 {
					take(m)
				}
			}
		case op == 15 && next(4) == 0:
			g.Close()
			if next(2) == 0 {
				g = share.New(o)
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
				in := m.s.group
				ok(m.s.Ping(silence))
				if m.s.group != in {
					t.Fatal("a heartbeat took the stream out of its group")
				}
				check(m)
			case 12:
				ok(m.s.Ping(Comment("beat 0")))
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
	g.Close()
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

// A group's bytes hold the view's frames and heartbeats alone: what its
// streams write besides never enters them, compressed or as history.
func TestGroupHoldsNothingPrivate(t *testing.T) {
	g := share.New(Options{})
	defer g.Close()
	const secret = "token-5f1d9c0b7a"
	s, rec := openTest(t, Options{})
	pure := new(bytes.Buffer) // a decoder that gets the group's parts alone
	var want strings.Builder
	for i := range 40 {
		src := table(20, i)
		f := g.Compress(i%10 == 0, src)
		p := f.Run[len(f.Run)-1]
		if p.Start && i > 0 {
			pure.Write(endFrame)
		}
		pure.Write(p.Bytes)
		want.Write(src)
		share.Offer(s, src, f)
		if err := s.Write(src); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if err := s.Write(PatchSignals([]byte(`{"secret":"`+secret+`"}`), false)); err != nil {
				t.Fatal(err)
			}
		}
		if bytes.Contains(p.Bytes, []byte(secret[:8])) {
			t.Fatal("the group's bytes hold a stream's own event")
		}
	}
	if got := plain(t, Zstd, pure.Bytes()); got != want.String() {
		t.Fatal("the group's parts alone don't decode to the view's frames")
	}
	if n := strings.Count(plain(t, Zstd, rec.body.Bytes()), secret); n != 14 {
		t.Fatalf("the stream delivered %d of its 14 own events", n)
	}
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

// A budget books a group's encoder once, and its streams' encoders not at
// all, also when it had no room for theirs.
func TestGroupBudget(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 2 << 20})
	o := Options{Budget: b}
	var ss []*Stream
	for range 10 {
		s, _ := openTest(t, o)
		if err := s.Write(frame(0)); err != nil {
			t.Fatal(err)
		}
		ss = append(ss, s)
	}
	g := share.New(o).(*group)
	take := func(i int, start bool) {
		src := frame(i)
		f := g.Compress(start, src)
		for _, s := range ss {
			share.Offer(s, src, f)
			if err := s.Write(src); err != nil {
				t.Fatal(err)
			}
			if _, in := share.Wrote(s); !in {
				t.Fatal("a stream did not join")
			}
		}
	}
	take(1, true)
	st := b.Stats()
	if st.Frames != g.tier.heap || g.tier.heap == 0 || st.Streams["zstd asleep"] != len(ss) {
		t.Fatalf("the budget with a group of %d: %+v, the group holds %v", len(ss), st, g.tier)
	}
	// With the streams' encoders given back, the group's next zstd frame
	// takes a larger window.
	first := g.tier
	take(2, true)
	if g.tier.heap <= first.heap || g.tier.window <= first.window && first.window < 19 {
		t.Errorf("the group kept %v with %d bytes free", g.tier, st.Limit-st.Reserved)
	}
	if st := b.Stats(); st.Reserved > st.Limit || st.Frames != g.tier.heap {
		t.Errorf("the budget books %+v for a group of %v", st, g.tier)
	}
	g.Close()
	g.Close()
	if st := b.Stats(); st.Frames != 0 || st.Reserved != int64(len(ss))*streamHeap {
		t.Errorf("the budget after the group closed: %+v", st)
	}
}

// A stream takes only the parts that follow what its decoder has: not
// another group's, nor its own group's past one it missed, nor ones that
// hold another frame than the one it writes.
func TestGroupOutOfStep(t *testing.T) {
	a, b := share.New(Options{}), share.New(Options{})
	defer a.Close()
	defer b.Close()
	var fa, fb []*share.Frame
	var src [][]byte
	for i := range 5 {
		e := table(5, i)
		src = append(src, e)
		fa, fb = append(fa, a.Compress(false, e)), append(fb, b.Compress(false, e))
	}
	for name, c := range map[string]struct {
		src   []byte
		f     *share.Frame
		takes bool
	}{
		"the next frame":         {src[2], fa[2], true},
		"another group's":        {src[2], fb[2], false},
		"the one after the next": {src[3], fa[3], false},
		"one it has":             {src[1], fa[1], false},
		"another frame's bytes":  {src[3], fa[2], false},
	} {
		s, rec := openTest(t, Options{})
		var want bytes.Buffer
		for i := range 2 {
			share.Offer(s, src[i], fa[i])
			s.Write(src[i])
			want.Write(src[i])
		}
		share.Offer(s, c.src, c.f)
		if err := s.Write(c.src); err != nil {
			t.Fatal(err)
		}
		want.Write(c.src)
		if _, in := share.Wrote(s); in != c.takes {
			t.Errorf("%s: shared %v", name, in)
		}
		if plain(t, Zstd, rec.body.Bytes()) != want.String() {
			t.Errorf("%s: the body doesn't decode to its events", name)
		}
	}
}

// A group whose frames outgrow its window begins a zstd frame with a
// larger one.
func TestGroupOutgrowsItsWindow(t *testing.T) {
	b := NewBudget(BudgetOptions{Limit: 700 << 10}) // no room for more than a frame needs
	g := share.New(Options{Budget: b}).(*group)
	defer g.Close()
	for i, rows := range []int{20, 21, 1000, 1000} {
		f := g.Compress(false, table(rows, i))
		if start := f.Run[len(f.Run)-1].Start; start != (i == 0 || i == 2) || !g.tier.holds(g.frame) {
			t.Errorf("frame %d of %d bytes: begins a zstd frame %v, with %v", i, g.frame, start, g.tier)
		}
	}
}

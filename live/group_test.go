package live

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/zweiundeins/lith/sse"
)

// boardOf is a view of rows rows, on the topic key, that shows version.
func boardOf(key string, rows int, version *atomic.Int64) View {
	return text(key, []string{key}, func(context.Context, *sql.Tx) (string, error) {
		n := version.Load()
		var b strings.Builder
		for r := range rows {
			v := int64(r)
			if v == n%int64(rows) {
				v += n
			}
			fmt.Fprintf(&b, `<i id="%s-%d">row %d has %d</i>`, key, r, r, v)
		}
		fmt.Fprintf(&b, "<b>%d</b>", n)
		return b.String(), nil
	})
}

// inGroup is how many streams share the encoder of the view key.
func (h *Hub) inGroup(key string) int {
	h.mu.Lock()
	v := h.views[key]
	h.mu.Unlock()
	if v == nil {
		return 0
	}
	n, _ := v.group.Streams()
	return n
}

// whole decodes a body that must end cleanly.
func whole(coding string, b []byte) (string, error) {
	var r io.Reader = bytes.NewReader(b)
	switch coding {
	case sse.Zstd:
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return "", err
		}
		defer d.Close()
		r = d
	case sse.Brotli:
		r = brotli.NewReader(r)
	}
	out, err := io.ReadAll(r)
	return string(out), err
}

// Tabs that watch a shared view beside one of their own, as in lith's
// template, are in the shared view's group while only that view changes,
// and get what tabs without a group get, byte for byte: their own view's
// frames and their notices included. The group's encoder is the only one,
// and goes with the group.
func TestGroupMatchesUnshared(t *testing.T) {
	const tabs = 12
	run := func(min int) (bodies [tabs]string, wire int) {
		b := sse.NewBudget(sse.BudgetOptions{Limit: 256 << 20})
		h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour, SSE: sse.Options{Budget: b}})
		h.shareMin = min
		var board atomic.Int64
		var own [tabs]atomic.Int64
		var cs [tabs]*client
		sent := int64(0)
		sync := func(n int) {
			t.Helper()
			sent += int64(n)
			waitFor(t, "the frames", func() bool { return h.Stats().FramesSent == sent })
			time.Sleep(2 * time.Millisecond) // the pumps are done with the writes
		}
		ack := func(string, int64) []byte { return sse.Comment("ack") }
		for i := range cs {
			id := "tab" + strconv.Itoa(i)
			cs[i] = serve(h, Spec{ID: id, Views: []View{boardOf("board", 200, &board), boardOf(id, 3, &own[i])}, Ack: ack}, sse.Zstd)
			sync(2)
		}
		change := func() {
			board.Add(1)
			h.Changed([]string{"board"})
			sync(tabs)
		}
		for range 5 {
			change()
		}
		if min == 1 {
			if n := h.inGroup("board"); n != tabs {
				t.Errorf("%d of %d tabs are in the group", n, tabs)
			}
			if st := b.Stats(); st.Streams["zstd asleep"] != tabs || st.Frames < 1<<20 {
				t.Errorf("the budget with a group: %+v", st)
			}
		}
		for i := range 3 { // a tab's own view, a notice
			own[i].Add(1)
			h.Changed([]string{"tab" + strconv.Itoa(i)})
			sync(1)
			h.Notify("tab"+strconv.Itoa(i+3), "note", sse.PatchSignals([]byte(`{"note":`+strconv.Itoa(i)+`}`), false))
			time.Sleep(5 * time.Millisecond)
			change()
		}
		if n := h.inGroup("board"); min == 1 && n != tabs-6 {
			t.Errorf("%d of %d tabs are in the group after 6 wrote something else", n, tabs)
		}
		for range 2*h.shareEvery + 10 {
			change()
		}
		if n := h.inGroup("board"); min == 1 && n != tabs {
			t.Errorf("%d of %d tabs are in the group again", n, tabs)
		}
		h.stop()
		for i, c := range cs {
			c.returned(t)
			out, err := whole(sse.Zstd, c.bytes())
			if err != nil {
				t.Fatalf("tab %d: %v", i, err)
			}
			bodies[i] = out
			wire += len(c.bytes())
		}
		if st := b.Stats(); st.Reserved != 0 {
			t.Errorf("the budget at the end: %+v", st)
		}
		return bodies, wire
	}
	shared, sharedWire := run(1)
	alone, aloneWire := run(math.MaxInt)
	for i := range shared {
		if shared[i] != alone[i] {
			t.Errorf("tab %d got %d bytes of events, %d without a group", i, len(shared[i]), len(alone[i]))
		}
	}
	t.Logf("%d KB on the wire, %d KB without groups", sharedWire>>10, aloneWire>>10)
}

// groupBeats matches the heartbeats of both kinds.
var groupBeats = regexp.MustCompile(`(?m)^: ?\n\n|^event: datastar-patch-signals\ndata: signals \{"_ping":(\d+)\}\n\n`)

// told is what a stream's WriteTick was given to write: what a stream
// without a group delivers.
type told struct {
	mu   sync.Mutex
	want strings.Builder
}

// Streams of every kind on one hub, which come and go, stall, get notices,
// hibernate, are replaced by their ID and end with the hub, each deliver
// exactly the events they were given, whole and in order, and nothing of
// another stream.
func TestGroupStorm(t *testing.T) {
	rounds, seeds := 250, 4
	if s := os.Getenv("LITH_GROUP_STORM"); s != "" { // seeds
		seeds, _ = strconv.Atoi(s)
	}
	base := uint64(time.Now().UnixNano())
	for i := range seeds {
		seed := base + uint64(i)
		groupStorm(t, seed, rounds)
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	}
}

func groupStorm(t *testing.T, seed uint64, rounds int) {
	r := rand.New(rand.NewPCG(seed, 0))
	pick := func(p float64) bool { return r.Float64() < p }
	o := Options{Tick: time.Millisecond, MaxStreamsPerClient: -1, Heartbeat: time.Duration(3+r.IntN(30)) * time.Millisecond,
		Stopping: func(s Spec) [][]byte { return [][]byte{sse.Comment("bye " + s.ID)} }}
	if pick(0.6) {
		o.HeartbeatSignal = "_ping"
	}
	if pick(0.4) {
		o.Hibernate = 5 * time.Millisecond
	}
	limit := []int64{-1, 4 << 20, 64 << 20}[r.IntN(3)]
	o.SSE = sse.Options{Budget: sse.NewBudget(sse.BudgetOptions{Limit: limit, Refuse: limit == 64<<20 && pick(0.5)}),
		ZstdWindow: 15 + r.IntN(6), ZstdLowMemory: pick(0.5), WriteTimeout: 200 * time.Millisecond}
	if pick(0.6) { // one slot for both views' groups
		o.SSE.Compress = make(chan struct{}, 1)
	}
	h := New(o)
	h.shareMin, h.shareEvery = 1+r.IntN(4), 1+r.IntN(20)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- h.Run(ctx) }()

	type tab struct {
		c      *client
		id     string
		coding string
		told   *told
		ends   bool // the hub ended it, or it ended by itself: its body is whole
	}
	var versions [2]atomic.Int64
	rows := []int{2, 60, 1200}[r.IntN(3)]
	var own atomic.Int64
	var open, ended []*tab
	opens := 0
	join := func(id string) {
		opens++
		if id == "" {
			id = "tab" + strconv.Itoa(opens)
		}
		tb := &tab{id: id, coding: []string{sse.Zstd, sse.Zstd, sse.Zstd, sse.Zstd, sse.Brotli, ""}[r.IntN(6)], told: &told{}}
		spec := Spec{ID: id, Views: []View{boardOf("a", rows, &versions[0])}, Slow: pick(0.1), Reconnect: "stream"}
		if pick(0.3) {
			spec.Views[0] = boardOf("b", rows, &versions[1])
		} else if pick(0.3) {
			spec.Views = append(spec.Views, boardOf("b", rows, &versions[1]))
		}
		if pick(0.5) {
			spec.Views = append(spec.Views, text("own:"+id, []string{"own:" + id}, func(context.Context, *sql.Tx) (string, error) {
				return fmt.Sprintf("secret-%s-%d", id, own.Load()), nil
			}))
		}
		if pick(0.3) {
			spec.Ack = func(token string, n int64) []byte { return sse.Comment(fmt.Sprintf("ack secret-%s-%s", id, token)) }
		}
		tailors := pick(0.2)
		var all [][]byte
		write := func(st *sse.Stream, evs ...[]byte) error {
			err := st.Write(evs...)
			if err == nil {
				tb.told.mu.Lock()
				for _, e := range evs {
					tb.told.want.Write(e)
				}
				tb.told.mu.Unlock()
			}
			return err
		}
		if pick(0.5) {
			spec.WriteTick = func(st *sse.Stream, frames []Frame) error {
				all = all[:0]
				for _, f := range frames {
					all = append(all, f.Value.([]byte))
				}
				if tailors && len(all[0])%3 == 0 {
					all = append(all, sse.Comment("tailored for secret-"+id+"-0"))
				}
				return write(st, all...)
			}
		} else {
			spec.Write = func(st *sse.Stream, _ string, f any) error { return write(st, f.([]byte)) }
		}
		tb.c = serve(h, spec, tb.coding)
		open = append(open, tb)
	}
	check := func(tb *tab) {
		t.Helper()
		body := tb.c.bytes()
		if tb.c.status() != 0 {
			return // refused
		}
		coding := tb.c.header.Get("Content-Encoding")
		got, err := whole(coding, body)
		if err != nil && (tb.ends || !errors.Is(err, io.ErrUnexpectedEOF)) {
			t.Errorf("%s (%s): %v after %d bytes of events", tb.id, coding, err, len(got))
			return
		}
		last := int64(0)
		for _, m := range groupBeats.FindAllStringSubmatch(got, -1) {
			if m[1] == "" {
				continue
			}
			n, _ := strconv.ParseInt(m[1], 10, 64)
			if n <= last {
				t.Errorf("%s: heartbeat %d after %d", tb.id, n, last)
			}
			last = n
		}
		for s := range strings.SplitSeq(got, "secret-") {
			if s != got && strings.HasPrefix(s, "tab") && !strings.HasPrefix(s, tb.id+"-") {
				t.Errorf("%s got an event of another stream: %.40q", tb.id, s)
			}
		}
		strip := func(s string) string { return groupBeats.ReplaceAllString(s, "") }
		have, want := strip(got), strip(tb.told.want.String())
		if tb.ends {
			// A write cut short at the end may be out although it failed.
			have, _ = strings.CutSuffix(have, string(sse.Reconnect("stream")))
		}
		if !strings.HasPrefix(have, want) && !strings.HasPrefix(want, have) || len(have) < len(want) && tb.ends {
			t.Errorf("%s (%s): %d bytes of events, want %d", tb.id, coding, len(have), len(want))
		}
	}
	drop := func(i int) {
		tb := open[i]
		open = slices.Delete(open, i, i+1)
		ended = append(ended, tb)
	}
	for range 6 {
		join("")
	}
	peak := 0
	for range rounds {
		switch n := r.IntN(100); {
		case n < 40:
			versions[0].Add(1)
			h.Changed([]string{"a"})
		case n < 60:
			versions[1].Add(1)
			h.Changed([]string{"b"})
		case n < 66 && len(open) < 20:
			join("")
		case len(open) == 0:
		case n < 70:
			i := r.IntN(len(open))
			open[i].c.cancel()
			<-open[i].c.done
			drop(i)
		case n < 74: // the tab opens again before its stream has ended
			i := r.IntN(len(open))
			old := open[i]
			join(old.id)
			select {
			case <-old.c.done:
			case <-open[len(open)-1].c.done: // its request came first
				old = open[len(open)-1]
			case <-time.After(5 * time.Second):
				t.Error("a stream outlives the one that replaced it")
			}
			old.ends = !old.c.isStalled()
			drop(slices.Index(open, old))
		case n < 80:
			own.Add(1)
			h.Changed([]string{"own:" + open[r.IntN(len(open))].id})
		case n < 86:
			id := open[r.IntN(len(open))].id
			h.Notify(id, "k", sse.Comment("notice secret-"+id+"-"))
		case n < 88:
			h.Pace(open[r.IntN(len(open))].id, r.IntN(3))
		case n < 92:
			open[r.IntN(len(open))].c.stall()
		case n < 97:
			for _, tb := range open {
				tb.c.resume()
			}
		case n < 98:
			id := open[r.IntN(len(open))].id
			if !h.Unwatch(id, "a") {
				h.Watch(id, boardOf("a", rows, &versions[0]))
			}
		default:
			h.Budget().SetLimit(int64(2+r.IntN(60)) << 20)
		}
		time.Sleep(time.Duration(r.IntN(2500)) * time.Microsecond)
		peak = max(peak, h.inGroup("a"))
	}
	for _, tb := range open {
		tb.c.resume()
	}
	cancel()
	if err := <-ran; err != nil {
		t.Error(err)
	}
	for _, tb := range open {
		<-tb.c.done
		tb.ends = !tb.c.broke()
		ended = append(ended, tb)
	}
	for _, tb := range ended {
		tb.ends = tb.ends && !tb.c.broke()
		check(tb)
	}
	if st := h.Budget().Stats(); st.Reserved != 0 {
		t.Errorf("the budget at the end: %+v", st)
	}
	t.Logf("seed %d: %d streams, at most %d in the group, %+v", seed, len(ended), peak, h.Stats().FramesSent)
}

func (c *client) resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stalled = false
	select {
	case <-c.blocked:
		c.blocked = make(chan struct{})
	default:
	}
}

func (c *client) isStalled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stalled
}

// broke reports whether a write of the client's failed.
func (c *client) broke() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

// With a heartbeat signal, a group's heartbeats reach its streams without
// taking them out of it, whether or not the view changes, and never much
// later than Options.Heartbeat apart.
func TestGroupHeartbeatSignal(t *testing.T) {
	const every = 40 * time.Millisecond
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: every, HeartbeatSignal: "_ping"})
	h.shareMin = 2
	var version atomic.Int64
	var cs []*client
	for range 4 {
		cs = append(cs, serve(h, Spec{Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
	}
	waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == 4 })
	change := func() {
		version.Add(1)
		h.Changed([]string{"a"})
	}
	// A stream that comes to a frame only after the group's next heartbeat
	// joins with a later frame.
	waitFor(t, "the group", func() bool {
		if h.inGroup("a") == 4 {
			return true
		}
		change()
		time.Sleep(every / 4)
		return false
	})
	pings := func(c *client) int {
		return len(groupBeats.FindAllString(string(unzstd(t, c.bytes())), -1))
	}
	before, from := pings(cs[0]), time.Now()
	for i := range 40 {
		if i > 20 { // first a quiet view, then a busy one
			change()
		}
		time.Sleep(every / 4)
	}
	if n := h.inGroup("a"); n != 4 {
		t.Errorf("%d of 4 streams are in the group after its heartbeats", n)
	}
	for _, c := range cs {
		// A busy machine sleeps longer than asked: count against the time
		// that passed.
		n := pings(c) - before
		if beats := int(time.Since(from) / every); n < beats/2 || n > beats+2 {
			t.Errorf("%d heartbeats in %d times Options.Heartbeat", n, beats)
		}
	}
}

// A comment heartbeat keeps a quiet stream open and in its group.
func TestGroupHeartbeatComment(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: 5 * time.Millisecond})
	h.shareMin = 1
	var version atomic.Int64
	c := serve(h, Spec{Views: []View{boardOf("a", 50, &version)}}, sse.Zstd)
	waitFor(t, "the first frame", func() bool { return h.Stats().FramesSent == 1 })
	version.Add(1)
	h.Changed([]string{"a"})
	waitFor(t, "the group", func() bool { return h.inGroup("a") == 1 })
	n := len(c.bytes())
	waitFor(t, "heartbeats", func() bool { return len(c.bytes()) >= n+9 })
	if h.inGroup("a") != 1 {
		t.Error("a heartbeat took the stream out of its group")
	}
	version.Add(1)
	h.Changed([]string{"a"})
	waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == 3 })
}

// A stream that no longer watches the view leaves its group, and gets
// nothing of the view.
func TestGroupUnwatch(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: 10 * time.Millisecond, HeartbeatSignal: "_ping"})
	h.shareMin = 2
	var version atomic.Int64
	var cs []*client
	for i := range 2 {
		cs = append(cs, serve(h, Spec{ID: strconv.Itoa(i), Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
	}
	waitFor(t, "the first frame", func() bool { return h.Stats().FramesSent == 2 })
	change := func() {
		version.Add(1)
		h.Changed([]string{"a"})
	}
	change()
	waitFor(t, "the group", func() bool { return h.inGroup("a") == 2 })
	h.Unwatch("0", "a")
	change()
	waitFor(t, "the group without it", func() bool { return h.inGroup("a") == 1 })
	h.stop()
	for i, c := range cs {
		c.returned(t)
		out, err := whole(sse.Zstd, c.bytes())
		if n := strings.Count(out, `id="a"`); err != nil || n != 2+i {
			t.Errorf("stream %d got %d frames of the view, want %d: %v", i, n, 2+i, err)
		}
	}
}

// A stream that shares, and one that waits to, leave the group by their next
// heartbeat after Unwatch, and are never silent for longer than Heartbeat.
func TestGroupUnwatchLeavesByTheNextHeartbeat(t *testing.T) {
	const every = 20 * time.Second
	for _, joined := range []bool{true, false} {
		t.Run(fmt.Sprintf("joined %v", joined), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := start(t, Options{Tick: time.Millisecond, Heartbeat: every})
				h.shareMin = 2
				var version atomic.Int64
				var cs []*client
				join := func() {
					cs = append(cs, serve(h, Spec{ID: strconv.Itoa(len(cs)), Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
					time.Sleep(time.Second)
				}
				change := func() {
					version.Add(1)
					h.Changed([]string{"a"})
					time.Sleep(time.Second)
				}
				join()
				join()
				join()
				change()
				if !joined {
					join()
				}
				h.mu.Lock()
				g := h.views["a"].group
				h.mu.Unlock()
				in, waiting := g.Streams()
				if joined && in != 3 || !joined && waiting != 1 {
					t.Fatalf("%d streams share, %d wait", in, waiting)
				}
				c := cs[len(cs)-1]
				h.Unwatch(strconv.Itoa(len(cs)-1), "a")
				if joined {
					change()
				}
				n, last := len(c.bytes()), time.Now()
				var longest time.Duration
				for range 60 {
					time.Sleep(time.Second)
					if m := len(c.bytes()); m != n {
						n, last = m, time.Now()
					}
					longest = max(longest, time.Since(last))
				}
				if longest > every {
					t.Errorf("the stream was silent for %v", longest)
				}
				if in, waiting := g.Streams(); in > 3 || joined && in != 2 || waiting != 0 {
					t.Errorf("%d streams share and %d wait after it stopped watching", in, waiting)
				}
				for _, c := range cs {
					c.leave(t)
				}
			})
		})
	}
}

// With Options.Hibernate, a view that rests holds no encoder, and its next
// frame brings its streams together again.
func TestGroupHibernates(t *testing.T) {
	for _, signal := range []string{"", "_ping"} {
		b := sse.NewBudget(sse.BudgetOptions{Limit: 64 << 20})
		h := start(t, Options{Tick: time.Millisecond, Heartbeat: 30 * time.Millisecond, HeartbeatSignal: signal,
			Hibernate: 100 * time.Millisecond, HibernateFirst: 5 * time.Millisecond, SSE: sse.Options{Budget: b}})
		h.shareMin = 4
		var version atomic.Int64
		var cs []*client
		for range 5 {
			cs = append(cs, serve(h, Spec{Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
		}
		sent := int64(5)
		waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == sent })
		change := func() {
			t.Helper()
			version.Add(1)
			sent += 5
			h.Changed([]string{"a"})
			waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == sent })
		}
		// On a busy machine the view may rest again before the last of the
		// streams has joined: then the next frame brings them together.
		group := func() {
			t.Helper()
			for deadline := time.Now().Add(5 * time.Second); ; {
				change()
				if h.inGroup("a") == 5 {
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("timed out waiting for the group")
				}
			}
		}
		group()
		for range 3 {
			waitFor(t, "the group's rest", func() bool { return h.inGroup("a") == 0 })
			if st := b.Stats(); st.Streams["zstd asleep"] != 5 || st.Frames > 64<<10 {
				t.Errorf("the budget while the view rests: %+v", st)
			}
			time.Sleep(50 * time.Millisecond) // heartbeats
			group()
		}
		h.stop()
		for _, c := range cs {
			c.returned(t)
			out, err := whole(sse.Zstd, c.bytes())
			if n := strings.Count(out, `id="a"`); err != nil || int64(n) != sent/5 {
				t.Errorf("a stream got %d of %d frames: %v", n, sent/5, err)
			}
		}
	}
}

// Streams that no zstd encoder serves neither make a group nor count
// towards one.
func TestGroupIsZstdOnly(t *testing.T) {
	for _, coding := range []string{sse.Brotli, sse.Gzip, ""} {
		b := sse.NewBudget(sse.BudgetOptions{Limit: 256 << 20})
		h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour, SSE: sse.Options{Budget: b}})
		var version atomic.Int64
		v := boardOf("a", 50, &version)
		for i := range 15 {
			if i < 7 {
				serve(h, Spec{Views: []View{v}}, sse.Zstd)
			} else {
				serve(h, Spec{Views: []View{v}}, coding)
			}
		}
		sent := int64(15)
		waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == sent })
		for range 5 {
			version.Add(1)
			h.Changed([]string{"a"})
			sent += 15
			waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == sent })
		}
		h.mu.Lock()
		g := h.views["a"].group
		h.mu.Unlock()
		if joined, waiting := g.Streams(); joined != 0 || waiting != 7 {
			t.Errorf("%q: %d streams share an encoder and %d wait, want 7 that wait", coding, joined, waiting)
		}
	}
}

// A client that opens streams over and over costs the others few frames
// without history.
func TestGroupChurn(t *testing.T) {
	const frames = 200
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour, MaxStreamsPerClient: 16})
	var version atomic.Int64
	r := rand.New(rand.NewPCG(1, 1))
	words := make([]string, 3000)
	for i := range words {
		words[i] = fmt.Sprintf("%x", r.Uint64())
	}
	body := strings.Join(words, " ")
	v := text("a", []string{"a"}, func(context.Context, *sql.Tx) (string, error) {
		return body + fmt.Sprint(version.Load()), nil
	})
	var others, mine []*client
	for range 12 {
		others = append(others, serve(h, Spec{Views: []View{v}}, sse.Zstd))
	}
	sent := int64(12)
	settle := func() {
		waitFor(t, "the frames", func() bool { return h.Stats().FramesSent == sent })
		time.Sleep(time.Millisecond)
	}
	settle()
	before := len(others[0].bytes())
	for range frames {
		for _, c := range mine {
			c.leave(t)
		}
		mine = mine[:0]
		for range 14 {
			mine = append(mine, serve(h, Spec{Client: "one", Views: []View{v}}, sse.Zstd))
		}
		sent += 14
		settle()
		version.Add(1)
		h.Changed([]string{"a"})
		sent += 26
		settle()
	}
	got := len(others[0].bytes()) - before
	t.Logf("%d KB in %d frames of %d KB", got>>10, frames, len(body)>>10)
	if got > 12*len(body) {
		t.Errorf("%d bytes in %d frames of %d bytes: too many without history", got, frames, len(body))
	}
}

// A tick longer than the heartbeat takes no stream out of its group.
func TestGroupSurvivesASlowTick(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: 40 * time.Millisecond, HeartbeatSignal: "_ping"})
	var version atomic.Int64
	var slow atomic.Bool
	var cs []*client
	for range 12 {
		cs = append(cs, serve(h, Spec{Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
	}
	serve(h, Spec{Views: []View{text("slow", []string{"slow"}, func(context.Context, *sql.Tx) (string, error) {
		if slow.Load() {
			time.Sleep(300 * time.Millisecond)
		}
		return time.Now().String(), nil
	})}}, "")
	waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == 13 })
	version.Add(1)
	h.Changed([]string{"a"})
	waitFor(t, "the group", func() bool { return h.inGroup("a") == 12 })
	pings := func() int { return len(groupBeats.FindAllString(string(unzstd(t, cs[0].bytes())), -1)) }
	before := pings()
	slow.Store(true)
	h.Changed([]string{"slow"})
	time.Sleep(300 * time.Millisecond)
	if n := h.inGroup("a"); n != 12 {
		t.Errorf("%d of 12 streams are in the group after a slow tick", n)
	}
	if n := pings() - before; n < 3 {
		t.Errorf("%d heartbeats during a tick of seven", n)
	}
}

// The hub's loop compresses nothing: a view whose streams wait for a slot
// to compress holds up no other view.
func TestGroupHoldsUpNoOtherView(t *testing.T) {
	slots := make(chan struct{}, 1)
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour, SSE: sse.Options{Compress: slots}})
	h.shareMin = 2
	var big, small atomic.Int64
	for range 4 {
		serve(h, Spec{Views: []View{boardOf("big", 2000, &big)}}, sse.Zstd)
	}
	probe := serve(h, Spec{Views: []View{boardOf("small", 1, &small)}}, "")
	waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == 5 })
	big.Add(1)
	h.Changed([]string{"big"})
	waitFor(t, "the group", func() bool { return h.inGroup("big") == 4 })
	waitFor(t, "a free slot", func() bool { return len(slots) == 0 })
	slots <- struct{}{}
	for range 3 {
		big.Add(1)
		n := small.Add(1)
		h.Changed([]string{"big", "small"})
		waitFor(t, "the small view", func() bool { return strings.Contains(string(probe.bytes()), fmt.Sprintf("<b>%d</b>", n)) })
	}
	<-slots
}

// A stream that has left its group sends heartbeats of its own, and comes
// back.
func TestGroupLeaverHeartbeats(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: 20 * time.Millisecond, HeartbeatSignal: "_ping"})
	h.shareMin = 2
	var version atomic.Int64
	var cs []*client
	for i := range 3 {
		cs = append(cs, serve(h, Spec{ID: strconv.Itoa(i), Views: []View{boardOf("a", 50, &version)}}, sse.Zstd))
	}
	waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == 3 })
	version.Add(1)
	h.Changed([]string{"a"})
	waitFor(t, "the group", func() bool { return h.inGroup("a") == 3 })
	h.Notify("0", "note", sse.PatchSignals([]byte(`{"note":1}`), false))
	waitFor(t, "a stream to leave", func() bool { return h.inGroup("a") == 2 })
	pings := func() int { return len(groupBeats.FindAllString(string(unzstd(t, cs[0].bytes())), -1)) }
	before := pings()
	waitFor(t, "its heartbeats", func() bool { return pings() >= before+3 })
	if n := h.inGroup("a"); n != 2 {
		t.Errorf("%d streams are in the group", n)
	}
	for range 2*h.shareEvery + 10 { // several heartbeats, which don't keep it out
		version.Add(1)
		h.Changed([]string{"a"})
		time.Sleep(2 * time.Millisecond)
	}
	waitFor(t, "the stream's return", func() bool { return h.inGroup("a") == 3 })
}

// A stream that comes late shares within shareEvery frames, and with a
// crowd that comes at once much sooner.
func TestGroupTakesLateStreams(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour})
	var version atomic.Int64
	sent, open := int64(0), 0
	join := func(n int) {
		for range n {
			serve(h, Spec{Views: []View{boardOf("a", 50, &version)}}, sse.Zstd)
		}
		open += n
		sent += int64(n)
		waitFor(t, "the streams", func() bool { return h.Stats().FramesSent == sent })
		time.Sleep(time.Millisecond)
	}
	change := func() {
		version.Add(1)
		h.Changed([]string{"a"})
		sent += int64(open)
		waitFor(t, "the frames", func() bool { return h.Stats().FramesSent == sent })
		time.Sleep(time.Millisecond)
	}
	all := func() (frames int) {
		for h.inGroup("a") != open && frames < 1000 {
			change()
			frames++
		}
		return frames
	}
	join(8)
	for range 6 {
		change()
		join(5)
	}
	if n := all(); n > 40 {
		t.Errorf("a crowd that comes at once shares after %d frames", n)
	}
	for range 5 {
		join(1)
		if n := all(); n > h.shareEvery {
			t.Errorf("a late stream shares after %d frames", n)
		}
	}
}

// A stream that ends while others of its group wait to compress ends at once.
func TestGroupLeaverDoesNotQueue(t *testing.T) {
	slots := make(chan struct{}, 1)
	h := start(t, Options{Tick: time.Millisecond, Heartbeat: time.Hour, SSE: sse.Options{Compress: slots}})
	var version atomic.Int64
	board := boardOf("a", 5, &version)
	var clients []*client
	for i := range 9 {
		clients = append(clients, serve(h, Spec{ID: strconv.Itoa(i), Views: []View{board}}, sse.Zstd))
	}
	sent := int64(9)
	change := func() {
		version.Add(1)
		h.Changed([]string{"a"})
	}
	for range 4 {
		waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == sent })
		time.Sleep(2 * time.Millisecond)
		change()
		sent += 9
	}
	waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == sent })
	waitFor(t, "a group", func() bool { return h.inGroup("a") == 9 })
	slots <- struct{}{} // other streams compress for a second
	time.AfterFunc(time.Second, func() { <-slots })
	change()
	time.Sleep(20 * time.Millisecond)
	began := time.Now()
	for i, c := range clients[:4] {
		if i < 2 {
			c.cancel()
		} else {
			serve(h, Spec{ID: strconv.Itoa(i), Views: []View{board}}, sse.Zstd)
		}
	}
	for i, c := range clients[:4] {
		<-c.done
		if d := time.Since(began); d > 500*time.Millisecond {
			t.Errorf("stream %d ended after %v", i, d)
		}
	}
}

// A stream that watches its view again before it wrote anything else gets
// the frame once more, but no heartbeat twice, and the others stay in step.
func TestGroupWatchAgain(t *testing.T) {
	for _, viewers := range []int{2, 3} { // the hub keeps no frame meanwhile, or keeps it
		h := start(t, Options{Tick: time.Millisecond, Heartbeat: 10 * time.Millisecond, HeartbeatSignal: "_ping"})
		h.shareMin = 2
		var version atomic.Int64
		board := boardOf("a", 50, &version)
		var cs []*client
		for i := range viewers {
			cs = append(cs, serve(h, Spec{ID: strconv.Itoa(i), Views: []View{board}}, sse.Zstd))
		}
		sent := int64(viewers)
		waitFor(t, "the first frame", func() bool { return h.Stats().FramesSent == sent })
		change := func() {
			version.Add(1)
			sent += int64(viewers)
			h.Changed([]string{"a"})
			waitFor(t, "a frame", func() bool { return h.Stats().FramesSent == sent })
		}
		first := len(cs[1].bytes())
		change()
		waitFor(t, "the group", func() bool { return h.inGroup("a") == viewers })
		time.Sleep(35 * time.Millisecond) // heartbeats
		h.Unwatch("0", "a")
		h.Watch("0", board)
		sent++
		waitFor(t, "the frame again", func() bool { return h.Stats().FramesSent == sent })
		time.Sleep(25 * time.Millisecond)
		before := len(cs[1].bytes())
		change()
		if n := len(cs[1].bytes()) - before; n > first/2 {
			t.Errorf("%d viewers: the next frame takes another stream %d bytes, its first %d", viewers, n, first)
		}
		h.stop()
		for i, c := range cs {
			c.returned(t)
			out, err := whole(sse.Zstd, c.bytes())
			if err != nil {
				t.Error(err)
			}
			last := 0
			for _, m := range groupBeats.FindAllStringSubmatch(out, -1) {
				if n, _ := strconv.Atoi(m[1]); n <= last {
					t.Errorf("%d viewers: stream %d got heartbeat %d after %d", viewers, i, n, last)
				} else {
					last = n
				}
			}
		}
	}
}

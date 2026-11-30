package live

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zweiundeins/lith/sse"
)

func notice(s string) []byte {
	return sse.PatchElements([]byte(`<p id="outcome">` + s + `</p>`))
}

// A notice goes out once, after the frames of the stream's views, and
// never again: not with the view's next frame, nor to the stream that
// replaces this one.
func TestNotify(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond})
	var n sync.Mutex
	i := 0
	page := text("page", []string{"page"}, func(context.Context, *sql.Tx) (string, error) {
		n.Lock()
		defer n.Unlock()
		return strconv.Itoa(i), nil
	})
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">0</p>`) })

	if !h.Notify("tab", "notice", notice("busy")) {
		t.Fatal("Notify did not find the open stream")
	}
	if h.Notify("", "notice", notice("busy")) || h.Notify("tab", "notice", nil) {
		t.Fatal("Notify reported a stream without an ID, or sent no frame")
	}
	waitFor(t, "the notice", func() bool { return c.has(`<p id="outcome">busy</p>`) })

	n.Lock()
	i = 1
	n.Unlock()
	h.Changed([]string{"page"})
	waitFor(t, "the next frame", func() bool { return c.has(`<p id="page">1</p>`) })
	time.Sleep(20 * time.Millisecond)
	if got := c.patches(); !slices.Equal(got, []string{`<p id="page">0</p>`, `<p id="outcome">busy</p>`, `<p id="page">1</p>`}) {
		t.Fatalf("got %q", got)
	}
	if s := h.Stats(); s.FramesSent != 2 || s.Views != 1 {
		t.Fatalf("the notice counted as a frame or a view: %+v", s)
	}

	c.leave(t)
	again := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the page", func() bool { return again.has(`<p id="page">1</p>`) })
	time.Sleep(20 * time.Millisecond)
	if again.has(`<p id="outcome">busy</p>`) {
		t.Fatal("the next stream with the ID got the notice")
	}
}

// A notice that has not gone out yet gives way to a later one with its
// key; notices with other keys go out after it, in the order of Notify,
// through WriteTick after the frames of the views.
func TestNotifyReplacesByKey(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond})
	gate := make(chan struct{})
	var mu sync.Mutex
	var calls [][]string
	first := true
	tick := func(s *sse.Stream, frames []Frame) error {
		mu.Lock()
		wait := first
		first = false
		mu.Unlock()
		if wait {
			<-gate
		}
		var got []string
		for _, f := range frames {
			got = append(got, fmt.Sprintf("%s=%s", f.Key, f.Value))
		}
		mu.Lock()
		calls = append(calls, got)
		mu.Unlock()
		return nil
	}
	page := View{Key: "page", Render: func(context.Context, *sql.Tx) (any, error) { return "page", nil }}
	serve(h, Spec{ID: "tab", Views: []View{page}, WriteTick: tick}, "")
	waitFor(t, "the first write", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return !first
	})
	for _, n := range [][2]string{{"a", "1"}, {"b", "2"}, {"a", "3"}} {
		if !h.Notify("tab", n[0], n[1]) {
			t.Fatal("Notify did not find the stream")
		}
	}
	close(gate)
	waitFor(t, "the notices", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) == 2
	})
	mu.Lock()
	defer mu.Unlock()
	if want := [][]string{{"page=page"}, {"a=3", "b=2"}}; !slices.EqualFunc(calls, want, slices.Equal) {
		t.Fatalf("WriteTick got %q, want %q", calls, want)
	}
}

// Spec.Write gets a notice under its key.
func TestNotifyThroughWrite(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond})
	var mu sync.Mutex
	var keys []string
	write := func(s *sse.Stream, key string, frame any) error {
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		return s.Write(frame.([]byte))
	}
	page := text("page", nil, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	c := serve(h, Spec{ID: "tab", Views: []View{page}, Write: write}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">page</p>`) })
	h.Notify("tab", "notice", notice("busy"))
	waitFor(t, "the notice", func() bool { return c.has(`<p id="outcome">busy</p>`) })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(keys, []string{"page", "notice"}) {
		t.Fatalf("Write got the keys %q", keys)
	}
}

// A notice for a stream that is not open does nothing: the stream that
// opens with the ID later never gets it, and it takes no place among the
// views that wait for their stream.
func TestNotifyWithoutAStream(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond, MaxStreams: 2})
	page := text("page", nil, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	for _, id := range []string{"x", "y", "tab"} {
		if h.Notify(id, "notice", notice("early")) {
			t.Fatalf("Notify reported a stream %s that is not open", id)
		}
	}
	h.Watch("tab", text("panel", nil, func(context.Context, *sql.Tx) (string, error) { return "panel", nil }))
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the panel that waited", func() bool { return c.has(`<p id="panel">panel</p>`) })
	time.Sleep(20 * time.Millisecond)
	if c.has(`<p id="outcome">early</p>`) {
		t.Fatal("a notice for a stream that was not open went out")
	}
}

// Notify and NotifyAfter race streams that open, replace one another and
// leave, views they start and stop watching, and views that change.
func TestNotifyRaces(t *testing.T) {
	h := start(t, Options{Tick: time.Millisecond, PendingWatch: 50 * time.Millisecond})
	page := text("page", []string{"page"}, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	dialog := text("dialog", []string{"page"}, func(context.Context, *sql.Tx) (string, error) { return "open", nil })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				c := serve(h, Spec{ID: "tab" + strconv.Itoa(i%2), Views: []View{page}}, "")
				time.Sleep(time.Millisecond)
				c.leave(t)
			}
		})
		wg.Go(func() {
			for j := 0; ctx.Err() == nil; j++ {
				id := "tab" + strconv.Itoa(j%3)
				h.Notify(id, "k"+strconv.Itoa(j%2), notice(strconv.Itoa(j)))
				h.NotifyAfter(id, []string{"page", "dialog"}[j%2], "k"+strconv.Itoa(j%3), notice(strconv.Itoa(j)))
				if j%5 == 0 {
					h.Watch(id, dialog)
				} else if j%7 == 0 {
					h.Unwatch(id, "dialog")
				}
				h.Changed([]string{"page"})
			}
		})
	}
	wg.Wait()
}

// When the hub stops, a stream sends the events of Options.Stopping for
// its spec, before sse.Reconnect when it has Spec.Reconnect; nil sends
// none.
func TestStopping(t *testing.T) {
	stopping := func(spec Spec) [][]byte {
		switch spec.ID {
		case "":
			return nil
		case "panic":
			panic("no notice")
		}
		return [][]byte{notice("Updating, back in a moment.")}
	}
	note, again := string(notice("Updating, back in a moment.")), string(sse.Reconnect("stream"))
	for _, p := range protocols {
		for _, enc := range []string{"identity", sse.Zstd} {
			t.Run(p.name+" "+enc, func(t *testing.T) {
				if rest := shutdownTailStopping(t, p.h2, enc, Spec{ID: "tab", Reconnect: "stream"}, stopping); !strings.HasSuffix(rest, note+again) {
					t.Errorf("the stream ended with %q, want the notice, then Reconnect", rest)
				}
				if rest := shutdownTailStopping(t, p.h2, enc, Spec{ID: "tab"}, stopping); !strings.HasSuffix(rest, note) {
					t.Errorf("a stream without Reconnect ended with %q, want the notice", rest)
				}
				if rest := shutdownTailStopping(t, p.h2, enc, Spec{Reconnect: "stream"}, stopping); strings.Contains(rest, "outcome") || !strings.HasSuffix(rest, again) {
					t.Errorf("a stream for which Stopping has nothing ended with %q", rest)
				}
				if rest := shutdownTailStopping(t, p.h2, enc, Spec{ID: "panic", Reconnect: "stream"}, stopping); strings.Contains(rest, "outcome") || !strings.HasSuffix(rest, again) {
					t.Errorf("a stream whose Stopping panicked ended with %q", rest)
				}
			})
		}
	}
}

// A notice sent right after a commit goes out after the frame that commit
// renders, in the same write, so the frame never overwrites it.
func TestNotifyAfterTheCommitsFrame(t *testing.T) {
	h := start(t, Options{Tick: 20 * time.Millisecond})
	var mu sync.Mutex
	i := 0
	page := text("outcome", []string{"tab"}, func(context.Context, *sql.Tx) (string, error) {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return "row " + strconv.Itoa(i), nil
	})
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the first frame", func() bool { return c.has(`<p id="outcome">row 0</p>`) })
	for n := 1; n <= 5; n++ {
		mu.Lock()
		i = n
		mu.Unlock()
		h.Changed([]string{"tab"}) // a commit, as OnCommit reports it before Do returns
		h.Notify("tab", "notice", notice("notice "+strconv.Itoa(n)))
		frame, want := `<p id="outcome">row `+strconv.Itoa(n)+`</p>`, `<p id="outcome">notice `+strconv.Itoa(n)+`</p>`
		waitFor(t, "the notice", func() bool { return c.has(want) })
		got := c.patches()
		if f, w := slices.Index(got, frame), slices.Index(got, want); f < 0 || f > w {
			t.Fatalf("round %d: the notice went out before the commit's frame: %q", n, got)
		}
	}
}

// The notice goes out in the same write as the frame of the commit it
// waited for.
func TestNotifyInTheFramesWrite(t *testing.T) {
	h := start(t, Options{Tick: 20 * time.Millisecond})
	var mu sync.Mutex
	i := 0
	var writes [][]string
	tick := func(s *sse.Stream, frames []Frame) error {
		var keys []string
		for _, f := range frames {
			keys = append(keys, f.Key)
		}
		mu.Lock()
		writes = append(writes, keys)
		mu.Unlock()
		return nil
	}
	page := View{Key: "outcome", Topics: []string{"tab"}, Render: func(context.Context, *sql.Tx) (any, error) {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return i, nil
	}}
	serve(h, Spec{ID: "tab", Views: []View{page}, WriteTick: tick}, "")
	waitFor(t, "the first frame", func() bool { mu.Lock(); defer mu.Unlock(); return len(writes) == 1 })
	for n := 1; n <= 5; n++ {
		mu.Lock()
		i = n
		mu.Unlock()
		h.Changed([]string{"tab"})
		h.Notify("tab", "notice", "notice")
		waitFor(t, "the write", func() bool { mu.Lock(); defer mu.Unlock(); return len(writes) == n+1 })
	}
	mu.Lock()
	defer mu.Unlock()
	for _, w := range writes[1:] {
		if !slices.Equal(w, []string{"outcome", "notice"}) {
			t.Fatalf("writes %q, want the frame and the notice in each", writes)
		}
	}
}

// A render that fails holds a notice no longer than its tick, on a hub
// that gets no further commit (a database that fails): the notice that
// waited for the render goes out once its tick has published, and one sent
// after that tick goes out at once.
func TestNotifyAfterAFailedRender(t *testing.T) {
	h := start(t, Options{Tick: 10 * time.Millisecond})
	var mu sync.Mutex
	row, fail := "row 0", false
	page := text("outcome", []string{"tab"}, func(context.Context, *sql.Tx) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return "", errors.New("the read failed")
		}
		return row, nil
	})
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the first frame", func() bool { return c.has(`<p id="outcome">row 0</p>`) })
	mu.Lock()
	row, fail = "row 1", true
	mu.Unlock()
	h.Changed([]string{"tab"})
	h.Notify("tab", "held", notice("held"))
	waitFor(t, "the held notice", func() bool { return c.has(`<p id="outcome">held</p>`) })
	time.Sleep(30 * time.Millisecond) // the failed tick has published
	h.Notify("tab", "later", notice("later"))
	deadline := time.Now().Add(200 * time.Millisecond)
	for !c.has(`<p id="outcome">later</p>`) {
		if time.Now().After(deadline) {
			t.Fatal("a notice after the failed render waited for a tick that never comes")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c.has(`<p id="outcome">row 1</p>`) {
		t.Fatal("the failed render sent a frame")
	}
}

// A notice on a hub that waits for a read connection (Options.ReleaseAfter)
// waits for its commit's frame as long as the pool stays busy: the frame
// comes with a connection, not with a clock, and so does the notice.
func TestNotifyWaitsForAReadConnection(t *testing.T) {
	const timeout = 20 * time.Millisecond
	write, read := testDB(t, 1)
	h := start(t, Options{Read: read, Workers: 1, Tick: 2 * time.Millisecond, ReleaseAfter: 20 * time.Millisecond, RenderTimeout: timeout})
	cl := serve(h, Spec{ID: "tab", Views: []View{counterText("outcome")}}, "")
	frame, row1 := `<p id="outcome">row 0</p>`, `<p id="outcome">row 1</p>`
	waitFor(t, "the first frame", func() bool { return cl.has(frame) })
	waitFor(t, "the connection given back", func() bool { return read.Stats().InUse == 0 })

	give := takeConns(t, read, 1) // a read that lasts past several RenderTimeouts
	defer give()
	increment(t, write)
	h.Changed([]string{"counter"})
	h.Notify("tab", "notice", notice("the write failed"))
	const out = `<p id="outcome">the write failed</p>`
	time.Sleep(6 * timeout)
	if cl.has(out) {
		t.Fatalf("the notice went out while the pool was busy, ahead of its frame: %q", cl.patches())
	}
	give()
	waitFor(t, "the notice", func() bool { return cl.has(out) })
	got := cl.patches()
	if f, n := slices.Index(got, row1), slices.Index(got, out); f < 0 || f > n {
		t.Fatalf("the notice went out before its commit's frame: %q", got)
	}
}

// Notices that wait when the hub stops, held for a render or queued, go
// out before the events of Options.Stopping.
func TestNotifyWhenTheHubStops(t *testing.T) {
	h := New(Options{Tick: 5 * time.Millisecond, Log: slog.New(slog.DiscardHandler), Stopping: func(Spec) [][]byte {
		return [][]byte{notice("stopping")}
	}})
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- h.Run(ctx) }()
	var renders sync.Map
	page := text("page", []string{"page"}, func(ctx context.Context, _ *sql.Tx) (string, error) {
		if _, again := renders.LoadOrStore("first", true); !again {
			return "page", nil
		}
		<-ctx.Done() // a render the stop interrupts
		return "", ctx.Err()
	})
	c := serve(h, Spec{ID: "tab", Views: []View{page}, Reconnect: "stream"}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">page</p>`) })
	h.Changed([]string{"page"})
	time.Sleep(20 * time.Millisecond) // the render has started
	if !h.Notify("tab", "notice", notice("held")) {
		t.Fatal("Notify did not find the stream")
	}
	stop()
	if err := c.returned(t); err != nil {
		t.Fatal(err)
	}
	<-ran
	got := c.patches()
	if len(got) < 3 || got[len(got)-3] != `<p id="outcome">held</p>` || got[len(got)-2] != `<p id="outcome">stopping</p>` {
		t.Fatalf("the stream ended with %q, want the notice, then Stopping's, then Reconnect", got)
	}
}

// A stream keeps MaxNotices notices waiting: one with a new key beyond
// them drops the oldest, queued before held; a known key replaces its own.
func TestNotifyCap(t *testing.T) {
	s := &stream{}
	s.holdNote(note{key: "held", value: "h"}, 1)
	for i := range MaxNotices {
		s.note(note{key: strconv.Itoa(i), value: i})
	}
	if len(s.notes)+len(s.held) != MaxNotices || s.notes[0].key != "1" || len(s.held) != 1 {
		t.Fatalf("%d queued from %q, %d held", len(s.notes), s.notes[0].key, len(s.held))
	}
	s.note(note{key: "5", value: "again"})
	if len(s.notes) != MaxNotices-1 {
		t.Fatalf("a known key took a place: %d queued", len(s.notes))
	}
	s.notes = s.notes[:0]
	for i := range MaxNotices {
		s.holdNote(note{key: "h" + strconv.Itoa(i), value: i}, 1)
	}
	if len(s.held) != MaxNotices || s.held[0].key != "h0" {
		t.Fatalf("%d held from %q", len(s.held), s.held[0].key)
	}
}

// A view whose stream still has a frame of it waiting defers its render:
// a notice of Notify after the commit then goes out with the frame that
// waited, ahead of the commit's, which would overwrite what the notice
// fills. One of NotifyAfter waits for the deferred render and goes out
// after its frame.
func TestNotifyAfterADeferredRender(t *testing.T) {
	h := start(t, Options{Tick: 2 * time.Millisecond})
	var n atomic.Int64
	n.Store(1)
	b := newBlockingWrite("a1")
	serve(h, Spec{ID: "tab", Views: byteNumbers(&n, "a"), Write: b.write}, "")
	<-b.entered
	n.Store(2)
	h.Changed([]string{"t"})
	waitFor(t, "the frame in the slot", func() bool { return h.Stats().RendersByKey["a"] == 2 })
	n.Store(3)
	h.Changed([]string{"t"}) // the commit
	waitFor(t, "the deferred render", func() bool { return h.Stats().RendersDeferred == 1 })
	if !h.Notify("tab", "plain", "!") || !h.NotifyAfter("tab", "a", "after", "!") {
		t.Fatal("no stream for the notices")
	}
	close(b.release)
	waitFor(t, "the notice after the frame", func() bool { return slices.Contains(b.sent(), "after!") })
	if got, want := b.sent(), []string{"a1", "a2", "plain!", "a3", "after!"}; !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

// A notice for a view the stream already has the newest frame of goes
// out at once; one for a view the stream does not watch waits until the
// stream watches it, and goes out after the view's first frame.
func TestNotifyAfterAViewWatchedLater(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond})
	page := text("page", nil, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	dialog := text("dialog", nil, func(context.Context, *sql.Tx) (string, error) { return "open", nil })
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">page</p>`) })
	if h.NotifyAfter("other", "page", "k", notice("x")) || h.NotifyAfter("tab", "", "k", notice("x")) || h.NotifyAfter("tab", "page", "k", nil) {
		t.Fatal("NotifyAfter reported a stream that is not open, or took no view or frame")
	}
	h.NotifyAfter("tab", "page", "now", notice("now"))
	waitFor(t, "the notice for the page", func() bool { return c.has(`<p id="outcome">now</p>`) })

	h.NotifyAfter("tab", "dialog", "key", notice("the key"))
	time.Sleep(30 * time.Millisecond)
	if c.has(`<p id="outcome">the key</p>`) {
		t.Fatal("the notice went out before the stream watched its view")
	}
	h.Watch("tab", dialog)
	waitFor(t, "the notice", func() bool { return c.has(`<p id="outcome">the key</p>`) })
	got := c.patches()
	if f, n := slices.Index(got, `<p id="dialog">open</p>`), slices.Index(got, `<p id="outcome">the key</p>`); f < 0 || f > n {
		t.Fatalf("the notice went out before the view's first frame: %q", got)
	}
}

// A notice sent right after a commit goes out after the frame that commit
// renders, whether the render is to come or under way.
func TestNotifyAfterFollowsTheCommitsFrame(t *testing.T) {
	h := start(t, Options{Tick: 3 * time.Millisecond})
	var mu sync.Mutex
	i := 0
	page := text("dialog", []string{"tab"}, func(context.Context, *sql.Tx) (string, error) {
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return "row " + strconv.Itoa(i), nil
	})
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the first frame", func() bool { return c.has(`<p id="dialog">row 0</p>`) })
	for n := 1; n <= 20; n++ {
		mu.Lock()
		i = n
		mu.Unlock()
		h.Changed([]string{"tab"})
		h.NotifyAfter("tab", "dialog", "notice", notice("notice "+strconv.Itoa(n)))
		frame, want := `<p id="dialog">row `+strconv.Itoa(n)+`</p>`, `<p id="outcome">notice `+strconv.Itoa(n)+`</p>`
		waitFor(t, "the notice", func() bool { return c.has(want) })
		got := c.patches()
		if f, w := slices.Index(got, frame), slices.Index(got, want); f < 0 || f > w {
			t.Fatalf("round %d: the notice went out before the commit's frame: %q", n, got)
		}
		time.Sleep(time.Duration(n%4) * time.Millisecond)
	}
}

// A notice that waits longer than Options.NoticeWait never goes out.
func TestNotifyAfterTimesOut(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond, NoticeWait: 30 * time.Millisecond})
	page := text("page", nil, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	dialog := text("dialog", nil, func(context.Context, *sql.Tx) (string, error) { return "open", nil })
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">page</p>`) })
	h.NotifyAfter("tab", "dialog", "late", notice("late"))
	time.Sleep(60 * time.Millisecond)
	h.NotifyAfter("tab", "dialog", "fresh", notice("fresh"))
	h.Watch("tab", dialog)
	waitFor(t, "the fresh notice", func() bool { return c.has(`<p id="outcome">fresh</p>`) })
	time.Sleep(20 * time.Millisecond)
	if c.has(`<p id="outcome">late</p>`) {
		t.Fatalf("a notice went out after its time: %q", c.patches())
	}
	h.mu.Lock()
	s := h.byID["tab"]
	h.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) != 0 || len(s.notes) != 0 {
		t.Fatalf("the stream keeps %d held and %d queued notices", len(s.held), len(s.notes))
	}
}

// A notice of NotifyAfter replaces a waiting notice with its key, of
// Notify or NotifyAfter, and the last one goes out, once, after the frame
// it waits for.
func TestNotifyAfterReplacesByKey(t *testing.T) {
	h := start(t, Options{Tick: 2 * time.Millisecond})
	var n atomic.Int64
	n.Store(1)
	b := newBlockingWrite("a1")
	serve(h, Spec{ID: "tab", Views: byteNumbers(&n, "a"), Write: b.write}, "")
	<-b.entered
	n.Store(2)
	h.Changed([]string{"t"})
	waitFor(t, "the frame in the slot", func() bool { return h.Stats().RendersByKey["a"] == 2 })
	n.Store(3)
	h.Changed([]string{"t"})
	waitFor(t, "the deferred render", func() bool { return h.Stats().RendersDeferred == 1 })
	h.Notify("tab", "k", "0")
	h.NotifyAfter("tab", "a", "k", "1")
	h.NotifyAfter("tab", "a", "other", "x")
	h.NotifyAfter("tab", "a", "k", "2")
	close(b.release)
	waitFor(t, "the notices", func() bool { return slices.Contains(b.sent(), "k2") })
	time.Sleep(20 * time.Millisecond)
	if got, want := b.sent(), []string{"a1", "a2", "a3", "otherx", "k2"}; !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

// A notice still waiting when its stream ends goes with it: the stream
// that opens with the ID next never sends it, and the hub keeps nothing.
func TestNotifyAfterStreamEnds(t *testing.T) {
	h := start(t, Options{Tick: 5 * time.Millisecond})
	page := text("page", nil, func(context.Context, *sql.Tx) (string, error) { return "page", nil })
	dialog := text("dialog", nil, func(context.Context, *sql.Tx) (string, error) { return "open", nil })
	c := serve(h, Spec{ID: "tab", Views: []View{page}}, "")
	waitFor(t, "the page", func() bool { return c.has(`<p id="page">page</p>`) })
	h.NotifyAfter("tab", "dialog", "key", notice("the key"))
	c.leave(t)
	h.mu.Lock()
	holding := len(h.holding)
	h.mu.Unlock()
	if holding != 0 {
		t.Fatalf("the hub holds notices for %d streams", holding)
	}
	again := serve(h, Spec{ID: "tab", Views: []View{page, dialog}}, "")
	waitFor(t, "the dialog", func() bool { return again.has(`<p id="dialog">open</p>`) })
	time.Sleep(20 * time.Millisecond)
	if again.has(`<p id="outcome">the key</p>`) {
		t.Fatal("the next stream with the ID sent the notice")
	}
}

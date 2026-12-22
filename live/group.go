package live

import (
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zweiundeins/lith/internal/share"
	"github.com/zweiundeins/lith/sse"
)

// A view that many zstd streams watch compresses each new frame once, in
// the view's group (share.Group, sse/group.go), and its streams write the
// same bytes. A stream joins when the group begins a zstd frame, and stays
// while all it writes is the view's frames, every one of them. Anything
// else, such as another view's frame, a notice, an acknowledgement or a
// frame missed, makes it leave: it compresses for itself again and joins
// anew later.
const (
	// groupMin is how many streams a view needs for a group, which then
	// lasts until fewer than half as many are left.
	groupMin = 8
	// maxGroups bounds the groups of a hub, whose loop compresses for them.
	maxGroups = 64
	// restartAfter is how many frames a group sends before it begins a zstd
	// frame for streams that wait, which costs every stream in it one frame
	// without history. It begins one sooner when at least half of its
	// streams have come since the last.
	restartAfter = 100
	// rejoinAfter is how many frames of the view in a row, and nothing
	// else, a stream that left a group writes before it waits for one
	// again, since each time costs it two frames without history.
	rejoinAfter = 100
)

// sharedView is a view's group and the streams in it.
type sharedView struct {
	streams atomic.Int32 // waiting and joined: publish reads it without mu

	mu      sync.Mutex
	group   share.Group // nil for none
	joined  int
	waiting int // streams that join when the group next begins a zstd frame
	fresh   int // of these, those that came since it last did
	since   int // the group's frames since then

	newest *share.Frame // the frame of the tick under way; the hub's loop alone uses it
	beats  bool         // in tick.beats; the hub's loop alone uses it
}

// packed is a new frame that its view's group may compress.
type packed struct {
	v *view
	f []byte
}

// pack compresses a view's new frame for the streams of its group, and
// starts the group when enough streams wait for one.
func (h *Hub) pack(t *tick, p packed) {
	g := &p.v.shared
	g.mu.Lock()
	defer g.mu.Unlock()
	n := g.joined + g.waiting
	if g.group == nil {
		if n < h.groupMin || h.groups.Load() >= maxGroups {
			return
		}
		g.group, g.since = share.New(h.sse), 0
		h.groups.Add(1)
		if h.ping != nil && !g.beats {
			g.beats = true
			t.beats = append(t.beats, p.v)
		}
	}
	start := g.since == 0 || g.waiting > 0 && (g.since >= h.restartAfter || 2*g.fresh >= n)
	var f *share.Frame
	if start && h.ping != nil {
		// The streams that join get no heartbeat of their own from now on.
		ev, ping := h.beat()
		if f = g.group.Compress(true, p.f, ev); f != nil {
			f.Ping = ping
		}
	} else {
		f = g.group.Compress(start, p.f)
	}
	if f == nil {
		h.disband(g)
		return
	}
	if f.Run[len(f.Run)-1].Start {
		g.since, g.fresh = 0, 0
	}
	g.since++
	g.newest = f
}

// disband ends a group and frees its encoder. g.mu is held.
func (h *Hub) disband(g *sharedView) {
	g.group.Close()
	g.group = nil
	h.groups.Add(-1)
}

// beatGroups sends the groups' heartbeats with Options.HeartbeatSignal,
// once every h.heartbeat, and returns when the next are due, zero for
// never. A heartbeat of a stream's own would take it out of its group.
func (h *Hub) beatGroups(t *tick, now time.Time) time.Time {
	switch {
	case len(t.beats) == 0:
		return time.Time{}
	case t.beatAt.IsZero():
		t.beatAt = now.Add(h.heartbeat)
	case !now.Before(t.beatAt):
		t.beatAt = now.Add(h.heartbeat)
		t.beats = slices.DeleteFunc(t.beats, func(v *view) bool {
			v.shared.beats = h.beatGroup(v)
			return !v.shared.beats
		})
		if len(t.beats) == 0 {
			t.beatAt = time.Time{}
		}
	}
	return t.beatAt
}

// beatGroup sends the streams in v's group a heartbeat, and reports whether
// there is a group.
func (h *Hub) beatGroup(v *view) bool {
	g := &v.shared
	g.mu.Lock()
	if g.group == nil {
		g.mu.Unlock()
		return false
	}
	ev, ping := h.beat()
	f := g.group.Compress(false, nil, ev)
	if f == nil {
		h.disband(g)
		g.mu.Unlock()
		return false
	}
	f.Ping = ping
	g.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range v.watches {
		w.s.mu.Lock()
		if w.joined {
			w.packed = f // holds a frame that still waits, too
			w.s.poke()
		}
		w.s.mu.Unlock()
	}
	return true
}

// member is a stream's part in the group of a view it watches. Its pump
// alone uses it.
type member struct {
	h      *Hub
	s      *stream
	idle   *time.Timer // the stream's own heartbeat
	w      *watch      // the view whose group it waits for or is in, or nil
	in     bool        // in step with that group
	left   bool        // it has left a group
	last   *watch      // the view of its last write, if that was one frame alone
	run    int         // such writes of that view in a row
	pinged int64       // the last heartbeat of its own
}

// offer tells st, before the pump writes the new frames, which of them its
// group has compressed.
func (m *member) offer(st *sse.Stream, batch []offer) {
	if len(batch) != 1 {
		return
	}
	b, ok := batch[0].f.([]byte)
	if !ok {
		return
	}
	p := batch[0].p
	if batch[0].w != m.w || p != nil && p.Ping != 0 && p.Ping <= m.pinged {
		p = nil
	}
	share.Offer(st, b, p)
}

// wrote follows what the pump wrote after offer: w is the view of its one
// new frame, if there was one, and any whether it wrote at all.
func (m *member) wrote(st *sse.Stream, w *watch, any bool) {
	alone, shared := share.Wrote(st)
	if shared {
		if m.w != nil && !m.in && any {
			m.join()
		}
		return
	}
	if m.in {
		m.fallOut()
	}
	if !any {
		return
	}
	if !alone || w != m.last {
		m.leave()
		m.last, m.run = nil, 0
	}
	if !alone {
		return
	}
	m.last = w
	m.run++
	if m.w == nil && (!m.left || m.run >= m.h.rejoinAfter) {
		m.wait(w)
	}
}

// wait makes the stream join w's group when that next begins a zstd frame.
func (m *member) wait(w *watch) {
	m.w = w
	g := &w.v.shared
	g.mu.Lock()
	g.waiting++
	g.fresh++
	g.streams.Add(1)
	g.mu.Unlock()
}

// join notes that the stream is in step with the group it waited for.
func (m *member) join() {
	m.in = true
	g := &m.w.v.shared
	g.mu.Lock()
	g.waiting--
	g.fresh = min(g.fresh, g.waiting)
	g.joined++
	g.mu.Unlock()
	m.s.mu.Lock()
	m.w.joined = true
	m.s.mu.Unlock()
	m.beaten()
}

// beaten puts off the stream's own heartbeat, which goes out only when its
// group's stay away.
func (m *member) beaten() {
	if m.h.ping != nil {
		m.idle.Reset(m.h.heartbeat * 3 / 2)
	}
}

// fallOut takes the stream out of the group it is in step with, whose
// heartbeats no longer reach it.
func (m *member) fallOut() {
	m.leave()
	m.left, m.last = true, nil
	if m.h.ping != nil {
		m.idle.Reset(0)
	}
}

// rest makes a stream that has sent no frame for Options.Hibernate wait for
// its group's next zstd frame instead. The group gives its encoder back
// with the last stream that does.
func (m *member) rest() {
	g := &m.w.v.shared
	g.mu.Lock()
	g.joined--
	g.waiting++
	g.fresh++
	if g.group != nil && g.joined == 0 {
		m.h.disband(g)
	}
	g.mu.Unlock()
	m.in = false
	m.s.mu.Lock()
	m.w.joined = false
	m.s.mu.Unlock()
	if m.h.ping != nil {
		m.idle.Reset(0)
	}
}

// leave takes the stream off the group it waits for or is in, and disbands
// the group when too few are left.
func (m *member) leave() {
	if m.w == nil {
		return
	}
	g := &m.w.v.shared
	g.mu.Lock()
	if m.in {
		g.joined--
	} else {
		g.waiting--
		g.fresh = min(g.fresh, g.waiting)
	}
	g.streams.Add(-1)
	if g.group != nil && g.joined+g.waiting < m.h.groupEnd() {
		m.h.disband(g)
	}
	g.mu.Unlock()
	if m.in {
		m.s.mu.Lock()
		m.w.joined = false
		m.s.mu.Unlock()
	}
	m.w, m.in = nil, false
}

// groupEnd is how many streams a group needs to last.
func (h *Hub) groupEnd() int { return max(1, h.groupMin/2) }

// beat is a heartbeat: a comment, or a patch of the heartbeat signal to the
// number it returns.
func (h *Hub) beat() ([]byte, int64) {
	if h.ping == nil {
		return heartbeat, 0
	}
	n := h.pings.Add(1)
	b := strconv.AppendInt(slices.Clone(h.ping), n, 10)
	return sse.PatchSignals(append(b, '}'), false), n
}

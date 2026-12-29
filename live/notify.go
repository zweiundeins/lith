package live

import (
	"fmt"
	"runtime/debug"
	"slices"
	"time"
)

// MaxNotices is how many notices a stream keeps waiting, queued and held:
// a Notify with a new key beyond it drops the oldest. Keys may come from a
// client (one per op key), and the cap keeps what one stream holds small.
const MaxNotices = 64

// note is a notice of Notify, or of NotifyAfter, which names the view
// whose frame it follows and how long it may wait for it.
type note struct {
	key   string
	value any
	view  string
	until time.Time
}

// heldNote is a notice that waits for the tick numbered after to publish.
// bumped: it waited once more for a view whose frame was still to come.
// waits: a notice of NotifyAfter that waits for a render of its view in
// the tick numbered after or a later one, 0 while that is not known.
type heldNote struct {
	note
	after  uint64
	bumped bool
	waits  bool
}

// Notify sends a notice to the open stream with this ID: frame goes out
// once and the hub forgets it. It is written as a view's frame is, under
// key: through Spec.WriteTick or Spec.Write, or as []byte events. A notice
// tells the person what no command decided and no view can render from
// the database: the writer failed, a rate limit turned an action away.
// Put the op id of the action it answers in it, as the tab's view does
// for an outcome, so that the page's pending state ends.
//
// A notice waits for the renders pending for the stream's views when
// Notify is called, such as those of the commit just before it, and goes
// out after their frames, so a frame of that commit never overwrites it:
// in the same write as the frames of the tick it waited for, or in a later
// write when that tick brought the stream none. A render that no worker
// took holds it one tick more, once, and for as long as the hub finds no
// read connection for the render (Options.ReleaseAfter). A render that
// fails holds it no longer: the notice goes out without that view's
// frame, since the view renders again only when a commit touches its
// topics, which a database that fails may not see for a while. It can
// still come first when the stream lags so far that the view defers that
// render (Stats.RendersDeferred): NotifyAfter waits for that render too.
// With none pending, it goes
// with the stream's next write. Like a frame, it waits while the stream
// holds its frames back: up to 250 ms with Spec.Slow, and while a paced
// stream's window is full, up to AckTimeout.
//
// A stream keeps one notice per key: a Notify with the key of a notice
// that has not gone out yet replaces it, in its place, and the last one
// wins. Key notices as the page acks its ops. A page that acks per op
// key, with one op pending per key, gives each key's notices that key. A
// page that acks per op id keys each notice by the op id, or a later
// notice would drop an earlier op's, which then stays pending until the
// stream reconnects; MaxNotices bounds those keys. A stream keeps
// MaxNotices waiting at most: one with a new key beyond them drops the
// oldest, queued before held. Notify reports
// whether such a stream is open; when none is, it does nothing and keeps
// nothing, so an ID a client made up costs nothing.
//
// A notice is best effort: a stream that is not open, or ends before the
// notice goes out, never sends it, and a page that reconnects or reloads
// never sees it. A []byte notice still waiting when the hub stops goes out
// before the events of Options.Stopping. Render a notice into a region
// that one of the stream's views fills, such as the tab's outcome: that
// view's next frame replaces it.
//
// The streams' budget (sse.Budget) books view frames, not notices: up to
// MaxNotices waiting frames per stream that it does not see. Keep notices
// small, a message and an op id.
func (h *Hub) Notify(streamID, key string, frame any) bool {
	if streamID == "" || frame == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.byID[streamID]
	if s == nil {
		return false
	}
	n := note{key: key, value: frame}
	var after uint64
	if h.handing > h.finished {
		after = h.handing // a tick hands out its frames
	}
	for _, w := range s.watches {
		switch {
		case w.v.dirty:
			after = h.started + 1 // the next tick renders it
		case w.v.rendering:
			after = max(after, h.started)
		}
	}
	if after <= h.finished {
		s.note(n)
		return true
	}
	s.holdNote(n, after)
	h.holding[s] = struct{}{}
	return true
}

// NotifyAfter is Notify for a notice that fills what a frame of the view
// with the key viewKey makes, such as a dialog the command opened or a
// value shown once, like a new API key: the notice waits until the stream
// has been given a frame of that view that holds the commits made before
// the call, and goes out in the same write as that frame or in a later
// one. Call it after the command's commit, as Notify.
//
// The frame it waits for comes from the view's next render when the view
// is dirty, or waits for its stream to take a frame (Stats.RendersDeferred,
// which Notify does not wait for), and from the render under way when the
// commit's Changed came before that render began. When no render of the
// view is pending, the stream has the view's newest frame, sent or about
// to be, and the notice goes with its next write, as Notify's. A render
// that repeats the frame the stream has counts as that frame; one that
// fails does not, and the notice waits for the next. A stream that does
// not watch the view yet keeps the notice until it watches it (Watch) and
// gets that frame. A view the commit did not touch has no render
// pending, so the notice goes with the stream's next write.
//
// A notice that waits longer than Options.NoticeWait is dropped, never
// sent. So is one still waiting when the stream ends, or when the hub
// stops: it would fill what no frame made. The stream keeps one notice per
// key, as with Notify: NotifyAfter with the key of one the stream has not
// sent replaces it, and a later Notify with its key takes its value and
// waits as it does. A notice waiting for a frame counts among MaxNotices.
// NotifyAfter reports whether a stream with the ID is open; when none is,
// it does nothing and keeps nothing.
func (h *Hub) NotifyAfter(streamID, viewKey, key string, frame any) bool {
	if streamID == "" || viewKey == "" || frame == nil {
		return false
	}
	h.mu.Lock()
	s := h.byID[streamID]
	if s == nil {
		h.mu.Unlock()
		return false
	}
	queued := h.await(s, note{key: key, value: frame, view: viewKey, until: time.Now().Add(h.noticeWait)})
	h.mu.Unlock()
	if queued {
		s.poke()
	}
	return true
}

// await holds n, in place of a notice with its key, until s has been
// given a frame of n.view rendered after now, and reports whether it
// queued n for the stream's next write. Hub.mu is held.
func (h *Hub) await(s *stream, n note) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes = slices.DeleteFunc(s.notes, func(o note) bool { return o.key == n.key })
	s.held = slices.DeleteFunc(s.held, func(o heldNote) bool { return o.key == n.key })
	s.makeRoom()
	s.held = append(s.held, heldNote{note: n, waits: true})
	i := slices.IndexFunc(s.watches, func(w *watch) bool { return w.v.key == n.view })
	if i < 0 {
		return false
	}
	return h.rewait(s, s.watches[i])
}

// rewait aims the notices of s that wait for a frame of w's view, and
// are not aimed yet, at the render that brings it: the next one when the view is dirty or deferred,
// the one under way when the view is not dirty again since it began, and
// none when no render of it is pending. A notice with none goes with the
// stream's next write, or with the frames of the tick that hands them out
// now. It drops those that waited past their time, and reports whether
// it queued one. Hub.mu and s.mu are held.
func (h *Hub) rewait(s *stream, w *watch) bool {
	v := w.v
	var after uint64
	switch {
	case v.dirty || v.deferred.Load() || v.rendering && w.skip == h.started:
		after = h.started + 1
	case v.rendering:
		after = h.started
	}
	now := time.Now()
	queued := false
	kept := s.held[:0]
	for _, o := range s.held {
		switch {
		case !o.waits || o.view != v.key:
		case now.After(o.until):
			continue
		case o.after > 0:
			v.awaited = true // aimed already
		case after > 0:
			o.after = after
			v.awaited = true
		case h.handing > h.finished:
			o.waits, o.after = false, h.handing
			h.holding[s] = struct{}{}
		default:
			s.queue(o.note)
			queued = true
			continue
		}
		kept = append(kept, o)
	}
	clear(s.held[len(kept):])
	s.held = kept
	return queued
}

// ripen makes the notices that wait for v's render in the tick numbered
// seq, which brought a frame, wait for that tick to publish, as Notify's
// do: those of a watch that takes this render, which a fresh one skips.
// It drops those that waited past their time. Hub.mu is held.
func (h *Hub) ripen(v *view, seq uint64) {
	var now time.Time
	waits := false
	for _, w := range v.watches {
		s := w.s
		s.mu.Lock()
		ripe := false
		kept := s.held[:0]
		for _, o := range s.held {
			if o.waits && o.view == v.key {
				if o.after == 0 || o.after > seq || w.skip == seq {
					waits = true
				} else {
					if now.IsZero() {
						now = time.Now()
					}
					if now.After(o.until) {
						continue
					}
					o.waits, o.after, ripe = false, seq, true
				}
			}
			kept = append(kept, o)
		}
		clear(s.held[len(kept):])
		s.held = kept
		s.mu.Unlock()
		if ripe {
			h.holding[s] = struct{}{}
		}
	}
	v.awaited = waits
}

// unqueue takes the queued notices of NotifyAfter that follow the frames
// a pump dropped as stale back to waiting for their views: the frame
// they followed never goes out. reowe aims them. s.mu is held.
func (s *stream) unqueue(stale []offer) {
	s.notes = slices.DeleteFunc(s.notes, func(n note) bool {
		if n.view == "" || !slices.ContainsFunc(stale, func(o offer) bool { return o.w.v.key == n.view }) {
			return false
		}
		s.held = append(s.held, heldNote{note: n, waits: true})
		return true
	})
}

// note adds n to the stream's notices, in place of one with its key, and
// wakes the stream.
func (s *stream) note(n note) {
	s.mu.Lock()
	if i := slices.IndexFunc(s.held, func(o heldNote) bool { return o.key == n.key }); i >= 0 {
		s.held[i].value = n.value // goes out when the one it replaces would
		s.mu.Unlock()
		return
	}
	if i := slices.IndexFunc(s.notes, func(o note) bool { return o.key == n.key }); i >= 0 {
		s.notes[i] = n
	} else {
		s.makeRoom()
		s.notes = append(s.notes, n)
	}
	s.mu.Unlock()
	s.poke()
}

// makeRoom drops the oldest notice when the stream keeps MaxNotices, for
// one with a new key: a queued one first, else a held one. s.mu is held.
func (s *stream) makeRoom() {
	if len(s.notes)+len(s.held) < MaxNotices {
		return
	}
	if len(s.notes) > 0 {
		s.notes = slices.Delete(s.notes, 0, 1)
	} else {
		s.held = slices.Delete(s.held, 0, 1)
	}
}

// holdNote keeps n until the tick numbered after has published, in place
// of a notice with its key. Hub.mu is held.
func (s *stream) holdNote(n note, after uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes = slices.DeleteFunc(s.notes, func(o note) bool { return o.key == n.key })
	if i := slices.IndexFunc(s.held, func(o heldNote) bool { return o.key == n.key }); i >= 0 {
		s.held[i] = heldNote{note: n, after: max(after, s.held[i].after)}
		return
	}
	s.makeRoom()
	s.held = append(s.held, heldNote{note: n, after: after})
}

// takeHeld moves the held notices that waited for the tick numbered seq to
// those the stream sends with its next write, and reports whether it
// moved any. s.mu is held.
func (s *stream) takeHeld(seq uint64) bool {
	moved := false
	s.held = slices.DeleteFunc(s.held, func(o heldNote) bool {
		if o.waits || o.after > seq {
			return false
		}
		s.queue(o.note)
		moved = true
		return true
	})
	return moved
}

// queue adds n to the notices of the stream's next write, in place of one
// with its key. s.mu is held.
func (s *stream) queue(n note) {
	if i := slices.IndexFunc(s.notes, func(o note) bool { return o.key == n.key }); i >= 0 {
		s.notes[i] = n
	} else {
		s.notes = append(s.notes, n)
	}
}

// lagging reports whether a view of s still owes its frame and the next
// tick renders it: no worker took its render. A view whose render failed
// is not dirty, and holds no notice. Hub.mu is held.
func (h *Hub) lagging(s *stream) bool {
	return slices.ContainsFunc(s.watches, func(w *watch) bool { return w.v.lagging && w.v.dirty })
}

// release hands the streams the notices that waited for the tick numbered
// seq, which has published; publish has given those of the streams that
// got frames already, in the same write. A stream with a view that no
// worker took keeps them one tick more, once; while the workers find no
// read connection, for as many ticks as that takes, since the frame comes
// when one frees. Hub.mu is held.
func (h *Hub) release(seq uint64) {
	h.finished = seq
	for s := range h.holding {
		lagging := h.lagging(s)
		s.mu.Lock()
		if lagging {
			for i, o := range s.held {
				switch {
				case o.waits, o.after > seq:
				case h.starving:
					s.held[i].after = h.started + 1
				case !o.bumped:
					s.held[i].after, s.held[i].bumped = h.started+1, true
				}
			}
		}
		moved := s.takeHeld(seq)
		left := slices.ContainsFunc(s.held, func(o heldNote) bool { return !o.waits })
		s.mu.Unlock()
		if moved {
			s.poke()
		}
		if !left {
			delete(h.holding, s)
		}
	}
}

// unsent takes the notices the stream has not sent, held ones included,
// as events for its last write: the []byte ones, in order. It drops the
// others, and those of NotifyAfter whose frame never came.
func (h *Hub) unsent(s *stream) [][]byte {
	s.mu.Lock()
	notes := s.notes
	for _, o := range s.held {
		if !o.waits {
			notes = append(notes, o.note)
		}
	}
	s.notes, s.held = nil, nil
	s.mu.Unlock()
	var out [][]byte
	for _, n := range notes {
		if b, ok := n.value.([]byte); ok {
			out = append(out, b)
		} else {
			h.log.Warn("live: a notice that is not []byte is dropped as the hub stops", "key", logID(n.key))
		}
	}
	return out
}

// stopEvents are Options.Stopping's events for the stream of spec, or
// none when it panics.
func (h *Hub) stopEvents(spec Spec) (events [][]byte) {
	defer func() {
		if p := recover(); p != nil {
			h.log.Error("live: Options.Stopping panicked", "stream", logID(spec.ID), "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			events = nil
		}
	}()
	return h.stopping(spec)
}

package sse

import (
	"bytes"
	"slices"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/zweiundeins/lith/internal/share"
)

func init() {
	share.New = func(o any, min, every int) share.Group {
		return &group{opt: o.(Options), min: min, every: every, epoch: 1, turn: make(chan struct{}, 1)}
	}
	share.Offer = func(st any, g share.Group, n uint64, src []byte) {
		s := st.(*Stream)
		s.offer = offer{n: n, src: src}
		s.offer.group, _ = g.(*group)
	}
	share.Recheck = func(st any, watches func(share.Group) bool) {
		if s := st.(*Stream); s.group != nil && !watches(s.group) {
			s.leave()
		}
	}
	share.Beat = func(st any, every time.Duration, event func() []byte) (time.Duration, error) {
		return st.(*Stream).beat(every, event)
	}
}

// group is one zstd stream that many clients read: an encoder and the last
// parts it made. A client takes it up at a part that begins a zstd frame,
// which refers to nothing before, and its stream then sends each later part
// in order. The first stream that needs a part makes it. Any other write
// takes the stream out: it ends the group's zstd frame for its client
// (endFrame) and goes on in frames of its own. So nothing of one stream
// enters the group's history, and the group's parts never follow bytes the
// group doesn't know.
type group struct {
	opt   Options
	min   int // the streams it takes to start
	every int // the most frames between two zstd frames while streams wait

	// Taken in this order. Only one stream at a time waits for one of
	// Options.Compress to make a part, and none holds mu meanwhile, so that
	// the others can leave.
	turn    chan struct{}
	mu      sync.Mutex // held while a part is made
	joined  int        // the streams in step
	waiting int        // those that take up the next zstd frame

	enc    *zstd.Encoder // nil while no stream is in step
	zstd   zstdKey
	tier   tier
	booked int64  // held of the budget
	seen   int64  // Budget.starved when it picked its tier
	freed  int64  // Budget.freed then
	epoch  uint64 // counts the encoders; a stream is in step with one of them
	frame  int    // the largest part that some window holds, in bytes of events
	buf    bytes.Buffer
	log    []part // the newest logSize parts
	seq    uint64 // of the newest part
	last   uint64 // the view's newest frame in a part
	began  uint64 // the view's frame that began the zstd frame
	gap    uint64 // frames from there until the next may begin
	beat   time.Time
}

const logSize = 4

// part is the compressed form of one frame of the view or one heartbeat.
type part struct {
	seq    uint64
	n      uint64 // the view's frame, 0 for a heartbeat
	start  bool   // begins a zstd frame
	bytes  []byte
	events int // bytes of events
}

// member is a stream's side of a group. A stream is in step with, or waits
// for, one group at most.
type member struct {
	group *group
	epoch uint64 // the group's when the stream joined, 0 while it waits
	seq   uint64 // the last part it sent
	open  bool   // its client's decoder is in a group's zstd frame
	late  bool   // its last heartbeat was left out, since a frame was due
	offer offer

	// The frames of one view it wrote in a row, alone and none missed, the
	// last of them, and how many it takes before it waits for the group.
	of        *group
	last      uint64
	run, need int
}

// offer is a view's frame that the stream's next write may be.
type offer struct {
	group *group
	n     uint64
	src   []byte
}

// is reports whether events are the frame itself: its very bytes, not ones
// that look the same.
func (o offer) is(events [][]byte) bool {
	return len(o.src) > 0 && len(events) == 1 && len(events[0]) == len(o.src) && &events[0][0] == &o.src[0]
}

// endFrame ends an open zstd frame: a raw block of no bytes, marked as the
// last (RFC 8878, 3.1.1.2). The groups' frames have no checksum.
var endFrame = []byte{0x01, 0x00, 0x00}

func (g *group) Streams() (joined, waiting int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.joined, g.waiting
}

// writeShared sends the frame o as its group compressed it. It reports
// false when the stream has to compress it itself.
func (s *Stream) writeShared(o offer) (bool, error) {
	if s.group == nil || s.group != o.group || o.n == 0 {
		return false, nil
	}
	if s.ctx.Err() != nil {
		return true, s.ended()
	}
	own, parts, err := s.group.take(s, o)
	switch {
	case err != nil:
		return true, err
	case len(parts) > 0:
		return true, s.sendParts(own, parts)
	case len(own) > 0: // it gave its encoder up for nothing
		if err := s.transmit(own); err != nil {
			return true, err
		}
	}
	return false, nil
}

// sendParts sends own, the end of the stream's own zstd frame, and parts.
func (s *Stream) sendParts(own []byte, parts []part) error {
	chunks := make([][]byte, 0, 1+logSize)
	if parts[0].start && s.open {
		chunks = append(chunks, endFrame)
	} else if len(own) > 0 {
		chunks = append(chunks, own)
	}
	for _, p := range parts {
		s.in += int64(p.events)
		if p.events > s.frame && s.opt.Budget.fits(s.opt, p.events) {
			s.frame = p.events
		}
		chunks = append(chunks, p.bytes)
	}
	s.open, s.late, s.seq = true, false, parts[len(parts)-1].seq
	err := s.transmit(chunks...)
	s.buf = bytes.Buffer{}
	return err
}

// take returns the parts that bring s to the frame o, which it makes if no
// stream has yet, and none when s cannot take them: it lacks a part before,
// or another frame of the view lies between. own is the end of the zstd
// frame of s itself, whose encoder it has then given back.
func (g *group) take(s *Stream, o offer) (own []byte, parts []part, err error) {
	var in, start bool
	var i int
	slot, ok := g.lock(s, func() bool {
		in = s.epoch == g.epoch
		i = slices.IndexFunc(g.log, func(p part) bool { return p.n == o.n })
		start = g.joined+g.waiting >= g.min
		if g.enc != nil {
			start = g.waiting > 0 && o.n-g.began >= g.gap
		}
		return i < 0 && o.n > g.last && (start || in && g.beatsAfter(s.seq) == g.seq)
	})
	if !ok {
		return nil, nil, s.ended() // it still has what it had, for Close
	}
	defer g.unlock(slot)
	if i < 0 {
		if !slot {
			return nil, nil, nil
		}
		if start {
			if own, err = s.yield(); err != nil {
				return nil, nil, err
			}
		}
		if ok, err := g.add(s, start, o.n, o.src); !ok {
			return own, nil, err
		}
		i = len(g.log) - 1
	}
	p := g.log[i]
	switch {
	case p.start && (in && s.seq < p.seq || !in && i == len(g.log)-1):
		// A stream that joins behind a heartbeat could get it after a newer
		// one of its own.
		parts = g.log[i : i+1]
	case in && s.seq < p.seq && g.beatsAfter(s.seq) == p.seq-1:
		parts = g.log[i-int(p.seq-s.seq)+1 : i+1]
	default:
		return own, nil, nil
	}
	if !in {
		if own == nil {
			if own, err = s.yield(); err != nil {
				return nil, nil, err
			}
		}
		if s.epoch == 0 {
			g.waiting--
		}
		g.joined++
		s.epoch = g.epoch
	}
	return own, slices.Clone(parts), nil
}

// beatsAfter is the last of the heartbeats that directly follow the part
// seq, or seq itself.
func (g *group) beatsAfter(seq uint64) uint64 {
	for _, p := range g.log {
		if p.seq == seq+1 && p.n == 0 {
			seq++
		}
	}
	return seq
}

// yield gives the stream's encoder back, if it has one, and returns the end
// of its zstd frame.
func (s *Stream) yield() ([]byte, error) {
	if s.asleep {
		return nil, nil
	}
	if err := s.giveBack(); err != nil {
		return nil, s.fail(err)
	}
	return s.buf.Bytes(), nil
}

// lock takes g.mu, and before it a slot of Options.Compress when s has a
// part to make, which due says with g.mu held. It is still to make once s
// has the slot, as only the stream whose turn it is makes parts. lock
// reports false, with nothing taken, when s ended while it waited.
func (g *group) lock(s *Stream, due func() bool) (slot, ok bool) {
	g.mu.Lock()
	if !due() {
		return false, true
	}
	g.mu.Unlock()
	select {
	case g.turn <- struct{}{}:
	case <-s.ctx.Done():
		return false, false
	}
	defer func() {
		if !slot {
			<-g.turn
		}
	}()
	g.mu.Lock()
	if !due() {
		return false, true
	}
	g.mu.Unlock()
	if g.opt.Compress != nil {
		select {
		case g.opt.Compress <- struct{}{}:
		case <-s.ctx.Done():
			return false, false
		}
	}
	g.mu.Lock()
	return true, true
}

func (g *group) unlock(slot bool) {
	g.mu.Unlock()
	if slot {
		g.free()
		<-g.turn
	}
}

func (g *group) free() {
	if g.opt.Compress != nil {
		<-g.opt.Compress
	}
}

// add makes a part of src, the view's frame n or, when n is 0, a heartbeat,
// for the stream s, in a slot. It reports false when the group has no
// encoder for it.
func (g *group) add(s *Stream, start bool, n uint64, src []byte) (ok bool, err error) {
	defer func() {
		if !ok { // also when the encoder panics: no one takes it again
			g.enc = nil
			g.close()
		}
	}()
	g.buf.Reset()
	if n > 0 {
		if start, err = g.fit(s, start, len(src)); err != nil {
			return false, s.fail(err)
		} else if g.enc == nil {
			return false, nil
		}
	}
	if start {
		// 1, 2, 4 and so on frames apart, up to every: a crowd that comes at
		// once is soon in step, and streams that keep coming cost the others
		// few frames without history.
		if len(g.log) == 0 || n-g.began >= 2*uint64(g.every) {
			g.gap = 0
		}
		g.began, g.gap = n, min(max(1, 2*g.gap), uint64(g.every))
	}
	if _, err := g.enc.Write(src); err != nil {
		return false, s.fail(err)
	}
	if err := g.enc.Flush(); err != nil {
		return false, s.fail(err)
	}
	g.seq++
	g.last = max(g.last, n)
	if len(g.log) == logSize {
		g.log = slices.Delete(g.log, 0, 1)
	}
	g.log = append(g.log, part{g.seq, n, start, bytes.Clone(g.buf.Bytes()), len(src)})
	return true, nil
}

// fit readies the encoder for a frame of n bytes. It begins a zstd frame if
// start says so, and when the frame outgrows the window or the budget wants
// a smaller one, and leaves no encoder when the budget has no room.
func (g *group) fit(s *Stream, start bool, n int) (bool, error) {
	k := zstdKey{g.opt.ZstdLevel, g.opt.ZstdWindow, g.opt.ZstdLowMemory}
	grew := n > g.frame && g.opt.Budget.fits(g.opt, n)
	if grew {
		g.frame = n
	}
	if b := g.opt.Budget; b != nil {
		if start || grew && !g.tier.holds(n) || b.starved.Load() != g.seen ||
			!g.tier.holds(g.frame) && b.freed.Load() != g.freed {
			t, ok := b.group(g, start, s.tier.heap)
			if !ok {
				g.close()
				return false, nil
			}
			start = start || t != g.tier
			g.tier = t
		}
		k.window, k.lowMem = g.tier.window, g.tier.lowMem
	}
	if !start {
		return false, nil
	}
	if k.level == 0 {
		k.level = zstd.SpeedFastest
	}
	if k.window == 0 {
		k.window = 19
	}
	if g.enc != nil {
		g.zstd.put(g.enc) // also in the middle of a frame: each stream ends its own
	}
	var err error
	g.zstd = k
	g.enc, err = k.encoder(&g.buf)
	return true, err
}

// close gives the encoder back. No stream is in step any more. g.mu is held.
func (g *group) close() {
	if g.enc != nil {
		g.zstd.put(g.enc)
	}
	if b := g.opt.Budget; b != nil {
		b.Hold(-g.booked)
	}
	g.enc, g.tier, g.booked = nil, tier{}, 0
	g.buf, g.log, g.beat = bytes.Buffer{}, nil, time.Time{}
	g.joined = 0
	g.epoch++
}

// wroteAlone notes that the stream compressed the frame o itself and wrote
// nothing else with it, and has a zstd stream that keeps up with the view
// wait for its group.
func (s *Stream) wroteAlone(o offer) {
	if o.group == nil || s.encoding != Zstd {
		return
	}
	if o.group != s.of || o.n != s.last+1 {
		if o.group == s.of && s.last > 0 {
			s.need = max(s.need, 2) // it skips frames, maybe all the time
		}
		s.leave()
	}
	s.of, s.last = o.group, o.n
	s.run++
	if s.group == nil && s.run >= s.need {
		s.wait(o.group)
	}
}

func (s *Stream) wait(g *group) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waiting++
	s.group, s.epoch, s.need = g, 0, 0
}

// leave takes the stream out of its group, or out of those that wait, and
// closes the group with its last stream.
func (s *Stream) leave() {
	s.run = 0
	g := s.group
	if g == nil {
		return
	}
	s.group = nil
	g.mu.Lock()
	defer g.mu.Unlock()
	switch s.epoch {
	case 0:
		g.waiting--
		return
	case g.epoch:
		if g.joined--; g.joined == 0 {
			g.close()
		}
		// Each time costs a frame without history or two.
		s.need = g.every
	}
	s.epoch = 0
}

// beat is share.Beat.
func (s *Stream) beat(every time.Duration, event func() []byte) (time.Duration, error) {
	if s.err != nil || s.group == nil || s.epoch == 0 {
		return 0, s.err
	}
	if s.ctx.Err() != nil {
		return 0, s.ended()
	}
	parts, next, err := s.group.beats(s, every, event)
	if err != nil {
		return 0, err
	}
	if len(parts) > 0 {
		err = s.sendParts(nil, parts)
	}
	return next, err
}

// beats returns the heartbeats that s lacks. When it has all, the group
// makes one, unless its last is younger than every.
func (g *group) beats(s *Stream, every time.Duration, event func() []byte) (parts []part, next time.Duration, err error) {
	var left time.Duration
	slot, ok := g.lock(s, func() bool {
		left = every - time.Since(g.beat)
		return s.epoch == g.epoch && s.seq == g.seq && left <= 0
	})
	if !ok {
		return nil, 0, s.ended()
	}
	defer g.unlock(slot)
	if s.epoch != g.epoch {
		return nil, 0, nil
	}
	if s.seq == g.seq {
		if !slot {
			return nil, left, nil
		}
		if ok, err := g.add(s, false, 0, event()); !ok {
			return nil, 0, err
		}
		g.beat = time.Now()
	}
	to := g.beatsAfter(s.seq)
	for _, p := range g.log {
		if p.seq > s.seq && p.seq <= to {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		// A frame of the view comes next, which s is about to get.
		if s.late {
			return nil, 0, nil
		}
		s.late = true
		return nil, every, nil
	}
	return parts, max(time.Millisecond, every-time.Since(g.beat)), nil
}

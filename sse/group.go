package sse

import (
	"bytes"

	"github.com/klauspost/compress/zstd"

	"github.com/zweiundeins/lith/internal/share"
)

func init() {
	share.New = func(o any) share.Group { return newGroup(o.(Options)) }
	share.Offer = func(st any, src []byte, f *share.Frame) { st.(*Stream).offer(src, f) }
	share.Wrote = func(st any) (alone, shared bool) { return st.(*Stream).wrote() }
	share.Beat = func(st any, f *share.Frame) (bool, error) { return st.(*Stream).writeShared(f, nil) }
}

// A zstd stream refers back to what its decoder has seen, so streams can
// send the same compressed bytes only while their decoders hold the same
// history. A group is one zstd stream that many clients read. A client
// takes it up where the group begins a zstd frame, which refers to nothing
// before, and from then on its stream sends each of the group's parts, in
// order and without a gap. Any other write leaves the group: the stream
// ends the group's zstd frame for its client (endFrame) and goes on in
// frames of its own. So nothing of one stream enters the group's history,
// and the group's parts never follow bytes the group doesn't know.

var (
	// endFrame ends an open zstd frame: a raw block of no bytes, marked as
	// the last (RFC 8878, 3.1.1.2). The groups' frames have no checksum.
	endFrame = []byte{0x01, 0x00, 0x00}
	// emptyBlock is a raw block of no bytes that isn't the last. The
	// decoder keeps its history as it is.
	emptyBlock = []byte{0x00, 0x00, 0x00}
	// silence is the event of a heartbeat that the page never sees.
	silence = Comment("")
)

// maxRun bounds share.Frame.Run.
const maxRun = 4

// group compresses frames once for many streams (share.Group).
type group struct {
	opt   Options
	zstd  zstdKey
	enc   *zstd.Encoder // nil until the first frame, and once closed
	tier  tier          // what the group holds of its budget
	frame int           // the largest frame, in bytes of events
	buf   bytes.Buffer
	seq   uint64
	run   []share.Part // since the view's newest frame, which comes first
}

func newGroup(o Options) *group { return &group{opt: o} }

func (g *group) Compress(start bool, src []byte, more ...[]byte) *share.Frame {
	n := len(src)
	for _, e := range more {
		n += len(e)
	}
	if n > g.frame {
		g.frame = n
		if b := g.opt.Budget; b != nil && g.enc != nil && b.short(g.tier, Zstd, g.opt, n) {
			start = true // for a window that holds the frame
		}
	}
	g.buf.Reset()
	if start || g.enc == nil {
		start = true
		if !g.begin() {
			return nil
		}
	}
	if err := feed(g.enc, src, more); err != nil {
		g.Close()
		return nil
	}
	g.seq++
	p := share.Part{Src: src, Start: start, Bytes: bytes.Clone(g.buf.Bytes()), Events: n}
	// A stream that lacks the view's frame before this one has missed it.
	run := g.run
	if src != nil && len(run) > 0 && run[0].Src != nil {
		run = run[1:]
	}
	if start {
		run = nil
	}
	run = append(run[:len(run):len(run)], p)
	f := &share.Frame{Group: g, Seq: g.seq, Run: run[max(0, len(run)-maxRun):]}
	g.run = f.Run
	if src != nil {
		g.run = run[len(run)-1:]
	}
	return f
}

// feed compresses src and more together and flushes them.
func feed(enc *zstd.Encoder, src []byte, more [][]byte) error {
	if _, err := enc.Write(src); err != nil {
		return err
	}
	for _, e := range more {
		if _, err := enc.Write(e); err != nil {
			return err
		}
	}
	return enc.Flush()
}

// begin starts a zstd frame, with an encoder of the tier the budget gives
// the group's largest frame.
func (g *group) begin() bool {
	o := g.opt
	k := zstdKey{o.ZstdLevel, o.ZstdWindow, o.ZstdLowMemory}
	if b := o.Budget; b != nil {
		t, ok := b.group(g.tier, o, g.frame)
		if !ok {
			g.Close()
			return false
		}
		g.tier = t
		k.window, k.lowMem = t.window, t.lowMem
	}
	if k.level == 0 {
		k.level = zstd.SpeedFastest
	}
	if k.window == 0 {
		k.window = 19
	}
	if g.enc != nil && k == g.zstd {
		g.enc.Reset(&g.buf) // also in the middle of a frame: each stream ends its own
		return true
	}
	if g.enc != nil {
		g.zstd.put(g.enc)
		g.enc = nil
	}
	e, err := k.encoder(&g.buf)
	if err != nil {
		g.Close()
		return false
	}
	g.zstd, g.enc = k, e
	return true
}

func (g *group) Close() {
	if g.enc != nil {
		g.zstd.put(g.enc)
		g.enc = nil
	}
	if b := g.opt.Budget; b != nil {
		b.Hold(-g.tier.heap)
	}
	g.tier, g.buf, g.run = tier{}, bytes.Buffer{}, nil
}

// offered is a view's frame that the stream's next write may be.
type offered struct {
	src    []byte
	frame  *share.Frame // src compressed for a group, or nil
	writes int
	other  bool // a write was not src
}

func (s *Stream) offer(src []byte, f *share.Frame) { s.offered = offered{src: src, frame: f} }

func (s *Stream) wrote() (alone, shared bool) {
	o := s.offered
	s.offered = offered{}
	return o.writes == 1 && !o.other, s.group != nil
}

// take notes a write among those since the offer. It reports whether the
// write is the frame offered, compressed for a group: the very bytes, not
// ones that look the same.
func (o *offered) take(events [][]byte) bool {
	if o.src == nil {
		return false
	}
	o.writes++
	if len(events) != 1 || !same(events[0], o.src) {
		o.other = true
		return false
	}
	return o.frame != nil && o.writes == 1
}

func same(a, b []byte) bool { return len(a) > 0 && len(a) == len(b) && &a[0] == &b[0] }

// writeShared sends the parts of f that the client lacks. It reports false,
// and has written nothing, unless they are exactly the view's frame src,
// nil for none, and heartbeats, and the client's decoder can take them: it
// has all of the group's parts before them, or they begin a zstd frame.
func (s *Stream) writeShared(f *share.Frame, src []byte) (bool, error) {
	if s.err != nil {
		return true, s.err
	}
	if s.encoding != Zstd {
		return false, nil
	}
	i := -1
	if s.group == f.Group {
		if s.seq >= f.Seq {
			return false, nil
		}
		if lacks := f.Seq - s.seq; lacks <= uint64(len(f.Run)) {
			i = len(f.Run) - int(lacks)
		}
	}
	if i < 0 {
		if !f.Run[0].Start {
			return false, nil
		}
		i = 0
	}
	parts, found := f.Run[i:], src == nil
	for _, p := range parts {
		if p.Src == nil {
			continue
		}
		if found || !same(p.Src, src) {
			return false, nil
		}
		found = true
	}
	if !found {
		return false, nil
	}
	if s.ctx.Err() != nil {
		return true, s.ended()
	}
	chunks := make([][]byte, 0, 1+maxRun)
	if s.group != nil {
		if parts[0].Start {
			chunks = append(chunks, endFrame)
		}
	} else if !s.asleep {
		if err := s.giveBack(); err != nil {
			return true, s.fail(err)
		}
		chunks = append(chunks, s.buf.Bytes())
	}
	for _, p := range parts {
		s.in += int64(p.Events)
		s.frame = max(s.frame, p.Events)
		chunks = append(chunks, p.Bytes)
	}
	s.group, s.seq = f.Group, f.Seq
	err := s.transmit(chunks...)
	s.buf = bytes.Buffer{}
	return true, err
}

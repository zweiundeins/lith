package sse

import (
	"bytes"
	"io"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// Hibernate ends the stream's zstd frame and gives its encoder to a pool
// shared by streams, and its tier back to its budget, so that an idle
// stream holds neither. The next write takes an encoder from the pool and
// starts a new frame, without the history of the frames before; with a
// budget, of the tier the budget then allows, or in raw blocks while it
// allows none. A budget with BudgetOptions.Refuse keeps the least tier
// that holds the stream's frame booked for it, which its next write takes
// when no larger one fits.
// A Content-Encoding: zstd body may hold any number of frames one after
// another, and browsers decode them as one stream. Hibernate does nothing
// to a stream of another coding: a brotli or gzip body is a single
// stream, which cannot start over without its history.
func (s *Stream) Hibernate() error {
	if s.err != nil {
		return s.err
	}
	if s.encoding != Zstd || s.asleep && s.epoch == 0 {
		return nil
	}
	if s.ctx.Err() != nil {
		return s.ended()
	}
	if g := s.group; s.epoch != 0 { // back with the group's next zstd frame
		s.leave()
		s.wait(g)
		return s.send()
	}
	err := s.giveBack()
	if err != nil {
		return s.fail(err)
	}
	if s.buf.Len() > 0 {
		err = s.send(s.buf.Bytes())
	}
	s.buf = bytes.Buffer{}
	return err
}

// giveBack ends the stream's zstd frame in s.buf, gives its encoder to the
// pool and its tier to its budget, and leaves the stream asleep.
func (s *Stream) giveBack() error {
	e := s.enc.(*zstd.Encoder)
	s.buf.Reset()
	var err error
	if s.framed {
		err = e.Close()
	}
	if err == nil {
		s.zstd.put(e)
	}
	s.enc, s.asleep, s.framed = nil, true, false
	if b := s.opt.Budget; b != nil {
		s.tier = b.sleep(s.tier, s.opt, s.frame)
	}
	return err
}

// Ping writes events that only keep the stream open, such as a
// heartbeat, without waking a stream that hibernates: a zstd stream
// without an encoder sends them in a frame of raw blocks, and keeps its
// tier and its budget's booking as they are. Any other stream writes them
// as Write does.
func (s *Stream) Ping(events ...[]byte) error {
	if s.err != nil {
		return s.err
	}
	n := 0
	for _, e := range events {
		n += len(e)
	}
	if n == 0 {
		return nil
	}
	if s.epoch != 0 {
		s.leave() // one that waits for a group still does
	}
	if !s.asleep {
		return s.write(events, n)
	}
	if s.ctx.Err() != nil {
		return s.ended()
	}
	s.in += int64(n)
	return s.send(rawFrame(events, n)...)
}

// wake gives a zstd stream without an encoder one from the pool, of the
// tier its budget allows for its frames. It reports false when the budget
// has no room.
func (s *Stream) wake() (bool, error) {
	if b := s.opt.Budget; b != nil {
		t, ok := b.wake(s.tier, s.opt, s.frame, &s.seen)
		if !ok {
			return false, nil
		}
		s.tier, s.freed = t, b.freed.Load()
		s.low = b.short(t, Zstd, s.opt, s.frame)
		s.zstd.window, s.zstd.lowMem = t.window, t.lowMem
	}
	e, err := s.zstd.encoder(&s.buf)
	if err != nil {
		return false, err
	}
	s.enc, s.asleep = e, false
	return true, nil
}

// shrink moves a zstd stream to another tier when its budget asks: to a
// smaller one when a stream found no room, to one that holds its frames
// when its window is below them and room freed up. It ends the frame in
// s.buf and begins the next one there, with an encoder of the new tier, or
// with none when the budget, its limit lowered, has no room left: the
// stream then falls asleep (never with BudgetOptions.Refuse). Write calls
// it before it compresses.
func (s *Stream) shrink() error {
	b := s.opt.Budget
	if b == nil || s.tier.coding != Zstd {
		return nil
	}
	var t tier
	var ok bool
	switch {
	case b.starved.Load() != s.seen:
		t, ok = b.shrink(s.tier, s.opt, s.frame, &s.seen)
	case s.low && b.freed.Load() != s.freed:
		t, ok = b.lift(s.tier, s.opt, s.frame, &s.freed)
	}
	if !ok {
		return nil
	}
	s.tier = t
	s.low = b.short(t, Zstd, s.opt, s.frame)
	old := s.enc.(*zstd.Encoder)
	if s.framed {
		if err := old.Close(); err != nil {
			return err
		}
	}
	s.zstd.put(old)
	s.enc, s.framed = nil, false
	if t.coding == "" {
		s.asleep = true
		return nil
	}
	s.zstd.window, s.zstd.lowMem = t.window, t.lowMem
	e, err := s.zstd.encoder(&s.buf)
	if err != nil {
		return err
	}
	s.enc = e
	return nil
}

// zstdKey holds the settings of a zstd encoder. Encoders with the same
// settings share a pool.
type zstdKey struct {
	level  zstd.EncoderLevel
	window int // base 2 logarithm
	lowMem bool
}

// zstdPools hold the encoders of streams that hibernated or closed, by
// their settings, until a stream takes one or the garbage collector frees
// it.
var zstdPools sync.Map // zstdKey → *sync.Pool

// encoder returns an encoder that writes a new frame to w.
func (k zstdKey) encoder(w io.Writer) (*zstd.Encoder, error) {
	if p, ok := zstdPools.Load(k); ok {
		if e, ok := p.(*sync.Pool).Get().(*zstd.Encoder); ok {
			e.Reset(w)
			return e, nil
		}
	}
	return zstd.NewWriter(w,
		zstd.WithEncoderLevel(k.level),
		zstd.WithWindowSize(1<<k.window),
		zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(k.lowMem),
		zstd.WithEncoderCRC(false))
}

// put gives an encoder no stream uses any more to the pool.
func (k zstdKey) put(e *zstd.Encoder) {
	e.Reset(nil)
	p, _ := zstdPools.LoadOrStore(k, new(sync.Pool))
	p.(*sync.Pool).Put(e)
}

// brotliKey holds the settings of a brotli encoder, as zstdKey does.
type brotliKey struct {
	quality int
	window  int // base 2 logarithm
}

// brotliPools hold the encoders of brotli streams that closed.
var brotliPools sync.Map // brotliKey → *sync.Pool

// encoder returns an encoder that writes a new stream to w.
func (k brotliKey) encoder(w io.Writer) *brotli.Writer {
	if p, ok := brotliPools.Load(k); ok {
		if e, ok := p.(*sync.Pool).Get().(*brotli.Writer); ok {
			e.Reset(w)
			return e
		}
	}
	return brotli.NewWriterOptions(w, brotli.WriterOptions{Quality: k.quality, LGWin: k.window})
}

// put gives an encoder no stream uses any more to the pool.
func (k brotliKey) put(e *brotli.Writer) {
	e.Reset(nil)
	p, _ := brotliPools.LoadOrStore(k, new(sync.Pool))
	p.(*sync.Pool).Put(e)
}

// rawFrame is a zstd frame that holds n bytes of events as they are, in
// raw blocks (RFC 8878, 3.1.1): what a zstd stream without an encoder
// sends. It returns the frame in pieces, which refer to the events.
func rawFrame(events [][]byte, n int) [][]byte {
	const maxBlock = 128 << 10
	// A single segment: the content size is the window, and no block may
	// exceed it.
	hdr := []byte{0x28, 0xb5, 0x2f, 0xfd}
	switch {
	case n < 256:
		hdr = append(hdr, 0x20, byte(n))
	case n < 1<<16+256:
		m := n - 256
		hdr = append(hdr, 0x60, byte(m), byte(m>>8))
	default:
		hdr = append(hdr, 0xa0, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	}
	out := make([][]byte, 0, len(events)+2)
	i, j := 0, 0 // the event and the offset in it where the next block starts
	for left := n; left > 0; {
		size := min(left, maxBlock)
		left -= size
		h := uint32(size) << 3 // Raw_Block
		if left == 0 {
			h |= 1 // Last_Block
		}
		out = append(out, append(hdr, byte(h), byte(h>>8), byte(h>>16)))
		hdr = nil
		for size > 0 {
			k := min(size, len(events[i])-j)
			if k > 0 {
				out = append(out, events[i][j:j+k])
			}
			size -= k
			if j += k; j == len(events[i]) {
				i, j = i+1, 0
			}
		}
	}
	return out
}

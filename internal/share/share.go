// Package share connects live, which knows the frames that many streams
// send, with sse, which compresses such a frame once for all of them,
// without an API that apps see. Package sse sets the functions.
package share

// Group compresses the frames of one view for the streams that share it,
// as one zstd stream. Its methods are not safe for concurrent use.
type Group interface {
	// Compress compresses src, a view's frame, or a heartbeat when src is
	// nil, and then more. With start, at the group's first call, and when
	// src outgrows the group's window, the result begins a zstd frame, which
	// any stream can take up. It returns
	// nil when the group has no encoder for it.
	Compress(start bool, src []byte, more ...[]byte) *Frame
	// Close gives the encoder back to its pool and its budget.
	Close()
}

// Frame is what a group made of one call of Compress. It never changes.
type Frame struct {
	Group Group
	Seq   uint64 // counts the group's frames from 1
	// Run ends with this frame's own part. Before it come the parts a
	// stream may not have written yet although it has missed no frame of
	// the view: heartbeats, and the view's newest frame before a heartbeat.
	Run []Part
	// Ping is the number of the heartbeat in this frame, 0 for none.
	Ping int64
}

// Part is the compressed form of one call of Compress.
type Part struct {
	Src    []byte // the view's frame, nil for a heartbeat
	Start  bool   // begins a zstd frame
	Bytes  []byte // compressed
	Events int    // bytes of events
}

var (
	// New returns a group for streams with the options o (sse.Options),
	// without an encoder until its first Compress.
	New func(o any) Group
	// Offer tells the stream st (*sse.Stream), before a write, that src is
	// a view's frame, and f, unless it is nil, the same frame compressed
	// for a group. A Write of exactly src then sends f when the client's
	// decoder can take it, and else compresses src itself.
	Offer func(st any, src []byte, f *Frame)
	// Wrote ends an offer: it reports whether the stream has written src
	// and nothing else since, and whether it is now in step with a group.
	Wrote func(st any) (alone, shared bool)
	// Beat sends the heartbeats of f to a stream in step with its group,
	// and reports whether it is one.
	Beat func(st any, f *Frame) (ok bool, err error)
)

// Package share connects live, which knows the frames that many streams
// send, with sse, which compresses such a frame once for all of them,
// without an API that apps see. Package sse sets the functions.
package share

import "time"

// Group compresses a view's frames for the zstd streams that watch it
// (sse/group.go). It holds an encoder only while streams share it.
type Group interface {
	// Streams counts the streams that share the encoder and those that wait
	// for it, for tests.
	Streams() (joined, waiting int)
}

var (
	// New returns the group of a view for streams with the options o
	// (sse.Options). It takes min streams to share, and a stream that wrote
	// something else shares again after every of the view's frames.
	New func(o any, min, every int) Group
	// Offer tells the stream st (*sse.Stream) that src, if its next write is
	// src alone, is the n-th frame of g's view: 1, 2 and so on, or 0 for one
	// it does not share.
	Offer func(st any, g Group, n uint64, src []byte)
	// Recheck takes the stream st out of the group it shares or waits for
	// when watches says that it no longer watches that group's view.
	Recheck func(st any, watches func(Group) bool)
	// Beat sends a stream that shares an encoder the group's heartbeat,
	// which event makes when none is there yet, and returns when to call it
	// again. It returns 0 for a stream that needs a heartbeat of its own.
	Beat func(st any, every time.Duration, event func() []byte) (time.Duration, error)
)

package sse

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zweiundeins/lith/internal/shutdown"
)

// lateCtx reports its end only from its second Err, which puts the hub's stop
// exactly between Write's own check and the start of its send.
type lateCtx struct {
	context.Context
	checks atomic.Int32
}

func (c *lateCtx) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return c.Context.Err()
}

// TestShutdownAsWriteStartsKeepsEndFrame: a write that passed its check
// before the hub stopped goes out, and the end frame after it too, so the
// stream still sends its notices, Stopping's events and the reconnect.
func TestShutdownAsWriteStartsKeepsEndFrame(t *testing.T) {
	for _, enc := range []string{"", Zstd} {
		parent, cancel := context.WithCancelCause(t.Context())
		ctx := &lateCtx{Context: parent}
		ctx.checks.Store(-1) // Open checks the context too
		w := newRecorder()
		s, err := Open(w, request(ctx, enc), Options{})
		if err != nil {
			t.Fatal(err)
		}
		cancel(shutdown.ErrShutdown)
		ctx.checks.Store(0)
		_ = s.Write(Comment("y"))
		if err := s.CloseWith(Comment("last")); err != nil {
			t.Errorf("%q: CloseWith: %v", enc, err)
		}
		var body io.Reader = bytes.NewReader(w.bytes())
		if enc != "" {
			body = decoder(t, enc, w.bytes())
		}
		got, err := io.ReadAll(body)
		if err != nil || !bytes.HasSuffix(got, []byte(": last\n\n")) {
			t.Errorf("%q: the end frame is missing: got %q, %v", enc, got, err)
		}
	}
}

// replacedAt is a request context that ends right after its nth Err, for a
// newer stream, with s.abort run then unless the stream holds its lock.
type replacedAt struct {
	context.Context
	s      *Stream
	n      int32
	checks atomic.Int32
}

func (c *replacedAt) AfterFunc(func()) func() bool { return func() bool { return true } }

func (c *replacedAt) Err() error {
	n := c.checks.Add(1)
	if c.s == nil || n < c.n {
		return nil
	}
	if n > c.n {
		return shutdown.ErrReplaced
	}
	if c.s.mu.TryLock() {
		c.s.mu.Unlock()
		c.s.abort()
	} else {
		go c.s.abort()
	}
	return nil
}

// A write to a stalled client has endTimeout, not WriteTimeout, wherever in
// its start a newer stream replaces this one.
func TestReplacedAsWriteStartsBoundsIt(t *testing.T) {
	for n := range int32(2) {
		ctx := &replacedAt{Context: context.Background(), n: n + 1}
		w := newRecorder()
		s, err := Open(w, request(ctx, ""), Options{WriteTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		ctx.checks.Store(0)
		ctx.s = s
		w.stall(true)
		done := make(chan error, 1)
		go func() { done <- s.Write(Comment("x")) }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("replaced after check %d: a stalled write succeeded", n+1)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("replaced after check %d: the write keeps its full timeout", n+1)
			w.stall(false)
			<-done
		}
		s.Close()
	}
}

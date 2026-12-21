// Package shutdown lets live tell sse that a stream's context ends
// because the server ends the stream, while the client is still there.
package shutdown

import (
	"context"
	"errors"
	"fmt"
)

// The causes of a stream's context when the server ends the stream. It then
// ends cleanly where it can: a write under way has a moment to finish, Close
// sends the end of the compressed stream, and the response ends normally.
// Both wrap context.Canceled.
var (
	// ErrShutdown: the hub stops.
	ErrShutdown = fmt.Errorf("lith: shutting down: %w", context.Canceled)
	// ErrReplaced: a newer stream has the stream's ID.
	ErrReplaced = fmt.Errorf("lith: replaced by a newer stream: %w", context.Canceled)
)

// ByServer reports whether ctx ended with one of those causes.
func ByServer(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, ErrShutdown) || errors.Is(cause, ErrReplaced)
}

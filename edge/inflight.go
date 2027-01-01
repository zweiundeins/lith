package edge

import (
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/zweiundeins/lith/internal/clientkey"
)

// InFlight caps the requests being answered at once, open streams among
// them: each holds a connection, a goroutine and its memory, also while its
// body does not arrive or its client does not read. One value serves every
// handler that should share the caps. It refuses without reading the body.
//
//	busy := &edge.InFlight{Max: 1000, PerClient: 64}
//	h = busy.Handler(h) // outermost, but for the probes
type InFlight struct {
	// Max is how many requests all clients may have open; more get 503.
	// 0 is no cap.
	Max int
	// PerClient is how many requests one client, by ClientKey, may have
	// open; more get 429. Set it well over the cap on a client's streams:
	// people behind one address share it. An IPv6 /56 may have four times
	// as many, a /48 eight times. 0 is no cap.
	PerClient int

	mu      sync.Mutex
	open    int
	clients clientkey.Counts
}

func (f *InFlight) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := ClientKey(r)
		if code := f.take(client); code != 0 {
			if r.ContentLength != 0 {
				// Else the server waits for the body before it answers.
				_ = http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
				w.Header().Set("Connection", "close")
			}
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(code)
			return
		}
		defer f.release(client)
		next.ServeHTTP(w, r)
		drain(r)
	})
}

// drain reads the rest of a body that the handler left, such as one it
// refused. Over HTTP/1.1 net/http does the same after the handler, before
// it answers: here the request still counts while the body does not arrive.
func drain(r *http.Request) {
	if r.ProtoMajor != 1 || r.ContentLength == 0 || r.ContentLength > maxDrain || r.Header.Get("Expect") != "" {
		return // no body, or one net/http does not wait for
	}
	io.CopyN(io.Discard, r.Body, maxDrain)
}

// maxDrain is the longest rest of a body that net/http reads.
const maxDrain = 256 << 10

func (f *InFlight) take(client string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clients == nil {
		f.clients = clientkey.Counts{}
	}
	if f.Max > 0 && f.open >= f.Max {
		return http.StatusServiceUnavailable
	}
	if !f.clients.Take(client, f.PerClient) {
		return http.StatusTooManyRequests
	}
	f.open++
	return 0
}

func (f *InFlight) release(client string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open--
	f.clients.Release(client)
}

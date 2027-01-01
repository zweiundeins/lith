package live

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestHeadLeavesTheConnection: a proxy sends the next visitor's request on
// the connection of a HEAD, which must be over by then and hold no place.
func TestHeadLeavesTheConnection(t *testing.T) {
	h := start(t, Options{MaxStreams: 1})
	v := text("a", nil, func(context.Context, *sql.Tx) (string, error) { return "a", nil })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		if err := h.Serve(w, r, Spec{ID: "x", Client: "c", Views: []View{v}}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "page") })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(c, "HEAD /stream HTTP/1.1\r\nHost: x\r\n\r\nGET /page HTTP/1.1\r\nHost: x\r\n\r\n")
	br := bufio.NewReader(c)
	head, err := http.ReadResponse(br, &http.Request{Method: "HEAD"})
	if err != nil || head.StatusCode != http.StatusOK || head.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("HEAD: %v, %v", head, err)
	}
	page, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("the next request got no answer: %v", err)
	}
	if b, _ := io.ReadAll(page.Body); string(b) != "page" {
		t.Errorf("the next request got %q", b)
	}
	if h.HasStream("x") {
		t.Error("the HEAD holds a stream")
	}
}

// TestMaxStreamsPerSubscriber: the holder of a /48 gets eight clients'
// worth of streams, whatever /64s they come from, and another client its own.
func TestMaxStreamsPerSubscriber(t *testing.T) {
	h := start(t, Options{MaxStreams: 50, MaxStreamsPerClient: 2})
	v := text("a", nil, func(context.Context, *sql.Tx) (string, error) { return "a", nil })
	open := func(client string) (*client, bool) {
		c := serve(h, Spec{Client: client, Views: []View{v}}, "")
		waitFor(t, "a stream or a refusal", func() bool { return c.has(`<p id="a">a</p>`) || c.status() != 0 })
		return c, c.has(`<p id="a">a</p>`)
	}
	n := 0
	for i := range 30 {
		if _, ok := open(fmt.Sprintf("2001:db8:1:%x::/64", i*256)); ok {
			n++
		}
	}
	if n != 16 {
		t.Errorf("a /48 holds %d streams, want 16", n)
	}
	if _, ok := open("2001:db8:2:1::/64"); !ok {
		t.Error("another subscriber got none")
	}
}

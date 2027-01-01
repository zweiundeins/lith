package edge

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// serveBound serves h on a listener with BoundWrites.
func serveBound(t *testing.T, timeout time.Duration, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(BoundWrites(ln, timeout))
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

func dial(t *testing.T, addr, request string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestBoundWritesEndsAnUnreadAnswer: the write of an answer that its client
// does not read fails after the timeout, and one that keeps reading gets
// its whole answer, though that takes longer than the timeout.
func TestBoundWritesEndsAnUnreadAnswer(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 32<<20)
	failed := make(chan error, 2)
	addr := serveBound(t, 300*time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, err := w.Write(body)
		failed <- err
	}))
	dial(t, addr, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case err := <-failed:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the write ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write still waits for a client that does not read")
	}

	c := dial(t, addr, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	start, n, buf := time.Now(), 0, make([]byte, 1<<20)
	for {
		m, err := c.Read(buf)
		n += m
		if err != nil {
			break
		}
		time.Sleep(time.Duration(m) * 800 * time.Millisecond / time.Duration(len(body)))
	}
	if took := time.Since(start); n < len(body) || took < 400*time.Millisecond {
		t.Errorf("a slow reader got %d of %d bytes in %v", n, len(body), took)
	}
}

// TestBoundWritesKeepsADeadlineSet: a deadline from a handler goes first,
// and the connection's next answer has the listener's again.
func TestBoundWritesKeepsADeadlineSet(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &boundConn{Conn: a, timeout: 50 * time.Millisecond}
	c.SetWriteDeadline(time.Now().Add(400 * time.Millisecond))
	start := time.Now()
	if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) < 300*time.Millisecond {
		t.Errorf("with a deadline of 400 ms: %v after %v", err, time.Since(start))
	}
	c.SetWriteDeadline(time.Time{})
	start = time.Now()
	if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) > 300*time.Millisecond {
		t.Errorf("with the deadline cleared: %v after %v", err, time.Since(start))
	}
}

// TestInFlight: a client over its cap, or any over the cap for all, is
// refused at once, also while its body does not arrive, and a request that
// ended makes room.
func TestInFlight(t *testing.T) {
	hold, entered := make(chan struct{}), make(chan struct{}, 9)
	f := &InFlight{Max: 3, PerClient: 2}
	srv := httptest.NewServer(f.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-hold
	})))
	t.Cleanup(srv.Close) // after the connections, whose bodies never arrive
	addr := srv.Listener.Addr().String()
	open := func(client string) net.Conn {
		return dial(t, addr, "POST / HTTP/1.1\r\nHost: x\r\nX-Forwarded-For: "+client+"\r\nContent-Length: 100\r\n\r\n")
	}
	refused := func(client string, want int) {
		t.Helper()
		c := open(client)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%s: no answer: %v", client, err)
		}
		if res.StatusCode != want {
			t.Errorf("%s got %d, want %d", client, res.StatusCode, want)
		}
	}
	var held []net.Conn
	for range 2 {
		held = append(held, open("203.0.113.1"))
		<-entered
	}
	refused("203.0.113.1", http.StatusTooManyRequests)
	held = append(held, open("203.0.113.2"))
	<-entered
	refused("203.0.113.3", http.StatusServiceUnavailable)
	close(hold)
	for _, c := range held {
		io.WriteString(c, strings.Repeat("x", 100))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n, left := f.open, len(f.clients)
		f.mu.Unlock()
		if n == 0 && left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests and %d clients still count", n, left)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInFlightCountsAMissingBody: a request that its handler refused without
// reading the body counts while the server waits for that body.
func TestInFlightCountsAMissingBody(t *testing.T) {
	f := &InFlight{PerClient: 2}
	srv := httptest.NewUnstartedServer(f.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})))
	srv.Config.ReadTimeout = time.Second
	srv.Start()
	t.Cleanup(srv.Close)
	post := func(body string) net.Conn {
		return dial(t, srv.Listener.Addr().String(), "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\n"+body)
	}
	status := func(c net.Conn) int {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	a, b := post(""), post("")
	for range 200 {
		f.mu.Lock()
		n := f.open
		f.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := status(post("body")); got != http.StatusTooManyRequests {
		t.Errorf("a third request got %d, want 429", got)
	}
	if got := [2]int{status(a), status(b)}; got != [2]int{403, 403} {
		t.Errorf("the two without their bodies got %v after the timeout", got)
	}
	if got := status(post("body")); got != http.StatusForbidden {
		t.Errorf("a request after them got %d, want 403", got)
	}
}

// stuck is a client's connection that takes nothing until released.
type stuck struct {
	http.ResponseWriter
	writing chan int
	release chan struct{}
}

func (s *stuck) Write(p []byte) (int, error) {
	s.writing <- len(p)
	<-s.release
	return s.ResponseWriter.Write(p)
}

// TestCompressFreesTheEncoder: the encoder is back in its pool while the
// client takes the body.
func TestCompressFreesTheEncoder(t *testing.T) {
	for _, coding := range []string{"zstd", "br", "gzip"} {
		rec := httptest.NewRecorder()
		w := &stuck{rec, make(chan int), make(chan struct{})}
		var cw *compressWriter
		h := Compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cw = w.(*compressWriter)
			w.Header().Set("Content-Type", "text/html")
			w.Write(page)
		}))
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", coding)
		done := make(chan struct{})
		go func() { defer close(done); h.ServeHTTP(w, r) }()
		<-w.writing
		if cw.enc != nil {
			t.Errorf("%s: the encoder waits for the client", coding)
		}
		close(w.release)
		<-done
		if got := decode(t, coding, rec.Body.Bytes()); !bytes.Equal(got, page) {
			t.Errorf("%s: the body did not survive", coding)
		}
	}
}

// TestLimiterKeepsNoHeader: a bucket's key is a copy, not a part of the
// header it came from.
func TestLimiterKeepsNoHeader(t *testing.T) {
	header := strings.Repeat("x", 1<<20) + "key"
	key := header[1<<20:]
	l := NewLimiter(1, 1)
	l.Allow(key, 1, time.Now())
	for k := range l.buckets {
		if unsafe.StringData(k) == unsafe.StringData(key) {
			t.Error("the bucket keeps the whole header")
		}
	}
	id := strings.Repeat("a", sessionIDLen)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Cookie", "sid="+id)
	got, ok := Sessions{}.Get(r)
	if h := r.Header.Get("Cookie"); !ok || got != id || unsafe.StringData(got) == unsafe.StringData(h[4:]) {
		t.Errorf("the session id %q (%v) is a part of the Cookie header", got, ok)
	}
}

// TestLimiterCountsWideNetworks: whoever holds a /48 and takes a new /64
// for each request gets eight clients' worth.
func TestLimiterCountsWideNetworks(t *testing.T) {
	now := time.Now()
	for name, l := range map[string]*Limiter{"bucket": NewLimiter(0.001, 5), "window": NewWindow(5, time.Hour), "sliding": NewSliding(5, time.Hour)} {
		n := 0
		for i := range 2000 {
			if l.Allow(fmt.Sprintf("2001:db8:1:%x::/64", i*31), 1, now) {
				n++
			}
		}
		if n != 40 {
			t.Errorf("%s: a /48 got %d, want 40", name, n)
		}
		if l.Len() > 100 {
			t.Errorf("%s: %d buckets for refused requests", name, l.Len())
		}
		if !l.Allow("2001:db8:2:1::/64", 5, now) || l.Allow("2001:db8:2:1::/64", 1, now) {
			t.Errorf("%s: another client does not get its own 5", name)
		}
	}
}

// TestFormFilesAreDeleted: the temporary files of an upload go when the
// request ends, whichever middleware copied it.
func TestFormFilesAreDeleted(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "a.bin")
	part.Write(bytes.Repeat([]byte("x"), 100<<10))
	mw.Close()
	h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1); err != nil {
			t.Error(err)
		}
		if files, _ := os.ReadDir(os.Getenv("TMPDIR")); len(files) != 1 {
			t.Errorf("%d temporary files while the form is read, want 1", len(files))
		}
	}))
	h = Sessions{}.Handler(h)
	h = SecurityHeaders{CSP: DefaultCSP()}.Handler(h)
	h = NoProxies(LogRequests(nil, h))
	r := httptest.NewRequest("POST", "/", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	h.ServeHTTP(httptest.NewRecorder(), r)
	if files, _ := os.ReadDir(os.Getenv("TMPDIR")); len(files) != 0 {
		t.Errorf("%d temporary files left", len(files))
	}
}

func TestInherited(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	// Inherited closes the descriptor: give it one of its own.
	first := firstInherited
	defer func() { firstInherited = first }()
	firstInherited = int(f.Fd())
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("LISTEN_FDNAMES", "metrics")
	if got, err := Inherited("other"); got != nil || err != nil {
		t.Errorf("a name systemd did not pass: %v, %v", got, err)
	}
	got, err := Inherited("metrics")
	if err != nil || got == nil {
		t.Fatalf("the listener: %v, %v", got, err)
	}
	defer got.Close()
	if got.Addr().String() != ln.Addr().String() {
		t.Errorf("listens on %v, want %v", got.Addr(), ln.Addr())
	}
	if again, err := Inherited("metrics"); again != nil || err != nil {
		t.Errorf("taken twice: %v, %v", again, err)
	}
	t.Setenv("LISTEN_PID", "1")
	t.Setenv("LISTEN_FDNAMES", "metrics")
	if got, err := Inherited("metrics"); got != nil || err != nil {
		t.Errorf("another process's listener: %v, %v", got, err)
	}
}

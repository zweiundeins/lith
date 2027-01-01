package mail

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// TestEndlessReply: a server that never ends its greeting, or its answer to
// EHLO, costs a bounded amount of memory, not all there is.
func TestEndlessReply(t *testing.T) {
	for name, first := range map[string]string{"one line": "220 ", "many lines": "220 hi\r\n250-"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		sent := make(chan int, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			go io.Copy(io.Discard, c)
			n, _ := io.WriteString(c, first)
			chunk := strings.Repeat("x", 4<<10)
			if strings.HasSuffix(first, "-") {
				chunk += "\r\n250-"
			}
			for n < 64<<20 {
				m, err := io.WriteString(c, chunk)
				if n += m; err != nil {
					break
				}
			}
			sent <- n
		}()
		start := time.Now()
		err = SMTP{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, From: from, Timeout: 20 * time.Second}.Send(t.Context(), hello)
		if err == nil || !strings.Contains(err.Error(), "sent more than") || len(err.Error()) > 1000 {
			t.Errorf("%s: %.300v", name, err)
		}
		if n := <-sent; n >= 64<<20 || time.Since(start) > 10*time.Second {
			t.Errorf("%s: the server sent %d bytes in %v", name, n, time.Since(start))
		}
	}
}

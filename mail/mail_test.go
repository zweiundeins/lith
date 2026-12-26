package mail

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	netmail "net/mail"
	"net/textproto"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	from = netmail.Address{Name: "Gästebuch", Address: "hello@example.com"}
	at   = time.Unix(1_800_000_000, 0)
)

// read parses a message and returns its header and its leaf parts as
// "type: body", each with its Content-ID or file name.
func read(t *testing.T, b []byte) (netmail.Header, []string) {
	t.Helper()
	if s := strings.ReplaceAll(string(b), "\r\n", ""); strings.ContainsAny(s, "\r\n") {
		t.Errorf("a line does not end in CRLF: %q", b)
	}
	for l := range strings.SplitSeq(string(b), "\r\n") {
		if len(l) > 200 {
			t.Errorf("a line of %d bytes", len(l))
		}
	}
	msg, err := netmail.ReadMessage(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	var walk func(h textproto.MIMEHeader, r io.Reader)
	walk = func(h textproto.MIMEHeader, r io.Reader) {
		typ, params, err := mime.ParseMediaType(h.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(typ, "multipart/") {
			parts = append(parts, typ)
			mr := multipart.NewReader(r, params["boundary"])
			for {
				p, err := mr.NextRawPart()
				if err == io.EOF {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				walk(p.Header, p)
			}
		}
		if h.Get("Content-Transfer-Encoding") == "base64" {
			r = base64.NewDecoder(base64.StdEncoding, r)
		} else {
			r = quotedprintable.NewReader(r)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		_, d, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
		parts = append(parts, typ+h.Get("Content-ID")+d["filename"]+": "+strings.TrimSuffix(string(body), "\r\n"))
	}
	walk(textproto.MIMEHeader(msg.Header), msg.Body)
	return msg.Header, parts
}

func TestCompose(t *testing.T) {
	img := Inline{CID: "logo", Type: "image/png", Data: []byte("png")}
	pdf := File{Name: "Quittung für März.pdf", Type: "application/pdf", Data: []byte(strings.Repeat("pdf", 100))}
	big := strings.Repeat("pdf", 100)
	for name, c := range map[string]struct {
		m    Message
		want []string
	}{
		"text":  {Message{Text: "Grüsse\nAda"}, []string{"text/plain: Grüsse\r\nAda"}},
		"html":  {Message{Text: "t", HTML: "<p>ü</p>"}, []string{"multipart/alternative", "text/plain: t", "text/html: <p>ü</p>"}},
		"image": {Message{Text: "t", HTML: "h", Inlines: []Inline{img}}, []string{"multipart/related", "multipart/alternative", "text/plain: t", "text/html: h", "image/png<logo>: png"}},
		"file":  {Message{Text: "t", Files: []File{pdf}}, []string{"multipart/mixed", "text/plain: t", "application/pdfQuittung für März.pdf: " + big}},
		"all": {Message{Text: "t", HTML: "h", Inlines: []Inline{img}, Files: []File{pdf}},
			[]string{"multipart/mixed", "multipart/related", "multipart/alternative", "text/plain: t", "text/html: h", "image/png<logo>: png", "application/pdfQuittung für März.pdf: " + big}},
	} {
		c.m.To = "Ada <ada@example.com>"
		b, to, err := compose(from, c.m, at)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if to != "ada@example.com" {
			t.Errorf("%s: goes to %q", name, to)
		}
		if _, parts := read(t, b); !slices.Equal(parts, c.want) {
			t.Errorf("%s: parts %q, want %q", name, parts, c.want)
		}
	}
}

func TestHeaders(t *testing.T) {
	subject := strings.Repeat("Dein Anmeldelink für heute ", 8)
	b, _, err := compose(from, Message{ID: "abc", To: "ada@example.com", Subject: subject, Text: "t", ReplyTo: "Bob <bob@example.com>",
		Unsubscribe: "https://example.com/u/1?a=b", UnsubscribePost: true}, at)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := read(t, b)
	if s, err := new(mime.WordDecoder).DecodeHeader(h.Get("Subject")); err != nil || s != subject {
		t.Errorf("subject %q %v", s, err)
	}
	if a, err := h.AddressList("From"); err != nil || *a[0] != from {
		t.Errorf("from %v %v", a, err)
	}
	for k, want := range map[string]string{
		"To": "<ada@example.com>", "Reply-To": `"Bob" <bob@example.com>`, "Message-Id": "<abc@example.com>", "Auto-Submitted": "auto-generated",
		"List-Unsubscribe": "<https://example.com/u/1?a=b>", "List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
	} {
		if h.Get(k) != want {
			t.Errorf("%s: %q, want %q", k, h.Get(k), want)
		}
	}
	plain, _, _ := compose(from, Message{To: "a@example.com", Unsubscribe: "https://example.com/settings"}, at)
	if h, _ := read(t, plain); h.Get("List-Unsubscribe") == "" || h.Get("List-Unsubscribe-Post") != "" || len(h.Get("Message-Id")) < 30 {
		t.Errorf("headers %v", h)
	}
}

// TestInjection: nothing that becomes a header can add another one.
func TestInjection(t *testing.T) {
	bad := "x\r\nBcc: eve@example.com"
	for name, change := range map[string]func(*Message){
		"to":        func(m *Message) { m.To = "ada@example.com\r\nBcc: eve@example.com" },
		"to name":   func(m *Message) { m.To = "\"a\r\nBcc: eve@example.com\" <ada@example.com>" },
		"subject":   func(m *Message) { m.Subject = bad },
		"lone LF":   func(m *Message) { m.Subject = "x\nBcc: eve@example.com" },
		"id":        func(m *Message) { m.ID = bad },
		"reply-to":  func(m *Message) { m.ReplyTo = "bob@example.com\r\nBcc: eve@example.com" },
		"unsub":     func(m *Message) { m.Unsubscribe = "https://example.com/\r\nBcc: eve@example.com" },
		"unsub two": func(m *Message) { m.Unsubscribe = "https://example.com/>, <https://eve.example" },
		"http":      func(m *Message) { m.Unsubscribe = "http://example.com/" },
		"cid":       func(m *Message) { m.Inlines[0].CID = bad },
		"cid type":  func(m *Message) { m.Inlines[0].Type = "image/png\r\nBcc: eve@example.com" },
		"file":      func(m *Message) { m.Files[0].Name = bad },
		"file type": func(m *Message) { m.Files[0].Type = "a/b\r\nBcc: eve@example.com" },
		"no data":   func(m *Message) { m.Files[0].Data = nil },
	} {
		m := Message{To: "ada@example.com", Subject: "s", Text: "t", HTML: "h",
			Inlines: []Inline{{CID: "c", Type: "image/png", Data: []byte("x")}}, Files: []File{{Name: "f", Type: "a/b", Data: []byte("x")}}}
		if _, _, err := compose(from, m, at); err != nil {
			t.Fatal(err)
		}
		change(&m)
		if b, _, err := compose(from, m, at); err == nil {
			t.Errorf("%s went through:\n%s", name, b)
		}
		if err := (SMTP{Host: "127.0.0.1", Port: 1, From: from}).Send(t.Context(), m); !Permanent(err) {
			t.Errorf("%s: %v is not permanent", name, err)
		}
	}
}

// server is a fake SMTP server.
type server struct {
	answers  map[string]string // by command; "." answers the content
	starttls *tls.Config
	hangUp   bool // closes after it accepted the content
	silent   bool // never greets
}

// serve answers one session and returns the lines it read.
func (s server) serve(conn net.Conn) (lines []string) {
	defer func() { conn.Close() }()
	if s.silent {
		io.Copy(io.Discard, conn)
		return nil
	}
	tp := textproto.NewConn(conn)
	tp.PrintfLine("220 fake")
	answer := func(cmd, std string) {
		if a, ok := s.answers[cmd]; ok {
			std = a
		}
		tp.PrintfLine("%s", std)
	}
	data := false
	for {
		l, err := tp.ReadLine()
		if err != nil {
			return lines
		}
		lines = append(lines, l)
		if data {
			if l == "." {
				data = false
				answer(".", "250 queued")
				if s.hangUp {
					return lines
				}
			}
			continue
		}
		switch cmd := strings.ToUpper(strings.SplitN(l, " ", 2)[0]); cmd {
		case "EHLO":
			if _, encrypted := conn.(*tls.Conn); s.starttls != nil && !encrypted {
				tp.PrintfLine("250-fake\r\n250 STARTTLS")
			} else {
				tp.PrintfLine("250-fake\r\n250 AUTH PLAIN")
			}
		case "STARTTLS":
			tp.PrintfLine("220 go on")
			conn = tls.Server(conn, s.starttls)
			tp = textproto.NewConn(conn)
		case "AUTH":
			answer(cmd, "235 ok")
		case "DATA":
			_, refused := s.answers[cmd]
			data = !refused
			answer(cmd, "354 go on")
		case "QUIT":
			answer(cmd, "221 bye")
			return lines
		default:
			answer(cmd, "250 ok")
		}
	}
}

// listen runs s on a loopback port, encrypted from the start if implicit is
// set, and returns the port and what each session read.
func listen(t *testing.T, s server, implicit *tls.Config) (int, <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan []string, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if implicit != nil {
					conn = tls.Server(conn, implicit)
				}
				got <- s.serve(conn)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

// certificate returns a server's config for 127.0.0.1 and a client's that
// trusts it.
func certificate(t *testing.T) (srv, client *tls.Config) {
	t.Helper()
	h := httptest.NewTLSServer(nil)
	defer h.Close()
	roots := x509.NewCertPool()
	roots.AddCert(h.Certificate())
	return &tls.Config{Certificates: h.TLS.Certificates}, &tls.Config{RootCAs: roots}
}

var hello = Message{To: "Bob <bob@example.com>", Subject: "Hello", Text: "Text\n.\nafter a dot"}

func TestSMTP(t *testing.T) {
	srvTLS, clientTLS := certificate(t)
	for name, c := range map[string]struct {
		server server
		client *tls.Config
		secure bool
	}{
		"loopback": {},
		"starttls": {server: server{starttls: srvTLS}, client: clientTLS, secure: true},
	} {
		port, got := listen(t, c.server, nil)
		s := SMTP{Host: "127.0.0.1", Port: port, User: "ada", Password: "s3cret", From: from, tls: c.client}
		if err := s.Send(t.Context(), hello); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		lines := <-got
		for _, want := range []string{"AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00ada\x00s3cret")), "MAIL FROM:<hello@example.com>",
			"RCPT TO:<bob@example.com>", "Subject: Hello", "..", "after a dot", "QUIT"} {
			if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, want) }) {
				t.Errorf("%s: the server did not see %q in %q", name, want, lines)
			}
		}
		if slices.Contains(lines, "STARTTLS") != c.secure {
			t.Errorf("%s: %q", name, lines)
		}
	}

	// A certificate that the client does not trust ends the send.
	port, _ := listen(t, server{starttls: srvTLS}, nil)
	if err := (SMTP{Host: "127.0.0.1", Port: port, From: from}).Send(t.Context(), hello); err == nil || Permanent(err) {
		t.Errorf("an unknown certificate: %v", err)
	}
}

// TestPlaintext: beyond loopback, no mail goes over a connection without
// TLS unless Plaintext is set, and no password does even then.
func TestPlaintext(t *testing.T) {
	for _, c := range []struct {
		s    SMTP
		want string
	}{
		{SMTP{Host: "relay.example.com"}, "offers no STARTTLS"},
		{SMTP{Host: "relay.example.com", Plaintext: true, User: "ada", Password: "s3cret"}, "without TLS"},
		{SMTP{Host: "relay.example.com", Plaintext: true}, ""},
		{SMTP{Host: "::1", User: "ada", Password: "s3cret"}, ""},
	} {
		c.s.From = from
		client, srv := net.Pipe()
		got := make(chan []string, 1)
		go func() { got <- server{}.serve(srv) }()
		msg, to, _ := compose(from, hello, at)
		err := c.s.session(client, &tls.Config{}, to, msg)
		client.Close()
		lines := strings.Join(<-got, "\n")
		if (c.want == "") != (err == nil) || err != nil && (!strings.Contains(err.Error(), c.want) || Permanent(err) || strings.Contains(lines, "AUTH") || strings.Contains(lines, "MAIL")) {
			t.Errorf("%v: %v\n%s", c.s, err, lines)
		}
	}
}

// TestRefusals: only what the server says about this mail is permanent, and
// nothing after it accepted the mail is an error.
func TestRefusals(t *testing.T) {
	for _, c := range []struct {
		cmd, answer      string
		fails, permanent bool
	}{
		{"AUTH", "535 bad login", true, false},
		{"MAIL", "550 sender not yours", true, false},
		{"RCPT", "550 no such person", true, true},
		{"RCPT", "530 log in first", true, false},
		{"RCPT", "450 try later", true, false},
		{"RCPT", "550 5.1.1 no such person", true, true},
		{"RCPT", "550 5.1.8 your domain is unknown", true, false},
		{"RCPT", "554 5.7.1 relay access denied", true, false},
		{"RCPT", "550 Relaying denied", true, false},
		{"RCPT", "550 5.4.5 daily limit exceeded", true, false},
		{"DATA", "554 no", true, false},
		{".", "552 5.3.4 too large", true, true},
		{".", "550 5.6.0 bad content", true, true},
		{".", "554 5.7.1 blocked", true, false},
		{".", "552 too large", true, true},
		{".", "451 try later", true, false},
		{"QUIT", "500 what", false, false},
	} {
		port, _ := listen(t, server{answers: map[string]string{c.cmd: c.answer}}, nil)
		err := SMTP{Host: "127.0.0.1", Port: port, User: "ada", Password: "s3cret", From: from}.Send(t.Context(), hello)
		if (err != nil) != c.fails || Permanent(err) != c.permanent || err != nil && !strings.Contains(err.Error(), c.answer[4:]) {
			t.Errorf("%s %s: %v, permanent %v", c.cmd, c.answer, err, Permanent(err))
		}
	}
	port, _ := listen(t, server{hangUp: true}, nil)
	if err := (SMTP{Host: "127.0.0.1", Port: port, From: from}).Send(t.Context(), hello); err != nil {
		t.Errorf("hung up after it accepted the mail: %v", err)
	}
}

func TestSendEnds(t *testing.T) {
	port, _ := listen(t, server{silent: true}, nil)
	s := SMTP{Host: "127.0.0.1", Port: port, From: from, Timeout: 50 * time.Millisecond}
	if err := s.Send(t.Context(), hello); !errors.Is(err, context.DeadlineExceeded) || Permanent(err) {
		t.Errorf("a silent server: %v", err)
	}
	s.Timeout = 0
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := s.Send(ctx, hello); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled send: %v", err)
	}
}

func TestPasswordStaysOut(t *testing.T) {
	s := SMTP{Host: "smtp.example.com", Port: 587, User: "ada", Password: "s3cret"}
	var b strings.Builder
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		fmt.Fprintf(&b, f+f+"\n", s, &s)
	}
	if strings.Contains(b.String(), "s3cret") || !strings.Contains(b.String(), "smtp://ada@smtp.example.com:587") {
		t.Error(b.String())
	}
}

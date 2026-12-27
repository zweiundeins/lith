package mail

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/zweiundeins/lith/internal/mailaddr"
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
	hangUp   bool     // closes after it accepted the content
	silent   bool     // never greets
	mute     bool     // takes the content and never answers it
	cuts     bool     // takes the content and hangs up
	auth     string   // "PLAIN" if empty
	offers   []string // further extensions
	stops    string   // answers the content's first line with this and hangs up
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
			if s.stops != "" {
				tp.PrintfLine("%s", s.stops)
				return lines
			}
			if l == "." {
				data = false
				if s.mute {
					continue
				}
				if s.cuts {
					return lines
				}
				answer(".", "250 queued")
				if s.hangUp {
					return lines
				}
			}
			continue
		}
		switch cmd := strings.ToUpper(strings.SplitN(l, " ", 2)[0]); cmd {
		case "EHLO":
			tp.PrintfLine("250-fake")
			for _, e := range s.offers {
				tp.PrintfLine("250-%s", e)
			}
			if _, encrypted := conn.(*tls.Conn); s.starttls != nil && !encrypted {
				tp.PrintfLine("250 STARTTLS")
			} else {
				tp.PrintfLine("250 AUTH %s", cmp.Or(s.auth, "PLAIN"))
			}
		case "STARTTLS":
			tp.PrintfLine("220 go on")
			conn = tls.Server(conn, s.starttls)
			tp = textproto.NewConn(conn)
		case "AUTH":
			if s.auth == "LOGIN" {
				for _, prompt := range []string{"Username:", "Password:"} {
					tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte(prompt)))
					l, _ := tp.ReadLine()
					lines = append(lines, l)
				}
			}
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
		server   server
		client   *tls.Config
		secure   bool
		implicit *tls.Config
	}{
		"loopback":   {},
		"implicit":   {client: clientTLS, implicit: srvTLS},
		"unverified": {server: server{starttls: srvTLS}, secure: true},
		"starttls":   {server: server{starttls: srvTLS}, client: clientTLS, secure: true},
	} {
		port, got := listen(t, c.server, c.implicit)
		s := SMTP{Host: "127.0.0.1", Port: port, User: "ada", Password: "s3cret", From: from, tls: c.client, implicit: c.implicit != nil}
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
}

// TestCertificate: beyond loopback, a certificate has to verify, unless
// Plaintext is set, and a login needs a good one even then.
func TestCertificate(t *testing.T) {
	srvTLS, clientTLS := certificate(t) // for example.com
	old := srvTLS.Clone()
	old.MaxVersion = tls.VersionTLS11
	for name, c := range map[string]struct {
		s    SMTP
		srv  *tls.Config
		want string
	}{
		"good":                   {SMTP{User: "ada", tls: clientTLS}, srvTLS, ""},
		"another host":           {SMTP{Host: "example.org", tls: clientTLS}, srvTLS, "example.org"},
		"unknown":                {SMTP{}, srvTLS, "unknown authority"},
		"unknown, Plaintext":     {SMTP{Plaintext: true}, srvTLS, ""},
		"unknown, with a login":  {SMTP{Plaintext: true, User: "ada"}, srvTLS, "does not verify"},
		"good, Plaintext, login": {SMTP{Plaintext: true, User: "ada", tls: clientTLS}, srvTLS, ""},
		"TLS 1.1":                {SMTP{tls: clientTLS}, old, "version"},
	} {
		c.s.From, c.s.Host, c.s.answer = from, cmp.Or(c.s.Host, "example.com"), time.Minute
		port, _ := listen(t, server{starttls: c.srv}, nil)
		client, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		msg, to, _ := compose(from, hello, at)
		ses := &session{SMTP: c.s, conn: client, limit: time.NewTimer(time.Minute)}
		ses.configure()
		err = ses.send(to, msg)
		client.Close()
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLoginOnly(t *testing.T) {
	port, got := listen(t, server{auth: "LOGIN"}, nil)
	if err := (SMTP{Host: "127.0.0.1", Port: port, User: "ada", Password: "s3cret", From: from}).Send(t.Context(), hello); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(<-got, "\n")
	b64 := base64.StdEncoding.EncodeToString
	if !strings.Contains(lines, "AUTH LOGIN\n"+b64([]byte("ada"))+"\n"+b64([]byte("s3cret"))+"\n") {
		t.Error(lines)
	}
}

// TestAddresses: an address cannot leave the brackets of MAIL and RCPT, and
// a From that is none sends nothing.
func TestAddresses(t *testing.T) {
	for _, to := range []string{`"eve@evil.example> ORCPT=rfc822;x"@company.example`, `"a b"@x.example`, `"a\"b"@x.example`, `a@[x>y]`,
		`"eve@evil.example"@company.example`, "eve%evil.example@company.example", "evil.example!eve@company.example", `"a..b"@x.example`, "a@x..example"} {
		m := hello
		m.To = to
		if err := (SMTP{Host: "127.0.0.1", Port: 1, From: from}).Send(t.Context(), m); !Permanent(err) {
			t.Errorf("%s: %v", to, err)
		}
	}
	for _, a := range []string{"", "Board <a@b.ch>", "a@b.ch>\r\nRCPT TO:<eve@example.com", "board"} {
		port, got := listen(t, server{}, nil)
		err := SMTP{Host: "127.0.0.1", Port: port, From: netmail.Address{Address: a}}.Send(t.Context(), hello)
		if err == nil || Permanent(err) || !strings.Contains(err.Error(), "From") || len(got) != 0 {
			t.Errorf("From %q: %v", a, err)
		}
	}
	m := hello
	m.Subject = strings.Repeat("long ", 220)
	if _, _, err := compose(from, m, at); err == nil {
		t.Error("a line of 1100 bytes")
	}
}

// TestUnconfirmed: a server that takes the mail and does not answer is
// neither a refusal nor a server that is down.
func TestUnconfirmed(t *testing.T) {
	port, _ := listen(t, server{mute: true}, nil)
	err := SMTP{Host: "127.0.0.1", Port: port, From: from, answer: 50 * time.Millisecond}.Send(t.Context(), hello)
	if u, ok := errors.AsType[*Unconfirmed](err); !ok || u.HungUp || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
	port, _ = listen(t, server{cuts: true}, nil)
	err = SMTP{Host: "127.0.0.1", Port: port, From: from}.Send(t.Context(), hello)
	if u, ok := errors.AsType[*Unconfirmed](err); !ok || !u.HungUp || Permanent(err) {
		t.Errorf("hung up: %v", err)
	}
}

func TestLog(t *testing.T) {
	var b strings.Builder
	if err := (Log{slog.New(slog.NewTextHandler(&b, nil))}).Send(t.Context(), Message{To: "ada@example.com", Subject: "Sign in", Text: "https://example.com/in"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "ada@example.com") || !strings.Contains(b.String(), "https://example.com/in") {
		t.Error(b.String())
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
		ses := &session{SMTP: c.s, conn: client, limit: time.NewTimer(time.Minute)}
		ses.configure()
		err := ses.send(to, msg)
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
		{"RCPT", "550 Domain example.com has exceeded the max emails per hour (100/100 (100%)) allowed. Message discarded.", true, false},
		{"RCPT", "550 Daily sending quota exceeded", true, false},
		{"RCPT", "550 5.1.90 You've reached your daily limit for message recipients", true, false},
		{"RCPT", "550 JunkMail rejected - host [192.0.2.1] is in an RBL", true, false},
		{"RCPT", "550 SMTP AUTH is required for message submission", true, false},
		{"RCPT", "550 Sender verify failed", true, false},
		{"RCPT", "553 sorry, sender address rejected: not found", true, false},
		{"RCPT", "550 5.1.7 bad sender address", true, false},
		{"RCPT", "550 User unknown", true, true},
		{"RCPT", "550 Unrouteable address", true, true},
		{"RCPT", "550 Requested action not taken: mailbox unavailable", true, false}, // RFC 5321: also for a policy
		{"RCPT", "550 Too many invalid recipients", true, false},
		{"RCPT", "550 Your IP address 192.0.2.1 is blocked: reverse DNS not found", true, false},
		{"RCPT", "550 Your account has been disabled for sending", true, false},
		{"RCPT", "550 Unknown user or password, log in first", true, false},
		{".", "550 User unknown", true, false},
		{"RCPT", "550 5.2.1 mailbox disabled", true, true},
		{"RCPT", "501 malformed", true, true},
		{"RCPT", "421 closing down", true, false},
		{".", "554 5.2.252 SendAsDenied; not allowed to send as hello@example.com", true, false},
		{".", "554 5.2.0 SendAsDeniedException", true, false},
		{"RCPT", "550 5.4.5 daily limit exceeded", true, false},
		{"DATA", "554 no", true, false},
		{".", "552 5.3.4 too large", true, true},
		{".", "552 5.2.3 too large", true, true},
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
		_, deferred := errors.AsType[*Deferred](err)
		if want := c.fails && !c.permanent && c.cmd != "AUTH" && c.cmd != "MAIL" && c.answer[:3] != "421"; deferred != want {
			t.Errorf("%s %s: deferred %v", c.cmd, c.answer, deferred)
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

// TestGreeting: a container's name is none that a mail server takes.
func TestGreeting(t *testing.T) {
	v4 := &net.TCPAddr{IP: net.IPv4(172, 17, 0, 2), Port: 4711}
	for _, c := range []struct {
		set, host string
		local     net.Addr
		want      string
	}{
		{"", "tower.example.com", v4, "tower.example.com"},
		{"", "a2416e2148ce", v4, "[172.17.0.2]"},
		{"", "my_app.example.com", v4, "[172.17.0.2]"},
		{"", "", &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}, "[IPv6:2001:db8::1]"},
		{"mail.example.com", "a2416e2148ce", v4, "mail.example.com"},
		{"", "a2416e2148ce", &net.UnixAddr{}, "localhost"},
	} {
		if got := greeting(c.set, c.host, c.local); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
	port, got := listen(t, server{}, nil)
	if err := (SMTP{Host: "127.0.0.1", Port: port, From: from, Hello: "app.example.com"}).Send(t.Context(), hello); err != nil {
		t.Fatal(err)
	}
	if l := <-got; l[0] != "EHLO app.example.com" {
		t.Errorf("%q", l[0])
	}
}

// TestDomain: a domain that is not ASCII goes out in its xn-- form, in the
// envelope and the header.
func TestDomain(t *testing.T) {
	port, got := listen(t, server{}, nil)
	m := hello
	m.To = "Ada <ada@MÜLLER.example>"
	if err := (SMTP{Host: "127.0.0.1", Port: port, From: from}).Send(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(<-got, "\n")
	for _, want := range []string{"RCPT TO:<ada@xn--mller-kva.example>", `To: "Ada" <ada@xn--mller-kva.example>`} {
		if !strings.Contains(lines, want) {
			t.Errorf("no %q in\n%s", want, lines)
		}
	}
	m.To = "jürg@example.com"
	port, _ = listen(t, server{}, nil)
	if err := (SMTP{Host: "127.0.0.1", Port: port, From: from}).Send(t.Context(), m); !Permanent(err) {
		t.Errorf("a server without SMTPUTF8: %v", err)
	}
}

// TestUnwritable: the outbox can tell a mail that lith refused from one that
// a server did.
func TestUnwritable(t *testing.T) {
	port, _ := listen(t, server{answers: map[string]string{"RCPT": "550 no such person"}}, nil)
	for to, want := range map[string]bool{"bob@example.com": false, "bob": true, "a..b@example.com": true} {
		m := hello
		m.To = to
		err := SMTP{Host: "127.0.0.1", Port: port, From: from}.Send(t.Context(), m)
		if _, own := errors.AsType[*mailaddr.Unwritable](err); own != want || !Permanent(err) {
			t.Errorf("%s: %v", to, err)
		}
	}
}

// TestPasswordStaysOutOfJSON: a struct with the settings may be logged.
func TestPasswordStaysOutOfJSON(t *testing.T) {
	var b strings.Builder
	slog.New(slog.NewJSONHandler(&b, nil)).Info("config", "config", struct{ Mail SMTP }{SMTP{Host: "h", User: "ada", Password: "s3cret"}})
	if strings.Contains(b.String(), "s3cret") || !strings.Contains(b.String(), "ada@h") {
		t.Error(b.String())
	}
}

// TestStopsInContent: a server that hangs up before the end of a mail does
// not have it, and what it said before that counts.
func TestStopsInContent(t *testing.T) {
	srvTLS, clientTLS := certificate(t)
	m := hello
	m.Files = []File{{Name: "f", Type: "a/b", Data: make([]byte, 16<<20)}} // more than the sockets hold
	for _, implicit := range []*tls.Config{nil, srvTLS} {
		for _, c := range []struct {
			answer              string
			permanent, deferred bool
		}{
			{"552 5.3.4 too large", true, false},
			{"451 try later", false, true},
			{"421 closing down", false, false},
			{"250 queued", false, false},
		} {
			port, _ := listen(t, server{stops: c.answer}, implicit)
			err := SMTP{Host: "127.0.0.1", Port: port, From: from, tls: clientTLS, implicit: implicit != nil}.Send(t.Context(), m)
			_, deferred := errors.AsType[*Deferred](err)
			_, unconfirmed := errors.AsType[*Unconfirmed](err)
			if err == nil || Permanent(err) != c.permanent || deferred != c.deferred || unconfirmed {
				t.Errorf("%s, TLS %v: %T %v", c.answer, implicit != nil, err, err)
			}
		}
	}
}

// TestSize: a mail over the size that the server states is not uploaded.
func TestSize(t *testing.T) {
	m := hello
	m.ID = "abc"
	msg, _, err := compose(from, m, at)
	if err != nil {
		t.Fatal(err)
	}
	for size, fits := range map[string]bool{
		fmt.Sprintf("SIZE %d", len(msg)): true, fmt.Sprintf("SIZE %d", len(msg)-1): false,
		"SIZE": true, "SIZE 0": true, "SIZE large": true,
	} {
		port, got := listen(t, server{offers: []string{size}}, nil)
		err := SMTP{Host: "127.0.0.1", Port: port, From: from}.Send(t.Context(), m)
		if (err == nil) != fits || Permanent(err) == fits || slices.Contains(<-got, "DATA") != fits {
			t.Errorf("%s: %v", size, err)
		}
	}
}

// stalls is a connection that breaks once DATA has gone out.
type stalls struct {
	net.Conn
	data, broken bool
}

func (c *stalls) Write(b []byte) (int, error) {
	if c.broken = c.broken || c.data; c.broken {
		return 0, errors.New("broken")
	}
	c.data = string(b) == "DATA\r\n"
	return c.Conn.Write(b)
}

func (c *stalls) Read(b []byte) (int, error) {
	if c.broken {
		return 0, errors.New("broken")
	}
	return c.Conn.Read(b)
}

// TestUnsentContent: a short mail that never left the process is not one the
// server may have.
func TestUnsentContent(t *testing.T) {
	client, srv := net.Pipe()
	go server{}.serve(srv)
	defer client.Close()
	msg, to, _ := compose(from, hello, at)
	ses := &session{SMTP: SMTP{Host: "127.0.0.1", From: from, answer: time.Minute}, conn: &stalls{Conn: client}, limit: time.NewTimer(time.Minute)}
	ses.configure()
	err := ses.send(to, msg)
	if _, unconfirmed := errors.AsType[*Unconfirmed](err); err == nil || unconfirmed {
		t.Errorf("%T %v", err, err)
	}
}

func TestDefaultPort(t *testing.T) {
	if got := (SMTP{Host: "smtp.example.com", User: "ada"}).String(); got != "smtp://ada@smtp.example.com:587" {
		t.Error(got)
	}
}

// TestUTF8: a mail asks for SMTPUTF8 only if an address in it needs that, as
// a relay may be unable to pass such a mail on.
func TestUTF8(t *testing.T) {
	umlaut := from
	umlaut.Address = "jürg@example.com"
	for name, c := range map[string]struct {
		from        netmail.Address
		to, replyTo string
		want        string
	}{
		"ASCII":    {from, "Jürg <bob@müller.example>", "Jürg <bob@example.com>", "MAIL FROM:<hello@example.com>"},
		"to":       {from, "jürg@example.com", "", "MAIL FROM:<hello@example.com> BODY=8BITMIME SMTPUTF8"},
		"reply-to": {from, "bob@example.com", "jürg@example.com", "MAIL FROM:<hello@example.com> BODY=8BITMIME SMTPUTF8"},
		"from":     {umlaut, "bob@example.com", "", "MAIL FROM:<jürg@example.com> BODY=8BITMIME SMTPUTF8"},
	} {
		port, got := listen(t, server{offers: []string{"8BITMIME", "SMTPUTF8"}}, nil)
		m := Message{To: c.to, ReplyTo: c.replyTo, Subject: "Grüsse", Text: "ü", Files: []File{{Name: "ü", Type: "a/b", Data: []byte("ü")}}}
		if err := (SMTP{Host: "127.0.0.1", Port: port, From: c.from}).Send(t.Context(), m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if lines := <-got; !slices.Contains(lines, c.want) {
			t.Errorf("%s: %q", name, lines)
		}
	}
}

package mail

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zweiundeins/lith/internal/mailaddr"
)

const (
	// answerTimeout is how long the server may take to answer the finished
	// mail, which it may scan first. Giving up early means a second copy.
	answerTimeout = 3 * time.Minute
	quitTimeout   = 2 * time.Second
)

// SMTP sends over a connection of its own per mail, encrypted from the
// start on port 465 and with STARTTLS on any other. A server that offers no
// STARTTLS is an error, unless it is on a loopback address or Plaintext is
// set.
type SMTP struct {
	Host     string
	Port     int    // 587 if zero
	User     string // "" sends without a login
	Password string
	From     mail.Address
	// Timeout is for a send up to the end of its content, 30s if zero. The
	// server's answer to that may take three minutes more.
	Timeout time.Duration
	// Plaintext allows a server without STARTTLS, such as a relay on the
	// local network, or with a certificate that does not verify. A login
	// still needs TLS and a good certificate, or a loopback address.
	Plaintext bool
	// Hello is the name to greet the server with. If it is empty, that is
	// the machine's host name where that is a full domain name, and else, as
	// in most containers, the connection's own address.
	Hello string

	// For tests: the roots, TLS from the start on any port, answerTimeout.
	tls      *tls.Config
	implicit bool
	answer   time.Duration
}

// String names the server and the user, never the password.
func (s SMTP) String() string {
	return "smtp://" + s.User + "@" + net.JoinHostPort(s.Host, strconv.Itoa(cmp.Or(s.Port, 587)))
}

// GoString is String, so that %#v does not print the password either.
func (s SMTP) GoString() string { return s.String() }

// MarshalJSON keeps the password out of a struct that is logged as JSON.
func (s SMTP) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// LogValue keeps the password out of the log.
func (s SMTP) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Send delivers m. Once the server has accepted the mail Send returns nil,
// also when the connection breaks after that. What the server answers about
// this mail is a Refused or a Deferred, no answer to the finished mail an
// Unconfirmed, and anything else a plain error. An umlaut in a domain is sent
// in its xn-- form.
func (s SMTP) Send(ctx context.Context, m Message) error {
	var err error
	if s.From.Address, err = mailaddr.Clean(s.From.Address); err != nil {
		return fmt.Errorf("mail: From: %w", err)
	}
	msg, to, err := compose(s.From, m, time.Now())
	if err != nil {
		return &Refused{&mailaddr.Unwritable{Err: err}}
	}
	if s.Port == 0 {
		s.Port = 587
	}
	if s.Timeout <= 0 {
		s.Timeout = 30 * time.Second
	}
	if s.answer <= 0 {
		s.answer = answerTimeout
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := time.AfterFunc(s.Timeout, func() { cancel(context.DeadlineExceeded) })
	defer limit.Stop()

	c := &session{SMTP: s, limit: limit}
	c.configure()
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	c.secure = s.Port == 465 || s.implicit
	plain, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err == nil {
		defer plain.Close()
		c.conn = &cappedConn{Conn: plain, left: maxReplies}
		if c.secure {
			tc := tls.Client(c.conn, c.conf)
			c.conn, err = tc, tc.HandshakeContext(ctx)
		}
	}
	if err == nil {
		// Ends every read and write under way, at the timeout too.
		defer context.AfterFunc(ctx, func() { c.conn.SetDeadline(time.Unix(1, 0)) })()
		err = c.send(to, msg)
	}
	if u, ok := errors.AsType[*Unconfirmed](err); ok && ctx.Err() == nil {
		u.HungUp = true
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("mail: %w: %w", context.Cause(ctx), err)
	}
	return err
}

// maxReplies is how much a server may send in a session, the certificates
// of its TLS handshake included: net/smtp keeps a reply whole, whatever its
// length.
const maxReplies = 256 << 10

type cappedConn struct {
	net.Conn
	left int
}

func (c *cappedConn) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, fmt.Errorf("mail: the server sent more than %d KB", maxReplies>>10)
	}
	n, err := c.Conn.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}

// session is one connection and the mail it carries.
type session struct {
	SMTP
	conn    net.Conn
	conf    *tls.Config
	secure  bool        // the connection is encrypted
	trusted bool        // the server's certificate is good
	limit   *time.Timer // ends the session
}

// configure makes the TLS settings. Where no TLS at all would do, on
// loopback and with Plaintext, a certificate that does not verify will do
// too, but not for a login beyond loopback.
func (c *session) configure() {
	c.conf = &tls.Config{}
	if c.tls != nil {
		c.conf = c.tls.Clone()
	}
	c.conf.ServerName, c.conf.MinVersion = c.Host, tls.VersionTLS12
	c.conf.InsecureSkipVerify = c.Plaintext || loopback(c.Host)
	c.conf.VerifyConnection = func(cs tls.ConnectionState) error {
		o := x509.VerifyOptions{Roots: c.conf.RootCAs, DNSName: c.Host, Intermediates: x509.NewCertPool()}
		for _, cert := range cs.PeerCertificates[1:] {
			o.Intermediates.AddCert(cert)
		}
		_, err := cs.PeerCertificates[0].Verify(o)
		c.trusted = err == nil
		if c.conf.InsecureSkipVerify {
			return nil
		}
		return err
	}
}

func (s *session) send(to string, msg []byte) error {
	c, err := smtp.NewClient(s.conn, s.Host)
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	if err := c.Hello(greeting(s.Hello, host, s.conn.LocalAddr())); err != nil {
		return err
	}
	if !s.secure {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(s.conf); err != nil {
				return err
			}
			s.secure = true
		} else if !s.Plaintext && !loopback(s.Host) {
			return fmt.Errorf("mail: %s offers no STARTTLS", s.Host)
		}
	}
	if s.User != "" {
		if !loopback(s.Host) {
			if !s.secure {
				return fmt.Errorf("mail: no login at %s without TLS", s.Host)
			}
			if !s.trusted {
				return fmt.Errorf("mail: no login at %s, whose certificate does not verify", s.Host)
			}
		}
		if err := c.Auth(&auth{user: s.User, password: s.Password}); err != nil {
			return fmt.Errorf("mail: login: %w", err)
		}
	}
	if ok, _ := c.Extension("SMTPUTF8"); !ok && strings.ContainsFunc(to, func(r rune) bool { return r >= 0x80 }) {
		return &Refused{fmt.Errorf("mail: %s does not take %q, whose local part is not ASCII", s.Host, to)}
	}
	_, size := c.Extension("SIZE")
	if most, _ := strconv.Atoi(size); most > 0 && len(msg) > most {
		return &Refused{fmt.Errorf("mail: %d bytes are too large for %s, which takes %d", len(msg), s.Host, most)}
	}
	if err := mailFrom(c, s.From.Address, msg); err != nil {
		return fmt.Errorf("mail: sender: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return answered("recipient", err)
	}
	w, err := c.Data()
	if err != nil {
		return answered("data", err)
	}
	_, err = w.Write(msg)
	if err == nil {
		err = c.Text.W.Flush() // w.Close would drop its error
	}
	if err != nil {
		// Without the final dot the server does not have the mail, but it
		// may have said why it hung up.
		_, _, said := c.Text.ReadResponse(250)
		if _, ok := errors.AsType[*textproto.Error](said); ok {
			return answered("content", said)
		}
		return err
	}
	s.limit.Reset(s.answer)
	if err := w.Close(); err != nil {
		if _, ok := errors.AsType[*textproto.Error](err); ok {
			return answered("content", err)
		}
		return &Unconfirmed{Err: fmt.Errorf("mail: no answer to the finished mail: %w", err)}
	}
	s.limit.Reset(quitTimeout)
	c.Quit() // the server has the mail: an error here changes nothing
	return nil
}

// mailFrom sends MAIL. Client.Mail asks for SMTPUTF8 wherever it is offered,
// and a relay may then be unable to pass a plain mail on.
func mailFrom(c *smtp.Client, from string, msg []byte) error {
	if bytes.ContainsFunc(msg, func(r rune) bool { return r >= 0x80 }) {
		return c.Mail(from)
	}
	id, err := c.Text.Cmd("MAIL FROM:<%s>", from)
	if err != nil {
		return err
	}
	c.Text.StartResponse(id)
	defer c.Text.EndResponse(id)
	_, _, err = c.Text.ReadResponse(250)
	return err
}

// greeting is the name for EHLO. Servers refuse one that is no full domain
// name, such as a container's ID, and take an address instead (RFC 5321,
// section 4.1.3).
func greeting(set, host string, local net.Addr) string {
	if set != "" {
		return set
	}
	if fullName.MatchString(host) {
		return host
	}
	a, ok := local.(*net.TCPAddr)
	switch {
	case !ok:
		return "localhost"
	case a.IP.To4() != nil:
		return "[" + a.IP.String() + "]"
	}
	return "[IPv6:" + a.IP.String() + "]"
}

var fullName = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?\.)+[a-zA-Z][a-zA-Z0-9-]*[a-zA-Z0-9]$`)

// answered sorts a server's answer about this mail: a Refused if it is final,
// else a Deferred, or err itself when the server is closing down (421).
func answered(what string, err error) error {
	wrapped := fmt.Errorf("mail: %s: %w", what, err)
	tp, ok := errors.AsType[*textproto.Error](err)
	switch {
	case !ok || tp.Code == 421:
		return wrapped
	case final(what, tp):
		return &Refused{wrapped}
	}
	return &Deferred{wrapped}
}

var (
	enhanced = regexp.MustCompile(`^5\.\d{1,3}\.\d{1,3}\b`)
	// The codes of RFC 3463 and RFC 7505 that speak of this recipient, the
	// mail's size or its content.
	finalCode = regexp.MustCompile(`^5\.(1\.(1|2|3|6|10)|2\.[123]|3\.4|6\.\d{1,3})\b`)
	// What servers that send no such code say of a recipient or the size.
	unknownText = regexp.MustCompile(`(?i)no such|unrouteable|(unknown|invalid) (user|recipient|mailbox)\b|` +
		`\b(user|recipient|mailbox)\b.*\b(unknown|not found|not exist|doesn't exist|invalid)`)
	sizeText = regexp.MustCompile(`(?i)too (large|big)|size.*exceed|exceed.*size`)
	// An answer with one of these is about the sender, whatever else it says.
	senderText = regexp.MustCompile(`(?i)relay|sender|quota|block|black ?list|\bip\b|\bhost\b|dns|auth|password|too many`)
)

// final reports whether no retry would deliver this mail. A 5xx may also be
// about the sender, and so about every mail: in doubt it is not final.
func final(what string, e *textproto.Error) bool {
	if e.Code < 500 {
		return false
	}
	if enhanced.MatchString(e.Msg) {
		return finalCode.MatchString(e.Msg)
	}
	if senderText.MatchString(e.Msg) {
		return false
	}
	if what == "recipient" && (e.Code == 501 || e.Code == 555) {
		return true // malformed for this server
	}
	return e.Code >= 550 && e.Code <= 553 &&
		(sizeText.MatchString(e.Msg) || what == "recipient" && unknownText.MatchString(e.Msg))
}

// auth is AUTH PLAIN, or AUTH LOGIN at a server that offers only that. send
// has checked that the connection may carry the password.
type auth struct {
	user, password string
	login          []string // what LOGIN still has to answer
}

func (a *auth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !slices.Contains(server.Auth, "PLAIN") && slices.Contains(server.Auth, "LOGIN") {
		a.login = []string{a.user, a.password}
		return "LOGIN", nil, nil
	}
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.password), nil
}

func (a *auth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if len(a.login) == 0 {
		return nil, errors.New("mail: the server asked for more than the user and the password")
	}
	next := a.login[0]
	a.login = a.login[1:]
	return []byte(next), nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

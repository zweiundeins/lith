package mail

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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
	"time"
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

	// For tests: the roots, TLS from the start on any port, answerTimeout.
	tls      *tls.Config
	implicit bool
	answer   time.Duration
}

// String names the server and the user, never the password.
func (s SMTP) String() string {
	return "smtp://" + s.User + "@" + net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

// GoString is String, so that %#v does not print the password either.
func (s SMTP) GoString() string { return s.String() }

// LogValue keeps the password out of the log.
func (s SMTP) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Send delivers m. Once the server has accepted the mail Send returns nil,
// also when the connection breaks after that. What the server answers about
// this mail is a Refused or a Deferred, no answer to the finished mail an
// Unconfirmed, and anything else a plain error.
func (s SMTP) Send(ctx context.Context, m Message) error {
	if !addrSpec(s.From.Address) {
		return fmt.Errorf("mail: From is no address: %q", s.From.Address)
	}
	msg, to, err := compose(s.From, m, time.Now())
	if err != nil {
		return &Refused{err}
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
	if c.secure {
		c.conn, err = (&tls.Dialer{Config: c.conf}).DialContext(ctx, "tcp", addr)
	} else {
		c.conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err == nil {
		defer c.conn.Close()
		// Ends every read and write under way, at the timeout too.
		defer context.AfterFunc(ctx, func() { c.conn.SetDeadline(time.Unix(1, 0)) })()
		err = c.send(to, msg)
	}
	if u, ok := errors.AsType[*Unconfirmed](err); ok && ctx.Err() == nil {
		// The server hung up instead of answering, which RFC 5321 takes for
		// a mail not accepted.
		err = u.Err
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("mail: %w: %w", context.Cause(ctx), err)
	}
	return err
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
	if name, err := os.Hostname(); err == nil && name != "" {
		if err := c.Hello(name); err != nil {
			return err
		}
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
	if err := c.Mail(s.From.Address); err != nil {
		return fmt.Errorf("mail: sender: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return answered("recipient", err)
	}
	w, err := c.Data()
	if err != nil {
		return answered("data", err)
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	s.limit.Reset(s.answer)
	if err := w.Close(); err != nil {
		if _, ok := errors.AsType[*textproto.Error](err); ok {
			return answered("content", err)
		}
		return &Unconfirmed{fmt.Errorf("mail: no answer to the finished mail: %w", err)}
	}
	s.limit.Reset(quitTimeout)
	c.Quit() // the server has the mail: an error here changes nothing
	return nil
}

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

// final reports whether no retry would deliver this mail. A closed relay, a
// used-up quota, a blocked host or a refused sender also answers with a 5xx,
// to every mail there is, so a 5xx counts only if it speaks of this one. In
// doubt it is not final: a dead address costs some retries, the other
// mistake the whole queue.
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

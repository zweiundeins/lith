package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SMTP sends over a connection of its own per mail, encrypted from the
// start on port 465 and with STARTTLS on any other. A server that offers no
// STARTTLS is an error, unless it is on a loopback address or Plaintext is
// set.
type SMTP struct {
	Host     string
	Port     int
	User     string // "" sends without a login
	Password string
	From     mail.Address
	Timeout  time.Duration // of one whole send, 30s if zero
	// Plaintext allows a server without STARTTLS, such as a relay on the
	// local network. A login still needs TLS or a loopback address.
	Plaintext bool

	tls *tls.Config // tests: the roots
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
// also when the connection breaks after that.
func (s SMTP) Send(ctx context.Context, m Message) error {
	msg, to, err := compose(s.From, m, time.Now())
	if err != nil {
		return &Refused{err}
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conf := &tls.Config{}
	if s.tls != nil {
		conf = s.tls.Clone()
	}
	conf.ServerName, conf.MinVersion = s.Host, tls.VersionTLS12

	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	var conn net.Conn
	if s.Port == 465 {
		conn, err = (&tls.Dialer{Config: conf}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	// Ends every read and write under way, at the timeout too.
	defer context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })()

	if err := s.session(conn, conf, to, msg); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("mail: %w: %w", context.Cause(ctx), err)
		}
		return err
	}
	return nil
}

func (s SMTP) session(conn net.Conn, conf *tls.Config, to string, msg []byte) error {
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return err
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		if err := c.Hello(name); err != nil {
			return err
		}
	}
	secure := s.Port == 465
	if !secure {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(conf); err != nil {
				return err
			}
			secure = true
		} else if !s.Plaintext && !loopback(s.Host) {
			return fmt.Errorf("mail: %s offers no STARTTLS", s.Host)
		}
	}
	if s.User != "" {
		if !secure && !loopback(s.Host) {
			return fmt.Errorf("mail: no login at %s without TLS", s.Host)
		}
		if err := c.Auth(plainAuth{s.User, s.Password}); err != nil {
			return fmt.Errorf("mail: login: %w", err)
		}
	}
	if err := c.Mail(s.From.Address); err != nil {
		return fmt.Errorf("mail: sender: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return refusal("recipient", err)
	}
	w, err := c.Data()
	if err != nil {
		return refusal("data", err)
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return refusal("content", err)
	}
	c.Quit() // the server has the mail: an error here changes nothing
	return nil
}

// refusal makes a server's 5xx a Refused if it is about this mail. A closed
// relay, a used-up quota or a block of the sender also answers with a 5xx,
// to every mail there is, and those go out once it is settled.
func refusal(what string, err error) error {
	wrapped := fmt.Errorf("mail: %s: %w", what, err)
	if tp, ok := errors.AsType[*textproto.Error](err); ok && aboutMail(tp) {
		return &Refused{wrapped}
	}
	return wrapped
}

var enhanced = regexp.MustCompile(`^5\.(\d{1,3})\.(\d{1,3})\b`)

// aboutMail goes by the enhanced code of RFC 3463 if the server sends one:
// the recipient's address (5.1, but for .7 and .8, the sender's) or mailbox
// (5.2), the size (5.3.4) or the content (5.6). Without one, 550 to 553 say
// the same, unless the text speaks of relaying.
func aboutMail(e *textproto.Error) bool {
	if e.Code < 500 {
		return false
	}
	if m := enhanced.FindStringSubmatch(e.Msg); m != nil {
		switch m[1] {
		case "1":
			return m[2] != "7" && m[2] != "8"
		case "2", "6":
			return true
		case "3":
			return m[2] == "4"
		}
		return false
	}
	return e.Code >= 550 && e.Code <= 553 && !strings.Contains(strings.ToLower(e.Msg), "relay")
}

// plainAuth is AUTH PLAIN. session has checked that the connection may
// carry the password, by the same loopback as the rest of the package.
type plainAuth struct{ user, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.password), nil
}

func (plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("mail: the server asked for more than AUTH PLAIN")
	}
	return nil, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

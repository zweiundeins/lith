// Package mail writes a mail and sends it over SMTP. It uses only the
// standard library, keeps no queue and never retries: lith/mail/outbox does
// both, with this package as its sender.
//
//	s := mail.SMTP{Host: "smtp.example.com", Port: 587, User: "app", Password: pw,
//		From: netmail.Address{Name: "Guestbook", Address: "hello@example.com"}}
//	err := s.Send(ctx, mail.Message{To: "ada@example.com", Subject: "Welcome", Text: "Hello Ada"})
package mail

import (
	"context"
	"errors"
	"log/slog"
)

// Message is one mail, ready to send. Send refuses a line break in any
// field that becomes a header.
type Message struct {
	// ID is the local part of the Message-ID, ASCII, random if empty. A mail sent
	// again under the same ID can be recognised as a repeat.
	ID      string
	To      string
	Subject string
	// Text is the text part, lines separated by \n. Write it for itself:
	// it is what a client without HTML shows.
	Text    string
	HTML    string // "" for a mail of text only
	ReplyTo string
	// Unsubscribe is an https URL for the List-Unsubscribe header, "" for
	// none. With UnsubscribePost, mail providers may POST to it to opt the
	// recipient out in one click (RFC 8058): set it only when the URL
	// handles that POST. Providers offer the click only if the relay's DKIM
	// signature covers both List-Unsubscribe headers.
	Unsubscribe     string
	UnsubscribePost bool
	Inlines         []Inline // images the HTML shows by cid:
	Files           []File
}

// Inline is an image that travels in the mail, so it shows without the
// client loading anything.
type Inline struct {
	CID  string // without the angle brackets
	Type string // "image/png"
	Data []byte // not empty, or Send refuses the mail
}

// File is an attachment.
type File struct {
	Name string // the file name the client shows
	Type string // "application/pdf"
	Data []byte // not empty, or Send refuses the mail
}

// A Sender delivers a message. How it fails tells a queue what to do next:
// Refused gives the mail up, Deferred concerns this mail alone, Unconfirmed
// is to be retried late and seldom, and any other error means that the server
// cannot be used now.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// SenderFunc is a function as a Sender. For SMTP settings that change at
// run time, read them and build the SMTP in it.
type SenderFunc func(ctx context.Context, m Message) error

// Send calls f.
func (f SenderFunc) Send(ctx context.Context, m Message) error { return f(ctx, m) }

// Refused wraps the error of a mail that no retry would deliver: the server
// refused its recipient or its content for good, or Send could not write it.
// A refused login, sender address or relaying is no Refused, nor is a used-up
// quota: the mail goes out once that is settled.
type Refused struct{ Err error }

func (r *Refused) Error() string { return r.Err.Error() }

func (r *Refused) Unwrap() error { return r.Err }

// Deferred wraps the server's answer to a mail that it does not take now. The
// server works, so other mails may go through.
type Deferred struct{ Err error }

func (d *Deferred) Error() string { return d.Err.Error() }

func (d *Deferred) Unwrap() error { return d.Err }

// Unconfirmed wraps the error of a mail that was sent in full, but whose
// answer did not arrive in time: the server may have it, and a retry may deliver a
// second copy.
type Unconfirmed struct {
	Err error
	// HungUp is set if the server closed the connection instead of
	// answering. It should not have the mail then (RFC 5321), but a proxy
	// that runs out of patience before the server does looks the same.
	HungUp bool
}

func (u *Unconfirmed) Error() string { return u.Err.Error() }

func (u *Unconfirmed) Unwrap() error { return u.Err }

// Permanent reports whether err is or wraps a Refused.
func Permanent(err error) bool {
	_, ok := errors.AsType[*Refused](err)
	return ok
}

// Log writes each mail to the log instead of sending it, its text and the
// links in it included: for development only.
type Log struct{ Log *slog.Logger } // slog.Default() if nil

// Send logs m.
func (l Log) Send(ctx context.Context, m Message) error {
	log := l.Log
	if log == nil {
		log = slog.Default()
	}
	log.InfoContext(ctx, "mail", "to", m.To, "subject", m.Subject, "text", m.Text)
	return nil
}

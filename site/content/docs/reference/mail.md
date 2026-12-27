---
title: mail
headline: lith/mail: one mail over SMTP, with TLS
summary: Writes a mail and sends it over SMTP.
description: Reference for lith/mail: write a mail with text, HTML, images and attachments, and send it over SMTP with TLS, using only the standard library.
order: 10
---

Import path `github.com/zweiundeins/lith/mail`. Generated from the doc comments in [mail/](https://github.com/zweiundeins/lith/tree/main/mail).

It uses only the standard library, keeps no queue and never retries: lith/mail/outbox does both, with this package as its sender.

```go
s := mail.SMTP{Host: "smtp.example.com", Port: 587, User: "app", Password: pw,
	From: netmail.Address{Name: "Guestbook", Address: "hello@example.com"}}
err := s.Send(ctx, mail.Message{To: "ada@example.com", Subject: "Welcome", Text: "Hello Ada"})
```

## Functions

### func Permanent {#Permanent}

```go
func Permanent(err error) bool
```

Permanent reports whether err is or wraps a Refused.

## Types

### type Deferred {#Deferred}

```go
type Deferred struct{ Err error }
```

Deferred wraps the server's answer to a mail that it does not take now. The server works, so other mails may go through.

#### func (*Deferred) Error {#Deferred.Error}

```go
func (d *Deferred) Error() string
```

#### func (*Deferred) Unwrap {#Deferred.Unwrap}

```go
func (d *Deferred) Unwrap() error
```

### type File {#File}

```go
type File struct {
	Name string // the file name the client shows
	Type string // "application/pdf"
	Data []byte // not empty, or Send refuses the mail
}
```

File is an attachment.

### type Inline {#Inline}

```go
type Inline struct {
	CID  string // without the angle brackets
	Type string // "image/png"
	Data []byte // not empty, or Send refuses the mail
}
```

Inline is an image that travels in the mail, so it shows without the client loading anything.

### type Log {#Log}

```go
type Log struct{ Log *slog.Logger } // slog.Default() if nil
```

Log writes each mail to the log instead of sending it, its text and the links in it included: for development only.

#### func (Log) Send {#Log.Send}

```go
func (l Log) Send(ctx context.Context, m Message) error
```

Send logs m.

### type Message {#Message}

```go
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
```

Message is one mail, ready to send. Send refuses a line break in any field that becomes a header.

### type Refused {#Refused}

```go
type Refused struct{ Err error }
```

Refused wraps the error of a mail that no retry would deliver: the server refused its recipient or its content for good, or Send could not write it. A refused login, sender address or relaying is no Refused, nor is a used-up quota: the mail goes out once that is settled.

#### func (*Refused) Error {#Refused.Error}

```go
func (r *Refused) Error() string
```

#### func (*Refused) Unwrap {#Refused.Unwrap}

```go
func (r *Refused) Unwrap() error
```

### type SMTP {#SMTP}

```go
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

}
```

SMTP sends over a connection of its own per mail, encrypted from the start on port 465 and with STARTTLS on any other. A server that offers no STARTTLS is an error, unless it is on a loopback address or Plaintext is set.

#### func (SMTP) GoString {#SMTP.GoString}

```go
func (s SMTP) GoString() string
```

GoString is String, so that %#v does not print the password either.

#### func (SMTP) LogValue {#SMTP.LogValue}

```go
func (s SMTP) LogValue() slog.Value
```

LogValue keeps the password out of the log.

#### func (SMTP) MarshalJSON {#SMTP.MarshalJSON}

```go
func (s SMTP) MarshalJSON() ([]byte, error)
```

MarshalJSON keeps the password out of a struct that is logged as JSON.

#### func (SMTP) Send {#SMTP.Send}

```go
func (s SMTP) Send(ctx context.Context, m Message) error
```

Send delivers m. Once the server has accepted the mail Send returns nil, also when the connection breaks after that. What the server answers about this mail is a Refused or a Deferred, no answer to the finished mail an Unconfirmed, and anything else a plain error. An umlaut in a domain is sent in its xn-- form.

#### func (SMTP) String {#SMTP.String}

```go
func (s SMTP) String() string
```

String names the server and the user, never the password.

### type Sender {#Sender}

```go
type Sender interface {
	Send(ctx context.Context, m Message) error
}
```

A Sender delivers a message. How it fails tells a queue what to do next: Refused gives the mail up, Deferred concerns this mail alone, Unconfirmed is to be retried late and seldom, and any other error means that the server cannot be used now.

### type SenderFunc {#SenderFunc}

```go
type SenderFunc func(ctx context.Context, m Message) error
```

SenderFunc is a function as a Sender. For SMTP settings that change at run time, read them and build the SMTP in it.

#### func (SenderFunc) Send {#SenderFunc.Send}

```go
func (f SenderFunc) Send(ctx context.Context, m Message) error
```

Send calls f.

### type Unconfirmed {#Unconfirmed}

```go
type Unconfirmed struct {
	Err error
	// HungUp is set if the server closed the connection instead of
	// answering. It should not have the mail then (RFC 5321), but a proxy
	// that runs out of patience before the server does looks the same.
	HungUp bool
}
```

Unconfirmed wraps the error of a mail that was sent in full, but whose answer did not arrive in time: the server may have it, and a retry may deliver a second copy.

#### func (*Unconfirmed) Error {#Unconfirmed.Error}

```go
func (u *Unconfirmed) Error() string
```

#### func (*Unconfirmed) Unwrap {#Unconfirmed.Unwrap}

```go
func (u *Unconfirmed) Unwrap() error
```

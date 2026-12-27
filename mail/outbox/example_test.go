package outbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	netmail "net/mail"
	"time"

	"github.com/zweiundeins/lith/mail"
	"github.com/zweiundeins/lith/mail/outbox"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

// Invite adds a person to a board and mails them. The mail exists if and
// only if the invitation does.
type Invite struct {
	Board int64
	Email string
}

func (c Invite) Apply(tx *writer.Tx) error {
	if _, err := tx.Exec(`INSERT INTO invites (board, email) VALUES (?, ?)`, c.Board, c.Email); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = outbox.Queue(tx, outbox.Mail{To: c.Email, Kind: "invite", Data: data, Expires: time.Now().Add(72 * time.Hour)})
	return err
}

// render writes a mail as its row and the database stand now.
func render(ctx context.Context, q sqlite.Querier, m outbox.Mail) (mail.Message, error) {
	var c Invite
	if err := json.Unmarshal(m.Data, &c); err != nil {
		return mail.Message{}, err
	}
	var name string
	var open bool
	err := q.QueryRowContext(ctx, `SELECT name, EXISTS (SELECT 1 FROM invites WHERE board = b.id AND email = ?) FROM boards b WHERE id = ?`,
		c.Email, c.Board).Scan(&name, &open)
	if errors.Is(err, sql.ErrNoRows) {
		return mail.Message{}, outbox.Skip("the board was deleted")
	}
	if err != nil {
		return mail.Message{}, err
	}
	if !open {
		return mail.Message{}, outbox.Skip("the invitation was withdrawn")
	}
	return mail.Message{To: m.To, Subject: "Join " + name, Text: "You are invited to the board " + name + "."}, nil
}

// main starts the Outbox like any job, and waits for it before it closes the
// writer.
func ExampleNew() {
	run := func(ctx context.Context, db *sqlite.DB, w *writer.Writer, password string) error {
		box, err := outbox.New(db, w, outbox.Options{
			Sender: mail.SMTP{Host: "smtp.example.com", Port: 587, User: "board", Password: password,
				From: netmail.Address{Name: "Board", Address: "hello@example.com"}},
			Render: render,
			Limits: outbox.Limits{PerHour: 200, PerRecipientHour: 10},
		})
		if err != nil {
			return err
		}
		return box.Run(ctx)
	}
	_ = run
}

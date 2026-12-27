package tenants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/zweiundeins/lith/writer"

	"github.com/zweiundeins/lith/site/internal/docs/example/board"
)

// Shared names the shared database as a relay row's target. No account
// can be called that: SetPlan refuses it.
const Shared = "shared"

// CreateBoard creates a board in an account, and leaves the follow-up that
// counts it in the shared database.
type CreateBoard struct{ Account, Name string }

func (c CreateBoard) Validate() error { return board.CreateBoard{Name: c.Name}.Validate() }

func (c CreateBoard) Apply(tx *writer.Tx) error {
	if _, err := (board.CreateBoard{Name: c.Name}).Insert(tx); err != nil {
		return err
	}
	tx.Touch("boards")
	return Queue(tx, Shared, "board-created", BoardCreated{Account: c.Account})
}

// BoardCreated runs in the shared database.
type BoardCreated struct {
	Account string `json:"account"`
}

func (c BoardCreated) Apply(tx *writer.Tx) error {
	tx.Touch(Topic(c.Account, "plan"))
	_, err := tx.Exec(`UPDATE accounts SET boards = boards + 1 WHERE key = ?`, c.Account)
	return err
}

// Queue leaves a follow-up for target: its name and its fields as JSON.
func Queue(tx *writer.Tx, target, name string, cmd writer.Command) error {
	args, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	tx.Touch("relay")
	_, err = tx.Exec(`INSERT INTO relay (id, target, command, args)
		VALUES (max(?, (SELECT coalesce(max(id), 0) + 1 FROM relay)), ?, ?, ?)`,
		time.Now().UnixMicro(), target, name, string(args))
	return err
}

// Deliver runs a follow-up in its target, once per source and row.
type Deliver struct {
	Source string
	ID     int64
	Cmd    writer.Command
}

func (d Deliver) Apply(tx *writer.Tx) error {
	res, err := tx.Exec(`INSERT INTO relay_done (source, id) VALUES (?, ?) ON CONFLICT DO NOTHING`, d.Source, d.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err // 0: delivered before
	}
	var refusal *writer.Refusal
	if err := tx.Savepoint(d.Cmd.Apply); err != nil && !errors.As(err, &refusal) {
		return err // the row stays unsent, and the next pass tries again
	}
	return nil
}

// Relay is the job that carries follow-ups from the database that left
// them to their target.
type Relay struct {
	log  *slog.Logger
	wake chan struct{}

	mu      sync.Mutex
	sources []string // databases with new rows
}

// NewRelay returns a relay for the writers to wake.
func NewRelay(log *slog.Logger) *Relay {
	return &Relay{log: log, wake: make(chan struct{}, 1)}
}

// Committed wakes the job when a commit in source left a follow-up. It is
// for the writers' OnCommit and never blocks.
func (r *Relay) Committed(source string, topics []string) {
	if r == nil || !slices.Contains(topics, "relay") {
		return
	}
	r.mu.Lock()
	if !slices.Contains(r.sources, source) {
		r.sources = append(r.sources, source)
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run delivers until ctx ends: every database's rows at the start and once
// an hour, which finds those whose wake-up a crash lost, and a woken
// database's at once.
func (r *Relay) Run(ctx context.Context, a *App) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	r.passAll(ctx, a)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
			r.passAll(ctx, a)
		case <-r.wake:
			r.mu.Lock()
			sources := r.sources
			r.sources = nil
			r.mu.Unlock()
			for _, source := range sources {
				r.pass(ctx, a, source)
			}
		}
	}
}

func (r *Relay) passAll(ctx context.Context, a *App) {
	keys, err := a.keys(ctx, `SELECT key FROM accounts`)
	if err != nil {
		r.log.Error("relay: the accounts", "err", err)
	}
	for _, source := range append([]string{Shared}, keys...) {
		r.pass(ctx, a, source)
	}
}

// pass delivers a database's unsent rows by id. After a row fails, the
// later ones for its target wait for the next pass.
func (r *Relay) pass(ctx context.Context, a *App, source string) {
	rows, err := unsent(ctx, a, source)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, ErrErased) {
			r.log.Error("relay: unsent rows", "source", source, "err", err)
		}
		return
	}
	failed := map[string]bool{}
	for _, row := range rows {
		if failed[row.target] {
			continue
		}
		if err := deliver(ctx, a, source, row); err != nil {
			if ctx.Err() != nil {
				return
			}
			failed[row.target] = true
			r.log.Error("relay: a follow-up", "source", source, "target", row.target, "command", row.command, "id", row.id, "err", err)
		}
	}
}

// followUp makes a command from its name and its fields. Both stay as they
// are for good: a database closed for months may still hold such rows.
func followUp(name, args string) (writer.Command, error) {
	switch name {
	case "board-created":
		var c BoardCreated
		err := json.Unmarshal([]byte(args), &c)
		return c, err
	}
	return nil, fmt.Errorf("tenants: no follow-up is called %q", name)
}

// deliver runs a row's follow-up in its target, then marks the row sent. A
// crash between the two delivers it again, which Deliver ignores.
func deliver(ctx context.Context, a *App, source string, row relayRow) error {
	cmd, err := followUp(row.command, row.args)
	if err != nil {
		return err
	}
	err = a.Do(ctx, row.target, Deliver{Source: source, ID: row.id, Cmd: cmd})
	if err != nil && !errors.Is(err, ErrErased) {
		return err
	}
	return a.Do(ctx, source, markSent{id: row.id, at: time.Now()})
}

type relayRow struct {
	id                    int64
	target, command, args string
}

func unsent(ctx context.Context, a *App, source string) (out []relayRow, err error) {
	err = a.View(ctx, source, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, target, command, args FROM relay WHERE sent IS NULL ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r relayRow
			if err := rows.Scan(&r.id, &r.target, &r.command, &r.args); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

type markSent struct {
	id int64
	at time.Time
}

func (c markSent) Apply(tx *writer.Tx) error {
	_, err := tx.Exec(`UPDATE relay SET sent = ? WHERE id = ?`, c.at.Unix(), c.id)
	return err
}

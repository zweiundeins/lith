package tenants

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/zweiundeins/lith/live"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/sse"
	"github.com/zweiundeins/lith/writer"

	"github.com/zweiundeins/lith/site/internal/docs/example/board"
)

//go:embed migrations/*.sql
var sharedMigrations embed.FS

// App is an app with a shared database beside its accounts: one hub for
// both, and the relay that carries follow-ups between them.
type App struct {
	Hub      *live.Hub
	W        *writer.Writer // the shared database's
	Accounts *Accounts

	shared *sqlite.DB
	stop   context.CancelFunc
	jobs   sync.WaitGroup // the hub and the relay
}

// Start opens dir/shared.db, with the accounts in dir/accounts, and erases
// every account recorded as erased again. The relay starts after that, and
// the caller's server and other jobs do too.
func Start(ctx context.Context, dir string, log *slog.Logger) (*App, error) {
	m, err := fs.Sub(sharedMigrations, "migrations")
	if err != nil {
		return nil, err
	}
	accountsDir := filepath.Join(dir, "accounts")
	if err := os.MkdirAll(accountsDir, 0o700); err != nil {
		return nil, err
	}
	shared, err := sqlite.Open(ctx, filepath.Join(dir, "shared.db"), sqlite.Options{Migrations: m, Checkpoint: sqlite.CheckpointWriter})
	if err != nil {
		return nil, err
	}
	relay := NewRelay(log)
	hub := live.New(live.Options{Read: shared.R, Log: log})
	w, err := writer.New(shared, writer.Options{Log: log, OnCommit: func(topics []string) {
		hub.Changed(topics)
		relay.Committed(Shared, topics) // wakes the relay job
	}})
	if err != nil {
		return nil, errors.Join(err, shared.Close())
	}
	accounts := Open(accountsDir, 128, hub, relay, log)

	run, stop := context.WithCancel(context.Background())
	a := &App{Hub: hub, W: w, Accounts: accounts, shared: shared, stop: stop}
	go w.Run(context.Background()) // until Close
	if err := a.eraseRecorded(ctx); err != nil {
		return nil, errors.Join(err, a.Close())
	}
	a.jobs.Go(func() {
		if err := hub.Run(run); err != nil {
			log.Error("the hub did not start", "err", err)
		}
	})
	a.jobs.Go(func() { relay.Run(run, a) })
	return a, nil
}

// Close stops the hub and the relay, then closes the accounts and the
// shared database, each after its writer drained.
func (a *App) Close() error {
	a.stop()
	a.jobs.Wait()
	return errors.Join(a.Accounts.Close(), a.W.Close(), a.shared.Close())
}

// Do runs cmd in a database: an account's, or the shared one for Shared.
func (a *App) Do(ctx context.Context, name string, cmd writer.Command) error {
	if name == Shared {
		return a.W.Do(ctx, cmd)
	}
	return a.Accounts.Do(ctx, name, cmd)
}

// View reads a database in one transaction, named as in Do.
func (a *App) View(ctx context.Context, name string, fn func(*sql.Tx) error) error {
	if name == Shared {
		return a.shared.View(ctx, fn)
	}
	return a.Accounts.View(ctx, name, fn)
}

// Act runs a page's action once in the database its command writes.
func (a *App) Act(ctx context.Context, name string, act board.Act) error {
	cmd := writer.Once(act.Session+":"+act.Op, act)
	return a.Do(ctx, name, cmd)
}

// SetPlan gives an account its plan, a new account its row.
type SetPlan struct{ Account, Plan string }

func (c SetPlan) Apply(tx *writer.Tx) error {
	if !validKey(c.Account) || c.Account == Shared {
		return &writer.Refusal{Msg: "An account's name has lowercase letters, digits and dashes."}
	}
	res, err := tx.Exec(`INSERT INTO accounts (key, plan) SELECT ?1, ?2 WHERE NOT EXISTS (SELECT 1 FROM erased WHERE key = ?1)
		ON CONFLICT (key) DO UPDATE SET plan = excluded.plan`, c.Account, c.Plan)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return &writer.Refusal{Msg: "This account was erased."}
	}
	tx.Touch(Topic(c.Account, "plan"))
	return nil
}

// PlanView shows an account's plan, from the shared database, and how
// many boards it has, from its own.
func PlanView(accounts *Accounts, key string) live.View {
	return live.View{
		Key:    Topic(key, "plan"),
		Topics: []string{Topic(key, "plan"), Topic(key, "boards")},
		Render: func(ctx context.Context, tx *sql.Tx) (any, error) {
			var plan string
			if err := tx.QueryRowContext(ctx, `SELECT plan FROM accounts WHERE key = ?`, key).Scan(&plan); err != nil {
				return nil, err
			}
			var boards int
			err := accounts.View(ctx, key, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT count(*) FROM boards`).Scan(&boards)
			})
			if err != nil {
				return nil, err
			}
			return sse.PatchElements(fmt.Appendf(nil, `<p id="plan">%s: %d boards</p>`, html.EscapeString(plan), boards)), nil
		},
	}
}

// Erase erases an account for good. The shared database records it first,
// so that Start finishes what a crash cuts off and no later process opens
// the account again.
func (a *App) Erase(ctx context.Context, key string) error {
	if err := a.W.Do(ctx, RecordErasure{Account: key, At: time.Now()}); err != nil {
		return err
	}
	return a.Accounts.Erase(ctx, key)
}

// RecordErasure notes in the shared database that an account is erased.
type RecordErasure struct {
	Account string
	At      time.Time
}

func (c RecordErasure) Validate() error {
	if !validKey(c.Account) {
		return fmt.Errorf("tenants: %q is not an account", c.Account)
	}
	return nil
}

func (c RecordErasure) Apply(tx *writer.Tx) error {
	if _, err := tx.Exec(`INSERT INTO erased (key, at) VALUES (?, ?) ON CONFLICT DO NOTHING`, c.Account, c.At.Unix()); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM accounts WHERE key = ?`, c.Account)
	return err
}

// eraseRecorded erases every recorded account again: the denials ended
// with the last process, and a crash may have left files.
func (a *App) eraseRecorded(ctx context.Context) error {
	keys, err := a.keys(ctx, `SELECT key FROM erased`)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := a.Accounts.Erase(ctx, key); err != nil {
			return fmt.Errorf("tenants: erasing %s again: %w", key, err)
		}
	}
	return nil
}

// keys reads a list of account keys from the shared database.
func (a *App) keys(ctx context.Context, query string) (keys []string, err error) {
	err = a.shared.View(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			keys = append(keys, key)
		}
		return rows.Err()
	})
	return keys, err
}

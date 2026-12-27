package tenants_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zweiundeins/lith/writer"

	"github.com/zweiundeins/lith/site/internal/docs/example/board"
	"github.com/zweiundeins/lith/site/internal/docs/example/tenants"
)

func startApp(t *testing.T, dir string) *tenants.App {
	t.Helper()
	a, err := tenants.Start(t.Context(), dir, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func do(t *testing.T, a *tenants.App, name string, cmd writer.Command) {
	t.Helper()
	if err := a.Do(t.Context(), name, cmd); err != nil {
		t.Fatalf("%T in %s: %v", cmd, name, err)
	}
}

// number reads one number from a database.
func number(t *testing.T, a *tenants.App, name, query string, args ...any) (n int) {
	t.Helper()
	err := a.View(t.Context(), name, func(tx *sql.Tx) error { return tx.QueryRow(query, args...).Scan(&n) })
	if err != nil {
		t.Fatalf("%s in %s: %v", query, name, err)
	}
	return n
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

const (
	counted = `SELECT boards FROM accounts WHERE key = 'acme'`
	waiting = `SELECT count(*) FROM relay WHERE sent IS NULL`
)

// TestRelay: a board made in an account is counted in the shared database,
// once, also when its row is delivered twice.
func TestRelay(t *testing.T) {
	a := startApp(t, t.TempDir())
	defer a.Close()
	do(t, a, tenants.Shared, tenants.SetPlan{Account: "acme", Plan: "<b>Pro"})
	do(t, a, "acme", tenants.CreateBoard{Account: "acme", Name: "Launch"})
	do(t, a, "acme", tenants.CreateBoard{Account: "acme", Name: "Hiring"})
	wait(t, "two boards counted", func() bool {
		return number(t, a, tenants.Shared, counted) == 2 && number(t, a, "acme", waiting) == 0
	})
	do(t, a, "acme", writer.Func(func(tx *writer.Tx) error { // as if a crash came before they were marked
		tx.Touch("relay")
		_, err := tx.Exec(`UPDATE relay SET sent = NULL`)
		return err
	}))
	wait(t, "the second delivery", func() bool { return number(t, a, "acme", waiting) == 0 })
	if n := number(t, a, tenants.Shared, counted); n != 2 {
		t.Errorf("%d boards counted after a second delivery, want 2", n)
	}

	view := tenants.PlanView(a.Accounts, "acme")
	err := a.View(t.Context(), tenants.Shared, func(tx *sql.Tx) error {
		frame, err := view.Render(t.Context(), tx)
		if err == nil && !bytes.Contains(frame.([]byte), []byte(`&lt;b&gt;Pro: 2 boards`)) {
			t.Errorf("the plan's view: %s", frame)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

// TestRelayAtStart: a row whose wake-up a crash lost goes out when the next
// process starts.
func TestRelayAtStart(t *testing.T) {
	dir := t.TempDir()
	a := startApp(t, dir)
	do(t, a, tenants.Shared, tenants.SetPlan{Account: "acme", Plan: "Pro"})
	do(t, a, "acme", writer.Func(func(tx *writer.Tx) error {
		return tx.Untouched(tenants.CreateBoard{Account: "acme", Name: "Launch"}.Apply)
	}))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a = startApp(t, dir)
	defer a.Close()
	wait(t, "the board counted", func() bool { return number(t, a, tenants.Shared, counted) == 1 })
}

// TestRelayFailures: a row that fails holds up the later rows for its
// target and no others, and a follow-up that refuses counts as delivered.
func TestRelayFailures(t *testing.T) {
	a := startApp(t, t.TempDir())
	defer a.Close()
	do(t, a, tenants.Shared, tenants.SetPlan{Account: "acme", Plan: "Pro"})
	do(t, a, "acme", writer.Func(func(tx *writer.Tx) error {
		for _, row := range [][2]string{{"globex", "unknown"}, {"globex", "board-created"}, {tenants.Shared, "board-created"}} {
			if err := tenants.Queue(tx, row[0], row[1], tenants.BoardCreated{Account: "acme"}); err != nil {
				return err
			}
		}
		return nil
	}))
	wait(t, "the row for the shared database", func() bool { return number(t, a, "acme", waiting) == 2 })
	if n := number(t, a, tenants.Shared, counted); n != 1 {
		t.Errorf("%d boards counted, want 1", n)
	}

	refusing := tenants.Deliver{Source: "acme", ID: 1, Cmd: writer.Func(func(tx *writer.Tx) error {
		if _, err := tx.Exec(`UPDATE accounts SET boards = 9`); err != nil {
			return err
		}
		return &writer.Refusal{Msg: "No."}
	})}
	do(t, a, tenants.Shared, refusing)
	if n := number(t, a, tenants.Shared, `SELECT count(*) FROM relay_done WHERE id = 1`); n != 1 {
		t.Error("a refused follow-up was not recorded")
	}
	if n := number(t, a, tenants.Shared, counted); n != 1 {
		t.Errorf("a refused follow-up kept its change: %d boards", n)
	}
}

// TestErasuresRepeatedAtStart: Start erases every recorded account before
// the relay runs, so neither files that a crash left nor a late relay row
// bring one back.
func TestErasuresRepeatedAtStart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "accounts", "acme.db")
	a := startApp(t, dir)
	do(t, a, tenants.Shared, tenants.SetPlan{Account: "acme", Plan: "Pro"})
	do(t, a, "acme", tenants.CreateBoard{Account: "acme", Name: "Launch"})
	if err := a.Erase(t.Context(), "acme"); err != nil {
		t.Fatal(err)
	}
	do(t, a, tenants.Shared, writer.Func(func(tx *writer.Tx) error {
		return tx.Untouched(func(tx *writer.Tx) error {
			return tenants.Queue(tx, "acme", "board-created", tenants.BoardCreated{Account: "acme"})
		})
	}))
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("left by a crash"), 0o600); err != nil {
		t.Fatal(err)
	}

	a = startApp(t, dir)
	defer a.Close()
	wait(t, "the late row", func() bool { return number(t, a, tenants.Shared, waiting) == 0 })
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the erased account's file after a start: %v", err)
	}
	if err := a.Do(t.Context(), "acme", tenants.CreateBoard{Account: "acme", Name: "Back"}); !errors.Is(err, tenants.ErrErased) {
		t.Errorf("a command for an erased account: %v", err)
	}
	var refusal *writer.Refusal
	if err := a.Do(t.Context(), tenants.Shared, tenants.SetPlan{Account: "acme", Plan: "Pro"}); !errors.As(err, &refusal) {
		t.Errorf("a plan for an erased account: %v", err)
	}
	if err := a.Erase(t.Context(), "../etc"); err == nil {
		t.Error("a key that is no file name was recorded")
	}
}

// TestActInEitherDatabase: an action runs once in the database it names,
// and the tab's row there acks it.
func TestActInEitherDatabase(t *testing.T) {
	a := startApp(t, t.TempDir())
	defer a.Close()
	act := func(name, op string, cmd writer.Command) {
		t.Helper()
		for range 2 { // the second is a retry
			err := a.Act(t.Context(), name, board.Act{Session: "s", Tab: "t", Key: "k", Op: op, Cmd: cmd, At: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
		}
		err := a.View(t.Context(), name, func(tx *sql.Tx) error {
			state, err := board.Tab(context.Background(), tx, "s", "t")
			if got := state.Ops["k"]; got != (board.Ack{Op: op}) {
				t.Errorf("the tab's row in %s: %+v", name, state)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	act(tenants.Shared, "1", tenants.SetPlan{Account: "acme", Plan: "Pro"})
	act("acme", "2", tenants.CreateBoard{Account: "acme", Name: "Launch"})
	if n := number(t, a, "acme", `SELECT count(*) FROM boards`); n != 1 {
		t.Errorf("%d boards after a retry, want 1", n)
	}
}

// TestRelaySchema: both kinds of database have the relay's tables from the
// same file.
func TestRelaySchema(t *testing.T) {
	shared, err := os.ReadFile("migrations/002_relay.sql")
	if err != nil {
		t.Fatal(err)
	}
	account, err := os.ReadFile("../board/migrations/004_relay.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(shared, account) {
		t.Error("migrations/002_relay.sql and board/migrations/004_relay.sql differ")
	}
}

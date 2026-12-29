package lab

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"cutover/plan"
)

// Session is one transaction run by the rest of the system.
type Session struct {
	Statements []string `json:"statements"`
	HoldMs     int      `json:"hold_ms"`
	End        string   `json:"end" jsonschema:"enum=commit,enum=rollback"`
}

// Kill ends the migration process partway through an operation. Its stage then restarts.
type Kill struct {
	Stage     string `json:"stage" jsonschema:"enum=expand,enum=overlap,enum=contract"`
	Operation int    `json:"operation"`
	AfterMs   int    `json:"after_ms"`
}

// Attack is everything that happens besides the app and the migration.
type Attack struct {
	Name     string    `json:"name"`
	Why      string    `json:"why"`
	Setup    []string  `json:"setup"`
	Sessions []Session `json:"sessions"`
	Kills    []Kill    `json:"kills"`
	// KillSlow kills every operation once if it runs longer than 300 ms.
	KillSlow bool `json:"kill_slow,omitempty" jsonschema:"-"`
}

const (
	sessionGap = time.Second
	slowOp     = 300 * time.Millisecond
	maxHold    = 20 * time.Second
	controlFor = 12 * time.Second
)

// Check returns the attack with its statements re-printed, or why it is not allowed.
func (a Attack) Check() (Attack, error) {
	if len(a.Setup) > 5 || len(a.Sessions) > 6 || len(a.Kills) > 5 {
		return a, errors.New("at most 5 setup statements, 6 sessions and 5 kills")
	}
	out := a
	out.Setup, out.Sessions = nil, nil
	for _, s := range a.Setup {
		clean, err := plan.Traffic(s)
		if err != nil {
			return a, err
		}
		if !strings.HasPrefix(clean, "INSERT") {
			return a, fmt.Errorf("setup must be INSERT: %s", clean)
		}
		out.Setup = append(out.Setup, clean)
	}
	for _, s := range a.Sessions {
		if s.HoldMs < 0 || s.HoldMs > int(maxHold.Milliseconds()) || len(s.Statements) > 10 {
			return a, errors.New("a session holds for 0 to 20000 ms and has at most 10 statements")
		}
		clean := Session{HoldMs: s.HoldMs, End: s.End}
		for _, q := range s.Statements {
			c, err := plan.Traffic(q)
			if err != nil {
				return a, err
			}
			clean.Statements = append(clean.Statements, c)
		}
		out.Sessions = append(out.Sessions, clean)
	}
	return out, nil
}

// Checklist is the fixed set every plan must survive before the Attacker sees it.
func Checklist(c Case) []Attack {
	reader := func(hold time.Duration) []Session {
		var s []string
		for _, t := range c.Tables {
			s = append(s, "SELECT id FROM "+t+" LIMIT 1")
		}
		return []Session{{Statements: s, HoldMs: int(hold.Milliseconds()), End: "rollback"}}
	}
	return []Attack{
		{Name: "busy reports", Why: "Reports keep reading the tables for 3 s at a time.", Sessions: reader(3 * time.Second)},
		{Name: "crash and restart", Why: "The migration process is killed once in every slow operation.", Sessions: reader(3 * time.Second), KillSlow: true},
		{Name: "long transaction", Why: "A forgotten transaction stays open for 20 s.", Sessions: reader(maxHold)},
		{Name: "locked row", Why: "A slow job keeps one row locked for 20 s.", Sessions: []Session{{
			Statements: []string{fmt.Sprintf("SELECT id FROM %s WHERE id = %d FOR UPDATE", c.Old.Table, c.Rows-10)},
			HoldMs:     int(maxHold.Milliseconds()), End: "commit"}}},
	}
}

// runSessions closes inPlace once the first session has done its statements and is holding its locks.
func runSessions(ctx context.Context, conn *pgx.Conn, sessions []Session, inPlace chan<- struct{}) {
	var once sync.Once
	ready := func() { once.Do(func() { close(inPlace) }) }
	defer ready()
	wait := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	for ctx.Err() == nil && len(sessions) > 0 {
		for _, s := range sessions {
			if ctx.Err() != nil {
				return
			}
			// Errors are part of the attack: a real client would also carry on.
			_, _ = conn.Exec(ctx, "BEGIN")
			for _, q := range s.Statements {
				_, _ = conn.Exec(ctx, q)
			}
			ready()
			wait(time.Duration(s.HoldMs) * time.Millisecond)
			end := "ROLLBACK"
			if s.End == "commit" {
				end = "COMMIT"
			}
			_, _ = conn.Exec(ctx, end)
			wait(sessionGap)
		}
	}
}

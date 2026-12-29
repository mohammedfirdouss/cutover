package run

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// ErrConflict means someone else wrote to the run first. The writer must read again.
var ErrConflict = errors.New("the run has moved on")

// Store is what a worker needs. The local log and the website's HTTP client both provide it.
type Store interface {
	Waiting(ctx context.Context) (id string, err error) // oldest unfinished run, or ""
	Read(ctx context.Context, id string, after int) ([]Entry, error)
	Append(ctx context.Context, id string, after int, events ...Event) error
}

// Log is one SQLite file. Rows are only ever added.
type Log struct{ db *sql.DB }

func Open(path string) (*Log, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS events (
		run TEXT NOT NULL, seq INTEGER NOT NULL, at TEXT NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL,
		PRIMARY KEY (run, seq)) WITHOUT ROWID`)
	return &Log{db}, err
}

func (l *Log) Close() error { return l.db.Close() }

func (l *Log) Submit(ctx context.Context, q Queued) (string, error) {
	if err := q.apply(&State{}); err != nil {
		return "", err
	}
	id := time.Now().UTC().Format("20060102-150405-") + rand.Text()[:6]
	return id, l.Append(ctx, id, 0, q)
}

func (l *Log) Append(ctx context.Context, id string, after int, events ...Event) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq), 0) FROM events WHERE run = ?`, id).Scan(&last); err != nil {
		return err
	}
	if last != after {
		return fmt.Errorf("%w: at %d, not %d", ErrConflict, last, after)
	}
	for i, e := range events {
		body, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO events VALUES (?, ?, ?, ?, ?)`, id, after+i+1, time.Now().UTC().Format(time.RFC3339Nano), Kind(e), string(body)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (l *Log) Read(ctx context.Context, id string, after int) ([]Entry, error) {
	return l.Page(ctx, id, after, -1)
}

// Page reads at most limit events; a negative limit reads them all.
func (l *Log) Page(ctx context.Context, id string, after, limit int) ([]Entry, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT seq, at, kind, body FROM events WHERE run = ? AND seq > ? ORDER BY seq LIMIT ?`, id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		e := Entry{Run: id}
		var at, kind, body string
		if err := rows.Scan(&e.Seq, &at, &kind, &body); err != nil {
			return nil, err
		}
		if e.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		if e.Event, err = decode(kind, []byte(body)); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (l *Log) Waiting(ctx context.Context) (string, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT run FROM events GROUP BY run HAVING sum(kind = 'Finished') = 0 ORDER BY run LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Import stores a finished run from elsewhere, keeping its times. Importing it again does nothing.
func (l *Log) Import(ctx context.Context, id string, entries []Entry) error {
	if _, err := Fold(entries); err != nil {
		return err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entries {
		body, err := json.Marshal(e.Event)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO events VALUES (?, ?, ?, ?, ?)`, id, e.Seq, e.At.Format(time.RFC3339Nano), Kind(e.Event), string(body)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (l *Log) Unfinished(ctx context.Context) (n int, err error) {
	err = l.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT run FROM events GROUP BY run HAVING sum(kind = 'Finished') = 0)`).Scan(&n)
	return n, err
}

// Listed is one run in the page's list.
type Listed struct {
	ID       string   `json:"id"`
	Case     string   `json:"case"`
	Strategy Strategy `json:"strategy"`
	Outcome  *Outcome `json:"outcome"`
}

// Runs lists the newest runs first.
func (l *Log) Runs(ctx context.Context, limit int) ([]Listed, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT q.run, q.body, coalesce(f.body, '') FROM events q
		LEFT JOIN events f ON f.run = q.run AND f.kind = 'Finished' WHERE q.seq = 1 ORDER BY q.at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Listed{}
	for rows.Next() {
		var id, first, last string
		if err := rows.Scan(&id, &first, &last); err != nil {
			return nil, err
		}
		var q Queued
		if err := json.Unmarshal([]byte(first), &q); err != nil {
			return nil, err
		}
		it := Listed{ID: id, Case: q.Case, Strategy: q.Strategy}
		if last != "" {
			var f Finished
			if err := json.Unmarshal([]byte(last), &f); err != nil {
				return nil, err
			}
			it.Outcome = &f.Outcome
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

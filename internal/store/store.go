// Package store is the persistence layer. SQLite keeps the service runnable
// anywhere; the Store interface is what the rest of the code depends on, so
// Postgres is a drop-in replacement.
package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Subscription struct {
	UserID    string    `json:"user_id"`
	Plan      string    `json:"plan"`
	ExpiresAt time.Time `json:"expires_at"`
}

type Title struct {
	ID   string `json:"id"`
	Tier string `json:"tier"`
}

type Event struct {
	ID     string    `json:"id"`
	UserID string    `json:"user_id"`
	Title  string    `json:"title_id"`
	Kind   string    `json:"kind"`
	At     time.Time `json:"at"`
}

type Store interface {
	UpsertSubscription(ctx context.Context, s Subscription) error
	UpsertTitle(ctx context.Context, t Title) error
	Subscription(ctx context.Context, user string) (Subscription, bool, error)
	Title(ctx context.Context, id string) (Title, bool, error)
	InsertEvents(ctx context.Context, evs []Event) error
	InsertDeadLetter(ctx context.Context, ev Event, reason string) error
	CountEvents(ctx context.Context) (int, error)
	CountDeadLetters(ctx context.Context) (int, error)
	Ping(ctx context.Context) error
	Close() error
}

const schema = `
CREATE TABLE IF NOT EXISTS subscriptions (user_id TEXT PRIMARY KEY, plan TEXT NOT NULL, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS titles (id TEXT PRIMARY KEY, tier TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS play_events (id TEXT PRIMARY KEY, user_id TEXT NOT NULL, title_id TEXT NOT NULL, kind TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS ix_events_user_at ON play_events(user_id, at);
CREATE TABLE IF NOT EXISTS dead_letters (id TEXT PRIMARY KEY, payload TEXT NOT NULL, reason TEXT NOT NULL, at INTEGER NOT NULL);
`

type SQLite struct{ db *sql.DB }

// Open opens a database file (or ":memory:" via a shared-cache URI in tests).
func Open(dsn string) (*SQLite, error) {
	// Pragmas go in the DSN so every pooled connection gets them. Running
	// PRAGMA once would only configure the connection that happened to run it.
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return &SQLite{db: db}, nil
}

func (s *SQLite) Close() error                   { return s.db.Close() }
func (s *SQLite) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *SQLite) UpsertSubscription(ctx context.Context, x Subscription) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO subscriptions VALUES (?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET plan=excluded.plan, expires_at=excluded.expires_at`,
		x.UserID, x.Plan, x.ExpiresAt.Unix())
	return err
}

func (s *SQLite) UpsertTitle(ctx context.Context, t Title) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO titles VALUES (?,?)
		ON CONFLICT(id) DO UPDATE SET tier=excluded.tier`, t.ID, t.Tier)
	return err
}

func (s *SQLite) Subscription(ctx context.Context, user string) (Subscription, bool, error) {
	var x Subscription
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id, plan, expires_at FROM subscriptions WHERE user_id=?`, user).
		Scan(&x.UserID, &x.Plan, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return x, false, nil
	}
	x.ExpiresAt = time.Unix(exp, 0).UTC()
	return x, err == nil, err
}

func (s *SQLite) Title(ctx context.Context, id string) (Title, bool, error) {
	var t Title
	err := s.db.QueryRowContext(ctx, `SELECT id, tier FROM titles WHERE id=?`, id).Scan(&t.ID, &t.Tier)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	return t, err == nil, err
}

// InsertEvents writes a batch in one transaction. Duplicate ids are ignored,
// so a retried batch is safe (at-least-once delivery, idempotent writes).
func (s *SQLite) InsertEvents(ctx context.Context, evs []Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	st, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO play_events VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, e := range evs {
		if _, err := st.ExecContext(ctx, e.ID, e.UserID, e.Title, e.Kind, e.At.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLite) InsertDeadLetter(ctx context.Context, e Event, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO dead_letters VALUES (?,?,?,?)`,
		e.ID, e.UserID+"|"+e.Title+"|"+e.Kind, reason, time.Now().Unix())
	return err
}

func (s *SQLite) CountEvents(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM play_events`).Scan(&n)
	return
}

func (s *SQLite) CountDeadLetters(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dead_letters`).Scan(&n)
	return
}

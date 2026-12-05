package analysis

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	_ "modernc.org/sqlite"
)

type Ref struct {
	Source      string    `json:"source"`
	Fingerprint string    `json:"fingerprint"`
	StartsAt    time.Time `json:"startsAt"`
}

type Record struct {
	ID             string                `json:"id"`
	Owner          string                `json:"owner"`
	Refs           []Ref                 `json:"refs"`
	Scopes         []authorization.Scope `json:"scopes"`
	CreatedAt      time.Time             `json:"createdAt"`
	Status         string                `json:"status"`
	Report         *Report               `json:"report,omitempty"`
	Evidence       []Evidence            `json:"evidence,omitempty"`
	Plan           *Plan                 `json:"plan,omitempty"`
	FixAt          time.Time             `json:"fixAt,omitempty"`
	Investigations []Investigation       `json:"investigations,omitempty"`
}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS analyses (
		id TEXT PRIMARY KEY, owner TEXT NOT NULL, created INTEGER NOT NULL,
		status TEXT NOT NULL, body BLOB NOT NULL
	)`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec("UPDATE analyses SET status = 'interrupted' WHERE status = 'analyzing'"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec("UPDATE analyses SET status = 'unconfirmed' WHERE status = 'applying'"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Create(ctx context.Context, r Record) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO analyses VALUES (?, ?, ?, ?, ?)", r.ID, r.Owner, r.CreatedAt.Unix(), r.Status, body)
	return err
}

func (s *Store) Complete(ctx context.Context, r Record) error {
	_, err := s.Transition(ctx, r, "analyzing")
	return err
}

func (s *Store) Transition(ctx context.Context, r Record, previous string) (bool, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE analyses SET status = ?, body = ? WHERE id = ? AND status = ?", r.Status, body, r.ID, previous)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) Get(ctx context.Context, id, owner string) (Record, error) {
	var r Record
	var body []byte
	var status string
	if err := s.db.QueryRowContext(ctx, "SELECT status, body FROM analyses WHERE id = ? AND owner = ?", id, owner).Scan(&status, &body); err != nil {
		return r, err
	}
	err := json.Unmarshal(body, &r)
	r.Status = status
	return r, err
}

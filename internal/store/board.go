package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"birdie/internal/bus"
)

// The board has its own tables. An older birdie ignores them.
const boardSchema = `
CREATE TABLE IF NOT EXISTS board_roles (
	name    TEXT PRIMARY KEY,
	agent   TEXT NOT NULL,
	session TEXT NOT NULL,
	set_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS board_jobs (
	number          INTEGER PRIMARY KEY AUTOINCREMENT,
	title           TEXT NOT NULL,
	done_when       TEXT NOT NULL,
	owner           TEXT NOT NULL,
	state           TEXT NOT NULL,
	stands          TEXT NOT NULL,
	stands_at       INTEGER NOT NULL,
	stands_agent    TEXT NOT NULL,
	stands_session  TEXT NOT NULL,
	next            TEXT NOT NULL,
	waits_for       TEXT NOT NULL,
	target          TEXT NOT NULL,
	links           TEXT NOT NULL,
	repo            TEXT NOT NULL,
	created_at      INTEGER NOT NULL,
	created_agent   TEXT NOT NULL,
	created_session TEXT NOT NULL,
	updated_at      INTEGER NOT NULL,
	updated_agent   TEXT NOT NULL,
	updated_session TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS board_posts (
	number  INTEGER PRIMARY KEY AUTOINCREMENT,
	job     INTEGER NOT NULL,
	agent   TEXT NOT NULL,
	session TEXT NOT NULL,
	text    TEXT NOT NULL,
	auto    BOOLEAN NOT NULL,
	at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS board_posts_job ON board_posts(job, number);
CREATE TABLE IF NOT EXISTS board_decisions (
	number       INTEGER PRIMARY KEY AUTOINCREMENT,
	job          INTEGER NOT NULL,
	who_agent    TEXT NOT NULL,
	who_session  TEXT NOT NULL,
	text         TEXT NOT NULL,
	target       TEXT NOT NULL,
	conditions   TEXT NOT NULL,
	not_approved TEXT NOT NULL,
	message_id   TEXT NOT NULL,
	replaces     INTEGER NOT NULL,
	by_agent     TEXT NOT NULL,
	by_session   TEXT NOT NULL,
	at           INTEGER NOT NULL,
	said_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS board_decisions_job ON board_decisions(job, number);
`

const (
	jobFields = `title, done_when, owner, state, stands, stands_at, stands_agent, stands_session, next, waits_for, target, links, repo,
		created_at, created_agent, created_session, updated_at, updated_agent, updated_session`
	postFields     = `job, agent, session, text, auto, at`
	decisionFields = `job, who_agent, who_session, text, target, conditions, not_approved, message_id, replaces, by_agent, by_session, at, said_at`
)

func (s *SQLite) SetRole(ctx context.Context, r bus.Role) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO board_roles (name, agent, session, set_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET agent = excluded.agent, session = excluded.session, set_at = excluded.set_at`,
		r.Name, r.Agent, r.Session, r.SetAt.UnixMilli())
	return err
}

func (s *SQLite) DeleteRole(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM board_roles WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return bus.ErrNotFound
	}
	return nil
}

func (s *SQLite) Roles(ctx context.Context) ([]bus.Role, error) {
	return collect(func(r scanner) (bus.Role, error) {
		var role bus.Role
		var set int64
		err := r.Scan(&role.Name, &role.Agent, &role.Session, &set)
		role.SetAt = unixMilli(set)
		return role, err
	})(s.db.QueryContext(ctx, `SELECT name, agent, session, set_at FROM board_roles ORDER BY name`))
}

func jobValues(j bus.Job) ([]any, error) {
	waits, err := json.Marshal(j.WaitsFor)
	if err != nil {
		return nil, err
	}
	links, err := json.Marshal(j.Links)
	if err != nil {
		return nil, err
	}
	var stands int64
	if !j.StandsAt.IsZero() {
		stands = j.StandsAt.UnixMilli()
	}
	return []any{j.Title, j.DoneWhen, j.Owner, j.State, j.Stands, stands, j.StandsBy.Agent, j.StandsBy.Session, j.Next, string(waits), j.Target, string(links), j.Repo,
		j.Created.UnixMilli(), j.OpenedBy.Agent, j.OpenedBy.Session, j.Updated.UnixMilli(), j.UpdatedBy.Agent, j.UpdatedBy.Session}, nil
}

func (s *SQLite) CreateJob(ctx context.Context, j bus.Job, p bus.Post) (bus.Job, bus.Post, error) {
	values, err := jobValues(j)
	if err != nil {
		return j, p, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO board_jobs (`+jobFields+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, values...)
		if err != nil {
			return err
		}
		if j.Number, err = res.LastInsertId(); err != nil {
			return err
		}
		p.Job = j.Number
		return insertPost(ctx, tx, &p)
	})
	return j, p, err
}

func (s *SQLite) UpdateJob(ctx context.Context, j bus.Job, p bus.Post) (bus.Post, error) {
	values, err := jobValues(j)
	if err != nil {
		return p, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE board_jobs SET (`+jobFields+`) = (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) WHERE number = ?`,
			append(values, j.Number)...); err != nil {
			return err
		}
		return insertPost(ctx, tx, &p)
	})
	return p, err
}

func (s *SQLite) AddPost(ctx context.Context, p bus.Post) (bus.Post, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := insertPost(ctx, tx, &p); err != nil {
			return err
		}
		return touchJob(ctx, tx, p.Job, p.At)
	})
	return p, err
}

func (s *SQLite) AddDecision(ctx context.Context, d bus.Decision) (bus.Decision, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO board_decisions (`+decisionFields+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.Job, d.Who.Agent, d.Who.Session, d.Text, d.Target, d.Conditions, d.NotApproved, d.MessageID, d.Replaces, d.RecordedBy.Agent, d.RecordedBy.Session, d.At.UnixMilli(), d.Said.UnixMilli())
		if err != nil {
			return err
		}
		if d.Number, err = res.LastInsertId(); err != nil {
			return err
		}
		return touchJob(ctx, tx, d.Job, d.At)
	})
	return d, err
}

func insertPost(ctx context.Context, tx *sql.Tx, p *bus.Post) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO board_posts (`+postFields+`) VALUES (?, ?, ?, ?, ?, ?)`, p.Job, p.By.Agent, p.By.Session, p.Text, p.Auto, p.At.UnixMilli())
	if err != nil {
		return err
	}
	p.Number, err = res.LastInsertId()
	return err
}

func touchJob(ctx context.Context, tx *sql.Tx, job int64, at time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE board_jobs SET updated_at = MAX(updated_at, ?) WHERE number = ?`, at.UnixMilli(), job)
	return err
}

func (s *SQLite) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func scanJob(r scanner) (bus.Job, error) {
	var j bus.Job
	var waits, links string
	var stands, created, updated int64
	if err := r.Scan(&j.Number, &j.Title, &j.DoneWhen, &j.Owner, &j.State, &j.Stands, &stands, &j.StandsBy.Agent, &j.StandsBy.Session, &j.Next, &waits, &j.Target, &links, &j.Repo,
		&created, &j.OpenedBy.Agent, &j.OpenedBy.Session, &updated, &j.UpdatedBy.Agent, &j.UpdatedBy.Session); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return j, bus.ErrNotFound
		}
		return j, err
	}
	j.StandsAt, j.Created, j.Updated = unixMilli(stands), unixMilli(created), unixMilli(updated)
	return j, errors.Join(json.Unmarshal([]byte(waits), &j.WaitsFor), json.Unmarshal([]byte(links), &j.Links))
}

func (s *SQLite) Job(ctx context.Context, number int64) (bus.Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT number, `+jobFields+` FROM board_jobs WHERE number = ?`, number))
}

func (s *SQLite) Jobs(ctx context.Context) ([]bus.Job, error) {
	return collect(scanJob)(s.db.QueryContext(ctx, `SELECT number, `+jobFields+` FROM board_jobs ORDER BY updated_at DESC, number DESC`))
}

func (s *SQLite) Posts(ctx context.Context, job int64) ([]bus.Post, error) {
	return collect(func(r scanner) (bus.Post, error) {
		var p bus.Post
		var at int64
		err := r.Scan(&p.Number, &p.Job, &p.By.Agent, &p.By.Session, &p.Text, &p.Auto, &at)
		p.At = unixMilli(at)
		return p, err
	})(s.db.QueryContext(ctx, `SELECT number, `+postFields+` FROM board_posts WHERE ?1 = 0 OR job = ?1 ORDER BY number`, job))
}

func (s *SQLite) Decisions(ctx context.Context, job int64) ([]bus.Decision, error) {
	return collect(func(r scanner) (bus.Decision, error) {
		var d bus.Decision
		var at, said int64
		err := r.Scan(&d.Number, &d.Job, &d.Who.Agent, &d.Who.Session, &d.Text, &d.Target, &d.Conditions, &d.NotApproved, &d.MessageID, &d.Replaces, &d.RecordedBy.Agent, &d.RecordedBy.Session, &at, &said)
		d.At, d.Said = unixMilli(at), unixMilli(said)
		return d, err
	})(s.db.QueryContext(ctx, `SELECT number, `+decisionFields+` FROM board_decisions WHERE ?1 = 0 OR job = ?1 ORDER BY number`, job))
}

func (s *SQLite) OpenAsks(ctx context.Context, job int64, w bus.Writer) ([]bus.Message, error) {
	// One still queued hasn't been shown: a reply would settle it unseen.
	// Answered is judged as in SettleTelling: any later message back on the thread.
	return collect(scanMessage)(s.db.QueryContext(ctx, `SELECT `+msgCols+` FROM messages m
		WHERE m.recipient = ?1 AND m.to_session = ?2 AND m.status IN ('claimed', 'delivered')
			AND json_extract(m.meta, '$.`+bus.BoardRingKey+`') = ?3 AND json_extract(m.meta, '$.kind') = 'question'
			AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.thread_id = m.thread_id AND r.sender = m.recipient AND r.recipient = m.sender AND r.seq > m.seq
				AND (m.sender != m.recipient OR r.from_session != m.from_session))
		ORDER BY m.seq`, w.Agent, w.Session, strconv.FormatInt(job, 10)))
}

func collect[T any](scan func(scanner) (T, error)) func(*sql.Rows, error) ([]T, error) {
	return func(rows *sql.Rows, err error) ([]T, error) {
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []T{}
		for rows.Next() {
			v, err := scan(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}
}

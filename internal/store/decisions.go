package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"birdie/internal/bus"
)

// UpdateDecisionFormConfig reads and writes in one transaction so overlapping
// CLI changes cannot silently overwrite one another.
func (s *SQLite) UpdateDecisionFormConfig(ctx context.Context, key, value string, log *slog.Logger) (bus.DecisionFormConfig, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return bus.DecisionFormConfig{}, err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM state WHERE key = ?`, bus.DecisionFormKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		err = bus.ErrNotFound
	} else if err != nil {
		return bus.DecisionFormConfig{}, err
	}
	cfg, err := bus.ReadDecisionFormConfig(raw, err, log).WithSetting(key, value)
	if err != nil {
		return cfg, err
	}
	updated, err := json.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, bus.DecisionFormKey, string(updated)); err != nil {
		return cfg, err
	}
	return cfg, tx.Commit()
}

type DecisionFormDay struct {
	Date                        string
	Total, OK, Lint, Incomplete int
	Missing                     map[string]int
}

// ReadDecisionFormReport reads only timestamps and form metadata.
func ReadDecisionFormReport(ctx context.Context, path string, since, until time.Time, log *slog.Logger) ([]DecisionFormDay, error) {
	db, err := openReportDB(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	st := &SQLite{db: db}
	raw, err := st.GetState(ctx, bus.DecisionFormKey)
	cfg := bus.ReadDecisionFormConfig(raw, err, log)
	owners, err := json.Marshal(cfg.Owners)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT created_at, coalesce(json_extract(meta, '$.form'), ''),
			coalesce(json_extract(meta, '$.form_missing'), '')
		FROM messages
		WHERE recipient IN (SELECT value FROM json_each(?))
		  AND created_at >= ? AND created_at <= ?
		  AND json_extract(meta, '$.kind') = 'decision'
		  AND coalesce(json_extract(meta, '$.kind_source'), '') != 'prefix'`, string(owners), since.UnixMilli(), until.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	days := map[string]*DecisionFormDay{}
	for rows.Next() {
		var at int64
		var form, missing string
		if err := rows.Scan(&at, &form, &missing); err != nil {
			return nil, err
		}
		date := time.UnixMilli(at).UTC().Format(time.DateOnly)
		day := days[date]
		if day == nil {
			day = &DecisionFormDay{Date: date, Missing: map[string]int{}}
			days[date] = day
		}
		day.Total++
		switch form {
		case "ok":
			day.OK++
		case "lint":
			day.Lint++
		case "incomplete":
			day.Incomplete++
			for _, field := range bus.DecisionFormMissingFields(missing) {
				day.Missing[field]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]DecisionFormDay, 0, len(days))
	for _, day := range days {
		out = append(out, *day)
	}
	slices.SortFunc(out, func(a, b DecisionFormDay) int {
		return cmp.Compare(a.Date, b.Date)
	})
	return out, nil
}

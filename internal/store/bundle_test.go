package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"birdie/internal/bus"
)

// gateBefore is positionGate as it was before chats could be tagged.
func gateBefore(ctx context.Context, tx *sql.Tx, f bus.ClaimFilter, where string, args []any, now time.Time) (gate string, carry bool, err error) {
	var oldestHeld, oldestP3 sql.NullInt64
	var ready, p0 bool
	err = tx.QueryRowContext(ctx, `SELECT MIN(CASE WHEN m.priority IN (1, 3) THEN m.created_at END),
		MIN(CASE WHEN m.priority = 3 THEN m.created_at END),
		COALESCE(MAX(m.priority IN (-1, 0, 1)), 0),
		COALESCE(MAX(m.priority = 0), 0) FROM messages m WHERE`+where, args...).Scan(&oldestHeld, &oldestP3, &ready, &p0)
	if err != nil {
		return "", false, err
	}
	if p0 && f.Thread == "" {
		return "", true, nil
	}
	if (f.At == bus.Boundary || f.At == bus.Turn) && (ready || !oldestP3.Valid) {
		return "", false, nil
	}
	if f.At == bus.Turn && oldestP3.Int64 <= now.Add(-bus.HoldCeiling).UnixMilli() {
		return "", false, nil
	}
	if f.At == bus.Midturn && (!oldestHeld.Valid || oldestHeld.Int64 > now.Add(-bus.Valve).UnixMilli()) {
		return " AND m.priority IN (-1, 0)", false, nil
	}
	var lastRelease, lastDigest int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(released_at), 0),
		COALESCE(MAX(CASE WHEN digest THEN released_at END), 0)
		FROM inbox_releases WHERE recipient = ? AND session = ?`, f.Agent, f.Session).Scan(&lastRelease, &lastDigest)
	if err != nil {
		return "", false, err
	}
	if f.At == bus.Midturn {
		if lastRelease == 0 || lastRelease <= now.Add(-bus.Valve).UnixMilli() {
			return "", false, nil
		}
		return " AND m.priority IN (-1, 0)", false, nil
	}
	const holdP3 = " AND m.priority != 3"
	if f.At == bus.Turn {
		var activeAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT MAX(active_at) FROM sessions
			WHERE agent = ? AND id = ?`, f.Agent, f.Session).Scan(&activeAt)
		if err != nil {
			return "", false, err
		}
		warm := activeAt.Valid && activeAt.Int64 >= now.Add(-bus.CacheIdle).UnixMilli()
		ownerAge := now.Sub(f.OwnerAt)
		ownerWarm := f.Triage && !f.OwnerAt.IsZero() && ownerAge >= 0 && ownerAge <= bus.CacheIdle
		if !warm && !ownerWarm {
			if oldestP3.Int64 <= now.Add(-bus.IdleRelease).UnixMilli() {
				return "", false, nil
			}
			return holdP3, false, nil
		}
		cutoff := now.Add(-f.Digest).UnixMilli()
		if oldestP3.Int64 > cutoff || lastDigest > cutoff {
			return holdP3, false, nil
		}
		lastWarm := activeAt.Int64
		if ownerWarm && (!activeAt.Valid || f.OwnerAt.UnixMilli() > lastWarm) {
			lastWarm = f.OwnerAt.UnixMilli()
		}
		if f.Triage && (f.OwnerBusy || (ownerWarm && ownerAge < bus.QuietGap)) &&
			lastWarm > now.Add(-(bus.CacheIdle-bus.QuietGap)).UnixMilli() &&
			oldestP3.Int64 > now.Add(-bus.MaxDigest).UnixMilli() {
			return holdP3, false, nil
		}
		return "", false, nil
	}
	cutoff := now.Add(-bus.DigestEvery).UnixMilli()
	if lastDigest == 0 || lastDigest <= cutoff {
		if oldestP3.Int64 <= cutoff {
			return "", false, nil
		}
		var idle bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions
			WHERE agent = ? AND id = ? AND active_at <= ?)`, f.Agent, f.Session, now.Add(-bus.CacheIdle).UnixMilli()).Scan(&idle)
		if err != nil || idle {
			return "", false, err
		}
	}
	return holdP3, false, nil
}

func TestWithoutATagEveryChoiceIsAsBefore(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, now := t.Context(), time.Now().Truncate(time.Millisecond)
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO sessions (agent, id, name, cwd, tier, active_at, last_seen) VALUES ('bob', 'desk', '', '', 'push', 0, ?)`, now.UnixMilli())

	// One letter of every priority and age, or two of different ones, in every position, for a busy, an idle
	// and a cold chat.
	ages := []time.Duration{time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, 12 * time.Hour}
	type letter struct {
		priority int
		age      time.Duration
	}
	var letters []letter
	for _, priority := range []int{-1, 0, 1, 3} {
		for _, age := range ages {
			letters = append(letters, letter{priority, age})
		}
	}
	boxes := [][]letter{nil}
	for i, a := range letters {
		boxes = append(boxes, []letter{a})
		for _, b := range letters[i:] {
			if a.priority != b.priority {
				boxes = append(boxes, []letter{a, b})
			}
		}
	}
	gates, checked := map[string]bool{}, 0
	for _, box := range boxes {
		exec(`DELETE FROM messages`)
		for i, l := range box {
			exec(`INSERT INTO messages (id, thread_id, sender, recipient, to_session, content, status, created_at, priority)
				VALUES (?, 't', 'alice', 'bob', 'desk', 'x', 'queued', ?, ?)`, fmt.Sprint(i), now.Add(-l.age).UnixMilli(), l.priority)
		}
		for _, idle := range []time.Duration{0, 30 * time.Minute, 51 * time.Minute} {
			exec(`UPDATE sessions SET active_at = ?`, now.Add(-idle).UnixMilli())
			for _, released := range []time.Duration{0, 5 * time.Minute, 41 * time.Minute} {
				exec(`DELETE FROM inbox_releases`)
				if released > 0 {
					exec(`INSERT INTO inbox_releases (recipient, session, digest, released_at) VALUES ('bob', 'desk', 1, ?)`, now.Add(-released).UnixMilli())
				}
				for _, f := range []bus.ClaimFilter{
					{At: bus.Midturn}, {At: bus.Boundary}, {At: bus.Turn, Digest: bus.DigestEvery},
					{At: bus.Turn, Digest: bus.DigestEvery, Triage: true, OwnerAt: now.Add(-time.Minute)},
					{At: bus.Turn, Digest: bus.DigestEvery, Triage: true, OwnerBusy: true},
					{At: bus.Boundary, Thread: "t"},
					{At: bus.Boundary, Thread: "t", Bundle: time.Hour}, // a wait on a thread has no bundle
					{At: bus.Midturn, Bundle: time.Hour},               // nor has a running turn
				} {
					if (f.Thread != "" || f.Bundle > 0) && idle+released > 0 {
						continue // enough once
					}
					f.Agent, f.Session = "bob", "desk"
					where, args := inboxWhere(f, now)
					gate, carry, err := positionGate(ctx, tx, f, where, args, now)
					oldGate, oldCarry, oldErr := gateBefore(ctx, tx, f, where, args, now)
					if err != nil || oldErr != nil || gate != oldGate || carry != oldCarry {
						t.Fatalf("%v idle %v released %v %+v: %q %v %v, before %q %v %v", box, idle, released, f, gate, carry, err, oldGate, oldCarry, oldErr)
					}
					gates[gate], checked = true, checked+1
				}
			}
		}
	}
	if len(gates) != 3 || checked != 171*(9*5+3) {
		t.Errorf("%d cases found the gates %v, want all three", checked, gates)
	}
}

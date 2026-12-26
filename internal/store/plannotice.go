package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Nothing of a tenant whose plan ended is deleted unless every person in the team at that moment was
// sent the warning announcing it, at least EndedNoticeDays before (mayDelete, MAI-453). So it is
// kept for each person which warning reached them and when. Whoever has none, away as it was sent or
// new, is sent it at the job's next run, whatever happened in between.

// settingPlanNotice starts the key of the tenant's settings that hold the PlanNotices, each
// followed by its person's user id. They are the daemon's own, like settingLeaving's: no route shows
// or changes them.
const settingPlanNotice = "plan_notice."

// RefusedNoticeDays is how long past its planned day a deletion waits for a member whose address
// refuses the warning for the moment, a full mailbox for one: not for ever.
const RefusedNoticeDays = 14

// PlanNotice is what is known of the end-of-plan warnings to one member.
type PlanNotice struct {
	End     int64 `json:"end"`               // when the plan ended that it is about
	Warning int   `json:"warning,omitempty"` // the latest warning that reached them, 0 for none
	At      int64 `json:"at,omitempty"`      // when it did
	// Refused is a later warning that their address did not take, first at Since and last at Tried.
	// Lasting is the clear answer that it takes no email.
	Refused int   `json:"refused,omitempty"`
	Since   int64 `json:"since,omitempty"`
	Tried   int64 `json:"tried,omitempty"`
	Lasting bool  `json:"lasting,omitempty"`
}

func noticeKey(userID int64) string { return settingPlanNotice + strconv.FormatInt(userID, 10) }

// PlanNotices returns, by user id, what is known of the warnings about the plan that ended at endedAt.
func (s *Store) PlanNotices(ctx context.Context, tenantID, endedAt int64) (map[int64]PlanNotice, error) {
	return planNotices(WithTenant(ctx, tenantID), s.db, tenantID, endedAt)
}

func planNotices(ctx context.Context, q querier, tenantID, endedAt int64) (map[int64]PlanNotice, error) {
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM settings WHERE tenant_id = ? AND substr(key, 1, ?) = ?`,
		tenantID, len(settingPlanNotice), settingPlanNotice)
	if err != nil {
		return nil, fmt.Errorf("read who was warned: %w", err)
	}
	defer rows.Close()
	out := map[int64]PlanNotice{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("read who was warned: %w", err)
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, settingPlanNotice), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read who was warned: setting %s: %w", key, err)
		}
		var n PlanNotice
		if err := json.Unmarshal([]byte(value), &n); err != nil {
			return nil, fmt.Errorf("read who was warned: setting %s: %w", key, err)
		}
		if n.End == endedAt {
			out[id] = n
		}
	}
	return out, rows.Err()
}

// changeNotice has change make userID's notice about the plan that ended at endedAt, in tx, what it
// returns. Someone removed meanwhile gets none: their id may be another's later.
func changeNotice(ctx context.Context, tx *txn, tenantID, endedAt, userID int64, change func(PlanNotice) PlanNotice) error {
	all, err := planNotices(ctx, tx, tenantID, endedAt)
	if err != nil {
		return err
	}
	n := all[userID]
	n.End = endedAt
	value, err := json.Marshal(change(n))
	if err != nil {
		return fmt.Errorf("keep who was warned: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings (tenant_id, key, value) SELECT tenant_id, CAST(? AS TEXT), CAST(? AS TEXT) FROM users WHERE id = ? AND tenant_id = ?
		ON CONFLICT (tenant_id, key) DO UPDATE SET value = excluded.value`, noticeKey(userID), string(value), userID, tenantID); err != nil {
		return fmt.Errorf("keep who was warned: %w", err)
	}
	return nil
}

// PlanWarned records that warning n (1 to 3) about the plan that ended at endedAt reached userID at
// now, and on the plan that n was sent (PlanState.Warned, never a lower number than before).
// ErrPlanNotEnded, changing nothing, when the plan no longer ended at endedAt. Never the self-host
// tenant.
func (s *Store) PlanWarned(ctx context.Context, tenantID, endedAt int64, n int, userID, now int64) error {
	if n < 1 || n > 3 {
		return fmt.Errorf("record plan warning %d: there are 3", n)
	}
	ctx = WithTenant(ctx, tenantID)
	return s.endedStep(ctx, tenantID, endedAt, now, 0, "record plan warning", func(tx *txn) error {
		// No row yet is a trial that ended: the row EndTrial would write, with the warning. warned_at is
		// read by no version from this one on; one before it deletes by it.
		if _, err := tx.ExecContext(ctx, `INSERT INTO plans (tenant_id, plan, ended_at, warned, warned_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id) DO UPDATE SET warned = excluded.warned, warned_at = excluded.warned_at,
			  updated_at = excluded.updated_at
			WHERE plans.warned <= excluded.warned`, tenantID, PlanEnded, endedAt, n, now, now); err != nil {
			return err
		}
		if err := changeNotice(ctx, tx, tenantID, endedAt, userID, func(was PlanNotice) PlanNotice {
			if was.Warning >= n {
				return was
			}
			return PlanNotice{End: endedAt, Warning: n, At: now}
		}); err != nil {
			return err
		}
		return reachable(ctx, tx, tenantID)
	})
}

// PlanWarningRefused records that warning n did not reach userID at now: email, their address, did
// not take it for the moment or, when lasting, takes none. An address they no longer have says
// nothing. Errors as PlanWarned's.
func (s *Store) PlanWarningRefused(ctx context.Context, tenantID, endedAt int64, n int, userID int64, email string, lasting bool, now int64) error {
	ctx = WithTenant(ctx, tenantID)
	return s.endedStep(ctx, tenantID, endedAt, now, 0, "record a refused plan warning", func(tx *txn) error {
		var has string
		err := tx.QueryRowContext(ctx, `SELECT email FROM users WHERE id = ? AND tenant_id = ?`, userID, tenantID).Scan(&has)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && has != email) {
			return nil
		}
		if err != nil {
			return err
		}
		return changeNotice(ctx, tx, tenantID, endedAt, userID, func(was PlanNotice) PlanNotice {
			if was.Refused != n {
				was.Refused, was.Since = n, now
			}
			was.Tried, was.Lasting = now, lasting
			return was
		})
	})
}

// newAddress forgets, in tx, that userID's address refused a warning: they have another now.
func newAddress(ctx context.Context, tx *txn, tenantID, userID int64) error {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE tenant_id = ? AND key = ?`, tenantID, noticeKey(userID)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read who was warned: %w", err)
	}
	var n PlanNotice
	if err := json.Unmarshal([]byte(value), &n); err != nil {
		return fmt.Errorf("read who was warned: %w", err)
	}
	return changeNotice(ctx, tx, tenantID, n.End, userID, func(was PlanNotice) PlanNotice {
		return PlanNotice{End: was.End, Warning: was.Warning, At: was.At}
	})
}

// warnAnew forgets, in tx, who was warned in a tenant with no member left, as one signs in: they
// have everything back, and the notice in full, however long ago they were told. Called while they
// are still forgotten, or not made yet. In a team with members it changes nothing, so that nobody
// who was warned puts the deletions off by leaving and coming back.
func warnAnew(ctx context.Context, tx *txn, tenantID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE tenant_id = ? AND substr(key, 1, ?) = ?
		AND NOT EXISTS (SELECT 1 FROM users WHERE users.tenant_id = settings.tenant_id AND `+activeUsers+`)`,
		tenantID, len(settingPlanNotice), settingPlanNotice); err != nil {
		return fmt.Errorf("forget who was warned: %w", err)
	}
	return nil
}

// mayDelete answers, in tx, whether the end-of-plan deletion planned for planned, which warning n
// announces, may be made at now. ErrNobodyLeft without a member. ErrNotWarned unless n or a later
// warning reached every member at least EndedNoticeDays ago; but not for one whose address
//   - clearly takes no email; or
//   - has refused it for the moment since then, once RefusedNoticeDays have passed after the day it
//     would have named.
//
// Nor is it made within EndedNoticeDays of the last time n was sent to anyone, whether it reached them
// or not and though they left since, up to that same limit: the team may have been told that day.
//
// One member at least must have got it. tx writes for the tenant, as a sign-in and a forgetting do,
// and a tenant's writers run one at a time (enter), so nobody comes or goes between this look and the
// deletion.
func mayDelete(ctx context.Context, tx *txn, tenantID, endedAt int64, n int, planned, now int64) error {
	if err := memberLeft(ctx, tx, tenantID); err != nil {
		return err
	}
	at, told, waiting, err := noticeOver(ctx, tx, tenantID, endedAt, n, planned)
	if err != nil {
		return err
	}
	if !told || waiting || now < at {
		return ErrNotWarned
	}
	return nil
}

// noticeOver looks, in tx, at what warning n, which announces the deletion planned for planned, came
// to for each member. at is from when nobody it was sent to holds the deletion up (mayDelete says when
// each stops), told whether it reached one of the members, waiting whether it is still to be sent to one.
func noticeOver(ctx context.Context, tx *txn, tenantID, endedAt int64, n int, planned int64) (at int64, told, waiting bool, err error) {
	return noticeOverIf(ctx, tx, tenantID, endedAt, n, planned, true)
}

// noticeOverIf is noticeOver, but unless refusing, at is from when the deletion can be made should whoever
// refuses warning n for the moment leave, or turn out to take no email, before it is sent to them again:
// the earliest it can be, as every other end of their refusal comes later.
func noticeOverIf(ctx context.Context, tx *txn, tenantID, endedAt int64, n int, planned int64, refusing bool) (at int64, told, waiting bool, err error) {
	notices, err := planNotices(ctx, tx, tenantID, endedAt)
	if err != nil {
		return 0, false, false, err
	}
	// The latest a deletion waits for someone who refuses the warning. It counts from their first refusal,
	// so that nobody puts it off without end: not one whose address is tried again and again.
	limit := func(h PlanNotice) int64 { return max(planned, h.Since+EndedNoticeDays*day) + RefusedNoticeDays*day }
	for _, h := range notices { // of those who left too
		switch {
		case h.Warning >= n:
			at = max(at, h.At+EndedNoticeDays*day)
		case h.Refused >= n:
			at = max(at, min(h.Tried+EndedNoticeDays*day, limit(h)))
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, email FROM users WHERE tenant_id = ? AND `+activeUsers, tenantID)
	if err != nil {
		return 0, false, false, fmt.Errorf("list who is to be warned: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var email string
		if err := rows.Scan(&id, &email); err != nil {
			return 0, false, false, fmt.Errorf("list who is to be warned: %w", err)
		}
		switch had := notices[id]; {
		case had.Warning >= n:
			told = true
		case email == "":
		case had.Refused >= n && had.Lasting:
		case had.Refused >= n:
			if refusing {
				at = max(at, limit(had))
			}
		default:
			waiting = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, false, fmt.Errorf("list who is to be warned: %w", err)
	}
	return at, told, waiting, nil
}

// deletionAt is, in tx at now, the day the deletion planned for planned, which warning n announces,
// is made as far as is known: planned itself until the warning is due, then not before everyone's
// notice is over; today when that day has come. No later day is named than the deletion is made on: a
// warning still to be sent counts as sent now, and one refused for the moment as not sent again. 0 while
// it was tried and has reached nobody: nothing is deleted then, and nobody knows until when.
func deletionAt(ctx context.Context, tx *txn, tenantID, endedAt int64, n int, planned, now int64) (int64, error) {
	at, told, waiting, err := noticeOverIf(ctx, tx, tenantID, endedAt, n, planned, false)
	switch {
	case err != nil:
		return 0, err
	case waiting:
		at = max(at, now+EndedNoticeDays*day)
	case !told:
		return 0, nil
	}
	return max(planned, at, now), nil
}

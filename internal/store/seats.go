package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Seat checks (MAI-247). The paid seats of a plan sold by the seat follow the team: an
// invitation past them buys one more at once (the API asks the billing module before it
// keeps the invitation), and a seat freed (a member who left, an invitation revoked,
// withdrawn or expired) is given back by the seat worker, which asks the billing module for
// the seats the tenant then uses, never fewer than the plan's least. The transaction that
// frees the seat queues the check, so a restart loses none, and the worker keeps it until
// the module agrees: at least once, and asking for a number of seats rather than one fewer,
// so asking twice changes nothing. A check the module refuses for as long as the subscription
// stands as it does waits, at the latest until the module reports the plan active (reportedSeats).
// So does one of a paused subscription, which has no seats for us but may resume with those it had.

// SeatCheck is a tenant whose paid seats may be more than it uses (WaitingSeatChecks).
type SeatCheck struct {
	TenantID  int64
	Version   int64 // goes up each time it is queued again
	CreatedAt int64 // when it was first queued
	Attempts  int   // the billing module's refusals so far
	Freed     int   // the seats freed, or perhaps bought for nobody, since it was first queued
	Cover     bool  // an invitation was kept unconfirmed (CoverSeats): a seat may be missing
	// Kept is what the Owner chose since a seat was last freed, and the billing service was asked
	// for with no answer that settled it (KeepSeats).
	Kept []SeatsChosen
}

// SeatsChosen is a number of seats an Owner chose, the interval they are billed at, and the record
// (Plan.Record) of the plan they were chosen for: another subscription's seats are not kept by it.
type SeatsChosen struct {
	Record   string `json:"record"`
	Interval string `json:"interval"`
	Seats    int    `json:"seats"`
}

// readKept sets c.Kept from the column.
func (c *SeatCheck) readKept(column string) error {
	if column == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(column), &c.Kept); err != nil {
		return fmt.Errorf("the seats kept: %w", err)
	}
	return nil
}

// queueSeatCheck queues, with q, a check of the tenant's seats, due at now, when its plan is
// sold by the seat (it has seats) or is paused, and may have been. One queued already is due at now
// again, and counts as new. It is of a seat somebody left, later than what the Owner chose before
// (SeatCheck.Kept), which no longer keeps the seats then.
func queueSeatCheck(ctx context.Context, q querier, tenantID, now int64) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO seat_checks (tenant_id, created_at, next_at)
		SELECT tenant_id, CAST(? AS BIGINT), CAST(? AS BIGINT) FROM plans WHERE tenant_id = ? AND (seats > 0 OR status = ?)
		ON CONFLICT (tenant_id) DO UPDATE SET version = seat_checks.version + 1, freed = seat_checks.freed + 1, attempts = 0, next_at = excluded.next_at, kept = ''`,
		now, now, tenantID, StatusPaused); err != nil {
		return fmt.Errorf("queue a seat check: %w", err)
	}
	return nil
}

// reportedSeats brings, with q, a waiting seat check of the tenant in line with its plan as
// just reported: due at now once the plan is active, since what refused it may be over, kept
// while the subscription is paused, and gone with any other plan that has no seats, so that it
// never lowers seats bought later. It queues none: seats an Owner bought for people still to come
// are theirs to keep.
func reportedSeats(ctx context.Context, q querier, tenantID, now int64, p Plan) error {
	var err error
	switch {
	case p.Status == StatusPaused:
	case p.Seats == 0:
		_, err = q.ExecContext(ctx, `DELETE FROM seat_checks WHERE tenant_id = ?`, tenantID)
	case p.Status == StatusActive:
		// The version goes up so that a refusal the worker is just getting does not put it off;
		// freed does not: no seat was freed (SettleSeatCheck).
		_, err = q.ExecContext(ctx, `UPDATE seat_checks SET version = version + 1, attempts = 0, next_at = ? WHERE tenant_id = ?`, now, tenantID)
	}
	if err != nil {
		return fmt.Errorf("seat check of a reported plan: %w", err)
	}
	return nil
}

// QueueSeatCheck queues a check of the tenant's seats, due at now: for a seat bought for an
// invitation that was then not kept. Nobody left a seat, so what the Owner chose stands
// (SeatCheck.Kept).
func (s *Store) QueueSeatCheck(ctx context.Context, tenantID, now int64) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, tenantID), `INSERT INTO seat_checks (tenant_id, created_at, next_at)
		SELECT tenant_id, CAST(? AS BIGINT), CAST(? AS BIGINT) FROM plans WHERE tenant_id = ? AND (seats > 0 OR status = ?)
		ON CONFLICT (tenant_id) DO UPDATE SET version = seat_checks.version + 1, freed = seat_checks.freed + 1, attempts = 0, next_at = excluded.next_at`,
		now, now, tenantID, StatusPaused); err != nil {
		return fmt.Errorf("queue a seat check: %w", err)
	}
	return nil
}

// SeatCheck returns the tenant's seat check, due or not; ErrNotFound when none is queued.
func (s *Store) SeatCheck(ctx context.Context, tenantID int64) (SeatCheck, error) {
	c := SeatCheck{TenantID: tenantID}
	var kept string
	err := s.db.QueryRowContext(WithTenant(ctx, tenantID), `SELECT version, created_at, attempts, freed, cover, kept FROM seat_checks WHERE tenant_id = ?`, tenantID).
		Scan(&c.Version, &c.CreatedAt, &c.Attempts, &c.Freed, &c.Cover, &kept)
	if errors.Is(err, sql.ErrNoRows) {
		return SeatCheck{}, ErrNotFound
	}
	if err == nil {
		err = c.readKept(kept)
	}
	if err != nil {
		return SeatCheck{}, fmt.Errorf("read the seat check: %w", err)
	}
	return c, nil
}

// WaitingSeatChecks lists at most limit seat checks due by now, the longest due first.
func (s *Store) WaitingSeatChecks(ctx context.Context, now int64, limit int) ([]SeatCheck, error) {
	var waiting []outboxRow[SeatCheck]
	err := s.eachTenant(ctx, tenantsSeats, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT tenant_id, version, created_at, attempts, freed, cover, kept, next_at FROM seat_checks
			WHERE next_at <= ? ORDER BY next_at, tenant_id LIMIT ?`, now, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c SeatCheck
			var kept string
			var next int64
			if err := rows.Scan(&c.TenantID, &c.Version, &c.CreatedAt, &c.Attempts, &c.Freed, &c.Cover, &kept, &next); err != nil {
				return err
			}
			if err := c.readKept(kept); err != nil {
				return err
			}
			waiting = append(waiting, outboxRow[SeatCheck]{row: c, next: next, id: c.TenantID})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list seat checks: %w", err)
	}
	return firstDue(waiting, limit), nil
}

// SeatCheckDone deletes a seat check the worker handled, unless it was queued again, or a plan
// reported, since it was listed (c.Version): that one waits to be handled in turn.
func (s *Store) SeatCheckDone(ctx context.Context, c SeatCheck) error {
	ctx = WithTenant(ctx, c.TenantID)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM seat_checks WHERE tenant_id = ? AND version = ?`, c.TenantID, c.Version); err != nil {
		return fmt.Errorf("delete seat check: %w", err)
	}
	return nil
}

// SeatCheckRetry records that the billing module did not agree to a seat check: it is
// handled again at next, unless it was queued again since it was listed (it is due then).
func (s *Store) SeatCheckRetry(ctx context.Context, c SeatCheck, next int64) error {
	ctx = WithTenant(ctx, c.TenantID)
	if _, err := s.db.ExecContext(ctx, `UPDATE seat_checks SET attempts = attempts + 1, next_at = ? WHERE tenant_id = ? AND version = ?`,
		next, c.TenantID, c.Version); err != nil {
		return fmt.Errorf("retry seat check: %w", err)
	}
	return nil
}

// SettleSeatCheck deletes a seat check that an Owner's choice of a number of seats settled, unless
// a seat was freed since it was read (c.Freed). A plan reported meanwhile changes nothing: the
// billing service often reports the choice before it answers it.
func (s *Store) SettleSeatCheck(ctx context.Context, c SeatCheck) error {
	ctx = WithTenant(ctx, c.TenantID)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM seat_checks WHERE tenant_id = ? AND freed = ?`, c.TenantID, c.Freed); err != nil {
		return fmt.Errorf("settle a seat check: %w", err)
	}
	return nil
}

// KeepSeats stores what the Owner chose while the tenant's seat check waits, in place of what it
// kept: before the billing service is asked for it, since its answer may be lost, and as it was once
// the service clearly refused. The caller has the tenant's turn, in which alone it is read and
// written. A check that is gone, or that a seat freed since it was read (c.Freed) made another,
// keeps nothing.
func (s *Store) KeepSeats(ctx context.Context, c SeatCheck, kept []SeatsChosen) error {
	column := ""
	if len(kept) > 0 {
		b, err := json.Marshal(kept)
		if err != nil {
			return fmt.Errorf("keep the seats chosen: %w", err)
		}
		column = string(b)
	}
	if _, err := s.db.ExecContext(WithTenant(ctx, c.TenantID), `UPDATE seat_checks SET kept = ? WHERE tenant_id = ? AND freed = ?`, column, c.TenantID, c.Freed); err != nil {
		return fmt.Errorf("keep the seats chosen: %w", err)
	}
	return nil
}

// ChooseSeats stores a number of seats an Owner chose, before the billing service is asked for it,
// where no seat check waits (KeepSeats is for one that does): a check that by itself gives nothing
// back (its Freed is 0) and only says what was chosen (SeatCheck.Kept), should an invitation that
// fails make it one that does (SeatBuying, QueueSeatCheck). The worker deletes it at due, or once a
// report of the plan came (reportedSeats). A check queued meanwhile stays as it is.
func (s *Store) ChooseSeats(ctx context.Context, tenantID, now, due int64, chosen SeatsChosen) error {
	kept, err := json.Marshal([]SeatsChosen{chosen})
	if err != nil {
		return fmt.Errorf("store the seats chosen: %w", err)
	}
	if _, err := s.db.ExecContext(WithTenant(ctx, tenantID), `INSERT INTO seat_checks (tenant_id, created_at, next_at, freed, kept)
		SELECT tenant_id, CAST(? AS BIGINT), CAST(? AS BIGINT), 0, CAST(? AS TEXT) FROM plans WHERE tenant_id = ? AND seats > 0
		ON CONFLICT (tenant_id) DO NOTHING`, now, due, string(kept), tenantID); err != nil {
		return fmt.Errorf("store the seats chosen: %w", err)
	}
	return nil
}

// SeatBuying records, before the billing module is asked for a seat for an invitation, that one
// may soon be paid for with nobody on it: a seat check due at due, late enough for the invitation
// to be kept (SeatBought) or refused (QueueSeatCheck) first, so that only a stop of the daemon in
// between leaves it to the worker. One queued already keeps its time, unless it had nothing to do
// (ChooseSeats).
func (s *Store) SeatBuying(ctx context.Context, tenantID, now, due int64) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, tenantID), `INSERT INTO seat_checks (tenant_id, created_at, next_at)
		SELECT tenant_id, CAST(? AS BIGINT), CAST(? AS BIGINT) FROM plans WHERE tenant_id = ? AND seats > 0
		ON CONFLICT (tenant_id) DO UPDATE SET version = seat_checks.version + 1, freed = seat_checks.freed + 1,
		  next_at = CASE WHEN seat_checks.freed = 0 AND NOT seat_checks.cover THEN excluded.next_at ELSE seat_checks.next_at END`, now, due, tenantID); err != nil {
		return fmt.Errorf("record that a seat is being bought: %w", err)
	}
	return nil
}

// SeatBought takes back one SeatBuying: the invitation is kept, and the seat used, or the billing
// module clearly refused to sell one. The check goes with it unless a seat was freed besides, or one
// may be missing. So does one of ChooseSeats: either answer tells whether that choice was made.
func (s *Store) SeatBought(ctx context.Context, tenantID int64) error {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("seat bought: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `UPDATE seat_checks SET freed = freed - 1 WHERE tenant_id = ? AND freed > 0`, tenantID); err != nil {
		return fmt.Errorf("seat bought: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM seat_checks WHERE tenant_id = ? AND freed = 0 AND NOT cover`, tenantID); err != nil {
		return fmt.Errorf("seat bought: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("seat bought: %w", err)
	}
	return nil
}

// CoverSeats queues a seat check, due at now, for an invitation about to be kept without the
// billing module's word that it has a seat: the seats last agreed to are enough, and the module did
// not answer. The worker has a missing one added. It frees nothing by itself: seats bought ahead stay.
func (s *Store) CoverSeats(ctx context.Context, tenantID, now int64) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, tenantID), `INSERT INTO seat_checks (tenant_id, created_at, next_at, freed, cover)
		SELECT tenant_id, CAST(? AS BIGINT), CAST(? AS BIGINT), 0, TRUE FROM plans WHERE tenant_id = ? AND seats > 0
		ON CONFLICT (tenant_id) DO UPDATE SET version = seat_checks.version + 1, cover = TRUE, attempts = 0, next_at = excluded.next_at`, now, now, tenantID); err != nil {
		return fmt.Errorf("queue a check that seats cover the team: %w", err)
	}
	return nil
}

// SetSeatsAgreed stores that the tenant's subscription had seats seats at the moment at: the
// billing service's answer to a change, reported only later (PlanState.SeatsAgreed).
func (s *Store) SetSeatsAgreed(ctx context.Context, tenantID int64, seats int, at time.Time) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, tenantID), `UPDATE plans SET seats_agreed = ?, seats_agreed_at = ? WHERE tenant_id = ?`,
		seats, at.UnixMilli(), tenantID); err != nil {
		return fmt.Errorf("store the seats agreed to: %w", err)
	}
	return nil
}

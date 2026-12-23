package store

import (
	"context"
	"fmt"
)

// undecided is the condition for the emails (messages m) "Sort again" covers: they wait in
// Needs review because the decision model failed (Decision.ModelFailed), and nobody has
// acted on them since. An email a live action was ever tried on is left to the person, even
// when the action failed: the server may have carried it out, and deciding again could do
// it twice. So is one they corrected. The mailbox must be live, or the email would leave
// Needs review with nothing there to decide it. It binds the viewer (inVisible).
func undecided() string {
	return `m.state = 'review'
	  AND (SELECT d.model_failed FROM decisions d WHERE d.message_id = m.id ORDER BY d.id DESC LIMIT 1)
	  AND NOT EXISTS (SELECT 1 FROM actions a WHERE a.message_id = m.id AND a.status <> 'dry_run')
	  AND NOT EXISTS (SELECT 1 FROM corrections c WHERE c.message_id = m.id)
	  AND EXISTS (SELECT 1 FROM accounts l WHERE l.id = m.account_id AND l.status = 'live')
	  AND ` + inVisible("m.account_id")
}

// CountUndecided counts the emails DecideAgain would take, in the mailboxes the viewer sees.
func (s *Store) CountUndecided(ctx context.Context, v Viewer) (int, error) {
	ctx = WithTenant(ctx, v.TenantID)
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m WHERE `+undecided(), v.tenantArg(), v.userArg()).Scan(&n); err != nil {
		return 0, fmt.Errorf("count undecided messages: %w", err)
	}
	return n, nil
}

// DecideAgain hands the emails given up on for a failure of the decision model, in the
// mailboxes the viewer sees, back to the retry job, due at now, and returns how many of
// each account's it took. One the person answers first is no longer in Needs review and is
// not taken; asking twice takes nothing more.
func (s *Store) DecideAgain(ctx context.Context, v Viewer, now int64) (map[int64]int, error) {
	ctx = WithTenant(ctx, v.TenantID)
	rows, err := s.db.QueryContext(ctx,
		`UPDATE messages AS m SET state = 'error', attempts = 0, next_attempt_at = ? WHERE `+undecided()+` RETURNING account_id`,
		now, v.tenantArg(), v.userArg())
	if err != nil {
		return nil, fmt.Errorf("decide messages again: %w", err)
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var account int64
		if err := rows.Scan(&account); err != nil {
			return nil, fmt.Errorf("decide messages again: %w", err)
		}
		out[account]++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("decide messages again: %w", err)
	}
	return out, nil
}

// ModelFailed reports whether a message's latest decision is that MailRules gave up on it
// because the decision model failed: one being tried again is being decided again.
func (s *Store) ModelFailed(ctx context.Context, messageID int64) (bool, error) {
	ctx = s.tenantFor(ctx, ofMessage, messageID)
	var failed bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM decisions WHERE id = (SELECT MAX(id) FROM decisions WHERE message_id = ?) AND model_failed)`,
		messageID).Scan(&failed); err != nil {
		return false, fmt.Errorf("read the latest decision: %w", err)
	}
	return failed, nil
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// NoLimit is a limit that does not limit (MailboxLimit, and the limits a module sets).
const NoLimit = -1

// ErrMailboxLimit is what CreateAccountWithin returns, as a *MailboxLimitError, when the
// tenant already has as many mailboxes as it may.
var ErrMailboxLimit = errors.New("the mailbox limit is reached")

// MailboxLimitError is a mailbox refused because its tenant has Connected mailboxes and may
// have Limit. Its text is the sentence the screen shows: what its reader can do about it, which
// the store does not know (CreateAccountWithin sets the numbers alone).
type MailboxLimitError struct {
	Limit, Connected int
	AskOwner         bool // the reader cannot change the plan: an Owner can
	SeatGives        int  // the reader can buy one more seat, which brings this many mailboxes
	MostSeats        bool // the reader's team has the most seats its plan sells
}

func (e *MailboxLimitError) Error() string {
	switch e.Limit {
	case 0:
		return "Your plan does not include a mailbox, so this one was not connected."
	case 1:
		return "Your plan allows 1 mailbox, and it is connected already. Remove it to connect another."
	}
	todo := "Remove one to connect another."
	switch {
	case e.AskOwner:
		todo = "Ask an Owner of your team for more room, or remove a mailbox of your own first."
	case e.SeatGives > 0:
		todo = fmt.Sprintf("Add a seat on Plan and billing for %d more, or remove a mailbox first.", e.SeatGives)
	case e.MostSeats:
		// Only a build that sells plans sets it, so a self-hosted install never sends anyone there.
		todo = "Remove one first, or write to support@mailrules.app for more."
	}
	return fmt.Sprintf("Your plan allows %d mailboxes, and %d are connected already. %s", e.Limit, e.Connected, todo)
}

// Is makes errors.Is(err, ErrMailboxLimit) true.
func (e *MailboxLimitError) Is(target error) bool { return target == ErrMailboxLimit }

// NoPlaceError is a mailbox that lost its secret (Account.SecretGone) and stays stopped, because
// Others mailboxes of its tenant run and it may have Limit. Its text is the sentence the screen
// shows: an owner reads what they can do, anyone else whom to ask, since they may have no
// mailbox of their own that runs to remove. It is an ErrMailboxLimit too.
type NoPlaceError struct {
	Limit, Others int
	Owner         bool // the person may change the plan and remove teammates
	PaymentDue    bool // the plan cannot be changed until a payment is made
}

func (e *NoPlaceError) Error() string {
	mailboxes, others := "mailboxes", "others are"
	if e.Limit == 1 {
		mailboxes = "mailbox"
	}
	if e.Others == 1 {
		others = "other is"
	}
	todo := "Ask an Owner of your team for more room."
	switch {
	case e.Owner && e.PaymentDue:
		todo = "Your last payment failed, so your plan can't be made larger yet. Update the payment method on Plan and billing, or remove a mailbox or a teammate first."
	case e.Owner:
		todo = "Choose a larger plan or more seats on Plan and billing, or remove a mailbox or a teammate first."
	}
	return fmt.Sprintf("This mailbox stays stopped: your plan allows %d %s, and %d %s connected. %s", e.Limit, mailboxes, e.Others, others, todo)
}

// ErrNoPlace is what a *NoPlaceError matches with errors.Is, as it does ErrMailboxLimit.
var ErrNoPlace = errors.New("no place for the mailbox")

// Is makes errors.Is(err, ErrNoPlace) and errors.Is(err, ErrMailboxLimit) true.
func (e *NoPlaceError) Is(target error) bool {
	return target == ErrNoPlace || target == ErrMailboxLimit
}

// CreateAccountWithin is CreateAccount for a tenant that may have at most limit mailboxes at now,
// counted as PlacedAccounts lists them. The limit, the count and the insert are
// one write transaction, which holds the database's write lock (on Postgres, the tenant's)
// from its start, so two mailboxes added at once cannot both take the last place, and none takes one
// that a smaller plan, asked for or reported meanwhile, does not have (AskPlan). A tenant at
// or over its limit gets a *MailboxLimitError and nothing is stored.
func (s *Store) CreateAccountWithin(ctx context.Context, a Account, secret string, limit MailboxLimit, now int64) (Account, error) {
	ctx = s.tenantFor(ctx, ofUser, a.UserID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, fmt.Errorf("create account: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if limit != nil {
		var tenantID int64
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT tenant_id, (SELECT COUNT(*) FROM accounts WHERE tenant_id = u.tenant_id AND `+placedAccounts+`) FROM users u WHERE id = ?`,
			a.UserID).Scan(&tenantID, &n); err != nil {
			return Account{}, fmt.Errorf("create account: count mailboxes: %w", err)
		}
		max, err := s.mailboxLimit(ctx, tx, tenantID, now, limit)
		if err != nil {
			return Account{}, fmt.Errorf("create account: %w", err)
		}
		if max >= 0 && n >= max {
			return Account{}, &MailboxLimitError{Limit: max, Connected: n}
		}
	}
	if a, err = s.createAccount(ctx, tx, a, secret); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, fmt.Errorf("create account: %w", err)
	}
	return a, nil
}

// Month is the calendar month, in UTC as the usage ledger's days are, that an email decided
// at t counts in: YYYY-MM.
func Month(t time.Time) string { return t.UTC().Format("2006-01") }

// AIEmails returns how many emails a model decided for the tenant on keys the operator holds
// in month (see Month).
func (s *Store) AIEmails(ctx context.Context, tenantID int64, month string) (int, error) {
	ctx = WithTenant(ctx, tenantID)
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT emails FROM ai_emails WHERE tenant_id = ? AND month = ?`, tenantID, month).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("count AI-sorted emails: %w", err)
	}
	return n, nil
}

// SpendAIEmails counts n emails a model decided for the tenant on keys the operator holds at
// at, which no decision row records: those of a cleanup check beyond its first-cleanup grant
// (SpendCleanupEmail). Live sorting counts with the decision (Decision.Metered).
func (s *Store) SpendAIEmails(ctx context.Context, tenantID int64, at time.Time, n int) error {
	ctx = WithTenant(ctx, tenantID)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO ai_emails (tenant_id, month, emails) VALUES (?, ?, ?)
		 ON CONFLICT (tenant_id, month) DO UPDATE SET emails = ai_emails.emails + excluded.emails`, tenantID, Month(at), n); err != nil {
		return fmt.Errorf("count AI-sorted emails: %w", err)
	}
	return nil
}

// FirstCleanupUsed returns how much of its one-time first-cleanup grant the tenant's cleanup
// checks have used: emails a model decided on keys the operator holds. It never resets.
func (s *Store) FirstCleanupUsed(ctx context.Context, tenantID int64) (int, error) {
	ctx = WithTenant(ctx, tenantID)
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT emails FROM first_cleanup WHERE tenant_id = ?`, tenantID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the first-cleanup grant: %w", err)
	}
	return n, nil
}

// SpendCleanupEmail counts one email a cleanup check had a model decide on keys the operator
// holds, at at: against the tenant's one-time first-cleanup grant while less than grant of it
// is used, else against the month's AI-sorted emails. The grant is taken in one statement, so
// checks running at once never take more than grant of it. fromGrant reports which it was.
func (s *Store) SpendCleanupEmail(ctx context.Context, tenantID int64, at time.Time, grant int) (fromGrant bool, err error) {
	ctx = WithTenant(ctx, tenantID)
	if grant > 0 {
		res, err := s.db.ExecContext(ctx,
			`INSERT INTO first_cleanup (tenant_id, emails) VALUES (?, 1)
			 ON CONFLICT (tenant_id) DO UPDATE SET emails = first_cleanup.emails + 1 WHERE first_cleanup.emails < ?`, tenantID, grant)
		if err != nil {
			return false, fmt.Errorf("count against the first-cleanup grant: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return true, nil
		}
	}
	return false, s.SpendAIEmails(ctx, tenantID, at, 1)
}

// meter counts, in tx, the message's email against its tenant's allowance for the month of
// at, unless it was counted before.
func meter(ctx context.Context, tx *txn, messageID, at int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE messages SET metered = TRUE WHERE id = ? AND metered = FALSE`, messageID)
	if err != nil {
		return fmt.Errorf("count AI-sorted email: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ai_emails (tenant_id, month, emails)
		 SELECT a.tenant_id, CAST(? AS TEXT), 1 FROM messages m JOIN accounts a ON a.id = m.account_id WHERE m.id = ?
		 ON CONFLICT (tenant_id, month) DO UPDATE SET emails = ai_emails.emails + 1`, Month(time.Unix(at, 0)), messageID); err != nil {
		return fmt.Errorf("count AI-sorted email: %w", err)
	}
	return nil
}

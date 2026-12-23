package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/message"
	"github.com/TurtleByte-IN/mailrules/internal/rules"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// NoFolderError means an archive, trash or junk action has nowhere to go: the account has
// no folder the server marks for that use, and MailRules never guesses one or creates one.
// Its text is what the action's row records ("no Archive folder"). Trash only meets it
// with trash_to_folder off: otherwise it goes to TrashFolder, which MailRules makes.
type NoFolderError struct{ Role string } // Archive | Trash | Junk

func (e *NoFolderError) Error() string { return "no " + e.Role + " folder" }

// TrashFolder is where a trash action moves mail while the trash_to_folder setting is on:
// an ordinary folder, made on first use and given no special-use role, so the provider
// never empties it the way it empties Trash.
const TrashFolder = "MailRules Trash"

// ErrGone means an action cannot be undone because its message is no longer where
// MailRules left it. The HTTP layer answers 409 with this text.
var ErrGone = errors.New("message was moved or deleted outside MailRules")

// ErrLeftReview means an answer to Needs review found the email no longer where MailRules
// saw it, so it was taken off the queue (state skipped) and nothing else was done. It
// wraps ErrGone. The HTTP layer answers 409 message_gone with its own text.
var ErrLeftReview = fmt.Errorf("taken off Needs review: %w", ErrGone)

// ErrTooOld means an action was made more than store.UndoDays ago and can no longer be
// undone. The HTTP layer answers 409 too_old.
var ErrTooOld = errors.New("the action is too old to undo")

// Accounts is how the executor reaches a mail account (worker.Manager implements it).
type Accounts interface {
	// Mailbox returns the account's open connection.
	Mailbox(accountID int64) (mail.Mailbox, error)
	// Lock waits until the account's processor is between messages and holds it there
	// until unlock is called. Undo and corrections take it, so mail they move back into
	// the watched folder is on record before the processor can mistake it for new mail.
	Lock(accountID int64) (unlock func())
}

// Exec is the executor: the only code that changes a mailbox.
type Exec struct {
	Store    *store.Store
	Accounts Accounts
	Hub      *events.Hub // nil = publish nothing
	// DryRunDefault is used until the dry_run setting is stored (MAILRULES_DRY_RUN).
	DryRunDefault bool
	Now           func() time.Time // nil = time.Now
	// Notices, when set, says whether a tenant may have rule notifications (its plan includes
	// them): when not, no notice is written for its mail. nil = every tenant may.
	Notices func(ctx context.Context, tenantID int64) bool
	// Drafts, when set, says whether a tenant's rules may draft replies (the build has a
	// module that writes them and the tenant's plan includes them): when it says yes, a live
	// run of a rule with Draft set queues a draft job (store.FollowUps.Draft). nil = no
	// tenant may: the build drafts nothing.
	Drafts func(ctx context.Context, tenantID int64) bool
}

var _ Executor = (*Exec)(nil)

func (x *Exec) now() int64 {
	if x.Now != nil {
		return x.Now().Unix()
	}
	return time.Now().Unix()
}

// moveRole is the special-use folder each move-type action other than "move" goes to.
var moveRole = map[string]string{rules.ActArchive: mail.RoleArchive, rules.ActTrash: mail.RoleTrash, rules.ActJunk: mail.RoleJunk}

// flagOf is the one flag each flag-type action sets (or clears).
var flagOf = map[string]struct {
	flag string
	set  bool
}{
	rules.ActFlag: {`\Flagged`, true}, rules.ActUnflag: {`\Flagged`, false},
	rules.ActRead: {`\Seen`, true}, rules.ActUnread: {`\Seen`, false},
}

func isMove(kind string) bool { return kind == rules.ActMove || moveRole[kind] != "" }

// Apply runs acts in order on one message. In dry-run (checked here and nowhere else) it
// only writes a dry_run row per action and never contacts the server. Otherwise it reads
// the message's flags once, and for each action writes its row with the before snapshot
// first, then changes the mailbox, then stores the outcome, so there is no change without
// a row. A failure stops the remaining actions and is returned; whoever asked decides
// about a retry. With trash_to_folder on, a trash row names TrashFolder as its folder,
// in dry-run too, so what it says it did (or would do) is where the mail went. The row
// that ends a live run also queues the notifications of the rule that decided it, when it
// names destinations, and, when the run finished, its draft reply (store.FinishAction).
func (x *Exec) Apply(ctx context.Context, d DecisionRecord, acts []rules.Action, batchID int64) ([]ActionRecord, error) {
	tenant, err := x.Store.AccountTenant(ctx, d.Ref.AccountID)
	if err != nil {
		return nil, err
	}
	dry, err := x.Store.DryRun(ctx, tenant, x.DryRunDefault)
	if err != nil {
		return nil, err
	}
	if acts, err = x.trashDestination(ctx, tenant, acts); err != nil {
		return nil, err
	}
	cur := store.Snapshot{Folder: d.Ref.Folder, UIDValidity: d.Ref.UIDValidity, UID: d.Ref.UID}
	row := func(a rules.Action, status string) ActionRecord {
		return ActionRecord{DecisionID: d.DecisionID, BatchID: batchID, MessageID: d.MessageID, AccountID: d.Ref.AccountID,
			Kind: a.Type, Folder: a.Folder, Before: cur, Status: status, CreatedAt: x.now()}
	}
	var recs []ActionRecord
	if dry {
		for _, a := range acts {
			rec := row(a, store.ActionDryRun)
			if rec.ID, err = x.Store.InsertAction(ctx, rec); err != nil {
				return recs, err
			}
			recs = append(recs, rec)
		}
		return recs, nil
	}

	mb, snapErr := x.Accounts.Mailbox(d.Ref.AccountID)
	if snapErr == nil {
		if cur.Flags, snapErr = mb.Flags(ctx, d.Ref); snapErr != nil {
			snapErr = fmt.Errorf("read flags: %w", snapErr)
		}
	}
	// What follows a mailbox change must be recorded even if the daemon is stopping.
	recCtx := context.WithoutCancel(ctx)
	notify := x.Notices == nil || x.Notices(ctx, tenant)
	draft := x.Drafts != nil && x.Drafts(ctx, tenant)
	for i, a := range acts {
		last := i == len(acts)-1
		rec := row(a, store.ActionFailed)
		rec.Error = store.ActionInterrupted
		if snapErr != nil {
			rec.Error = snapErr.Error() // no snapshot, so no change: the attempt is still on record
		}
		if rec.ID, err = x.Store.InsertAction(recCtx, rec); err != nil {
			return recs, err
		}
		if snapErr != nil {
			return append(recs, rec), snapErr
		}
		after, err := x.do(ctx, mb, d.Ref.AccountID, a, cur)
		if err != nil {
			rec.Error = err.Error()
			return append(recs, rec), errors.Join(fmt.Errorf("%s: %w", a.Type, err), x.Store.FinishAction(recCtx, rec, store.FollowUps{Notices: notify}))
		}
		rec.Status, rec.Error, rec.After = store.ActionDone, "", &after
		if err := x.Store.FinishAction(recCtx, rec, store.FollowUps{Notices: last && notify, Draft: last && draft}); err != nil {
			return append(recs, rec), err
		}
		recs = append(recs, rec)
		cur = after
	}
	return recs, nil
}

// trashDestination returns acts with every trash action pointed at TrashFolder while the
// tenant's trash_to_folder is on, and acts as they are otherwise. The setting is read only
// when there is something to trash; one that cannot be read stops the actions, as dry-run
// does.
func (x *Exec) trashDestination(ctx context.Context, tenantID int64, acts []rules.Action) ([]rules.Action, error) {
	if !slices.ContainsFunc(acts, func(a rules.Action) bool { return a.Type == rules.ActTrash }) {
		return acts, nil
	}
	on, err := x.Store.TrashToFolder(ctx, tenantID)
	if err != nil || !on {
		return acts, err
	}
	out := slices.Clone(acts)
	for i := range out {
		if out[i].Type == rules.ActTrash {
			out[i].Folder = TrashFolder
		}
	}
	return out, nil
}

// do performs one action on the message at cur and returns its state afterwards.
func (x *Exec) do(ctx context.Context, mb mail.Mailbox, accountID int64, a rules.Action, cur store.Snapshot) (store.Snapshot, error) {
	after := cur
	after.Flags = slices.Clone(cur.Flags)
	switch {
	case a.Type == rules.ActKeep:
		return after, nil // no IMAP call; recorded for the activity feed
	case isMove(a.Type):
		dest, err := x.destination(ctx, mb, accountID, a)
		if err != nil {
			return after, err
		}
		if dest == cur.Folder {
			return after, nil // already there, e.g. on a retry after a later action failed
		}
		moved, err := mb.Move(ctx, cur.Ref(accountID), dest)
		if err != nil {
			return after, err
		}
		after.Folder, after.UIDValidity, after.UID = moved.Folder, moved.UIDValidity, moved.UID
		return after, nil
	}
	f, ok := flagOf[a.Type]
	if !ok {
		return after, fmt.Errorf("unknown action %q", a.Type)
	}
	return setFlag(after, f.flag, f.set), setFlagOn(ctx, mb, cur.Ref(accountID), f.flag, f.set)
}

// destination is the folder a move-type action goes to, made first when it is one MailRules
// makes.
func (x *Exec) destination(ctx context.Context, mb mail.Mailbox, accountID int64, a rules.Action) (string, error) {
	switch role := moveRole[a.Type]; {
	case a.Type == rules.ActTrash && a.Folder != "":
		// trash_to_folder: MailRules' own folder, made on first use. When it cannot be
		// made the action fails: falling back to Trash would defeat the setting.
		return a.Folder, x.ensureFolder(ctx, mb, accountID, a.Folder)
	case role != "":
		// Never guess a folder, and never create one: junk, archive, and trash with
		// trash_to_folder off, only ever move to the folder the server marks for that use.
		return x.roleFolder(ctx, accountID, role)
	default:
		// A rule's own folder: made on first use and put on record, so folder menus
		// list it without waiting for the next folder discovery.
		return a.Folder, x.ensureFolder(ctx, mb, accountID, a.Folder)
	}
}

// Many is one email for ApplyMany: its decision, and the flags it had when it was just
// read, which stand in for the snapshot Apply reads itself.
type Many struct {
	DecisionRecord
	Flags []string
}

// IsMove reports whether acts is a single move-type action (move, archive, trash or junk),
// the kind ApplyMany takes.
func IsMove(acts []rules.Action) bool { return len(acts) == 1 && isMove(acts[0].Type) }

// ApplyMany is Apply for one move-type action on several emails of one folder, as a cleanup
// Sort replays it: the destination is looked up (or made) once and the emails go to the
// server together (Mailbox.MoveMany), while each still gets its own row, written with its
// before snapshot ahead of the change, so each is undone on its own as before. An email the
// batch did not move is moved on its own, which says why when it cannot be. errs lines up
// with ms, nil for each email whose action is on record as done (or dry-run); dry reports
// the tenant's dry-run, in which nothing reaches the server.
func (x *Exec) ApplyMany(ctx context.Context, ms []Many, a rules.Action, batchID int64) (dry bool, errs []error) {
	errs = make([]error, len(ms))
	fail := func(from int, err error) []error {
		for i := from; i < len(errs); i++ {
			errs[i] = err
		}
		return errs
	}
	if len(ms) == 0 {
		return false, errs
	}
	accountID := ms[0].Ref.AccountID
	tenant, err := x.Store.AccountTenant(ctx, accountID)
	if err != nil {
		return false, fail(0, err)
	}
	if dry, err = x.Store.DryRun(ctx, tenant, x.DryRunDefault); err != nil {
		return false, fail(0, err)
	}
	acts, err := x.trashDestination(ctx, tenant, []rules.Action{a})
	if err != nil {
		return false, fail(0, err)
	}
	a = acts[0]
	recs := make([]ActionRecord, len(ms))
	for i, m := range ms {
		recs[i] = ActionRecord{DecisionID: m.DecisionID, BatchID: batchID, MessageID: m.MessageID, AccountID: accountID,
			Kind: a.Type, Folder: a.Folder, Before: store.Snapshot{Folder: m.Ref.Folder, UIDValidity: m.Ref.UIDValidity, UID: m.Ref.UID},
			Status: store.ActionDryRun, CreatedAt: x.now()}
	}
	if dry {
		for i := range recs {
			if _, err := x.Store.InsertAction(ctx, recs[i]); err != nil {
				return true, fail(i, err)
			}
		}
		return true, errs
	}

	// What follows a mailbox change must be recorded even if the daemon is stopping.
	recCtx := context.WithoutCancel(ctx)
	notify := x.Notices == nil || x.Notices(ctx, tenant)
	draft := x.Drafts != nil && x.Drafts(ctx, tenant)
	mb, snapErr := x.Accounts.Mailbox(accountID)
	for i, m := range ms {
		recs[i].Before.Flags = m.Flags
		recs[i].Status, recs[i].Error = store.ActionFailed, store.ActionInterrupted
		if snapErr != nil {
			recs[i].Error = snapErr.Error() // no mailbox, so no change: the attempt is still on record
		}
		if recs[i].ID, err = x.Store.InsertAction(recCtx, recs[i]); err != nil {
			return false, fail(i, err)
		}
	}
	if snapErr != nil {
		return false, fail(0, snapErr)
	}
	end := func(i int, after *store.Snapshot, err error) {
		rec := recs[i]
		then := store.FollowUps{Notices: notify, Draft: draft}
		if err != nil {
			rec.Error, then.Draft = err.Error(), false
			errs[i] = errors.Join(fmt.Errorf("%s: %w", a.Type, err), x.Store.FinishAction(recCtx, rec, then))
			return
		}
		rec.Status, rec.Error, rec.After = store.ActionDone, "", after
		errs[i] = x.Store.FinishAction(recCtx, rec, then)
	}
	dest, err := x.destination(ctx, mb, accountID, a)
	var refs []mail.MsgRef
	var at []int // index into ms of each of refs
	for i, m := range ms {
		after := recs[i].Before
		switch {
		case err != nil:
			end(i, nil, err)
		case m.Ref.Folder == dest:
			end(i, &after, nil) // already there, as Apply leaves it
		default:
			refs, at = append(refs, m.Ref), append(at, i)
		}
	}
	if len(refs) == 0 {
		return false, errs
	}
	moved, moveErr := mb.MoveMany(ctx, refs, dest)
	for k, i := range at {
		if moveErr != nil {
			end(i, nil, moveErr)
			continue
		}
		to := moved[k]
		if to.UID == 0 {
			// Not moved with the rest: alone, Move moves it or says why it cannot.
			var err error
			if to, err = mb.Move(ctx, refs[k], dest); err != nil {
				end(i, nil, err)
				continue
			}
		}
		after := recs[i].Before
		after.Flags = slices.Clone(after.Flags)
		after.Folder, after.UIDValidity, after.UID = to.Folder, to.UIDValidity, to.UID
		end(i, &after, nil)
	}
	return false, errs
}

func setFlagOn(ctx context.Context, mb mail.Mailbox, ref mail.MsgRef, flag string, set bool) error {
	if set {
		return mb.SetFlags(ctx, ref, []string{flag}, nil)
	}
	return mb.SetFlags(ctx, ref, nil, []string{flag})
}

func setFlag(s store.Snapshot, flag string, set bool) store.Snapshot {
	s.Flags = slices.DeleteFunc(s.Flags, func(f string) bool { return f == flag })
	if set {
		s.Flags = append(s.Flags, flag)
		slices.Sort(s.Flags)
	}
	return s
}

// roleFolder returns the account's folder with a special-use role, from folder discovery.
func (x *Exec) roleFolder(ctx context.Context, accountID int64, role string) (string, error) {
	folders, err := x.Store.Folders(ctx, accountID)
	if err != nil {
		return "", err
	}
	for _, f := range folders {
		if f.SpecialUse == role {
			return f.Name, nil
		}
	}
	return "", &NoFolderError{Role: strings.TrimPrefix(role, `\`)}
}

// EnsureFolders creates folders on an account's server, ahead of the rules that will move
// mail into them. It is a mailbox change like any other: in the account's tenant's
// dry-run it does nothing, and the first live move creates the folder then.
func (x *Exec) EnsureFolders(ctx context.Context, accountID int64, names []string) error {
	if len(names) == 0 {
		return nil
	}
	tenant, err := x.Store.AccountTenant(ctx, accountID)
	if err != nil {
		return err
	}
	dry, err := x.Store.DryRun(ctx, tenant, x.DryRunDefault)
	if err != nil || dry {
		return err
	}
	mb, err := x.Accounts.Mailbox(accountID)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := x.ensureFolder(ctx, mb, accountID, name); err != nil {
			return err
		}
	}
	return nil
}

// ensureFolder creates a folder on the server if it is missing and puts it on record in
// the account's folder list, as discovery would, with no special-use role.
func (x *Exec) ensureFolder(ctx context.Context, mb mail.Mailbox, accountID int64, name string) error {
	if err := mb.EnsureFolder(ctx, name); err != nil {
		return fmt.Errorf("create folder %q: %w", name, err)
	}
	return x.Store.AddFolder(context.WithoutCancel(ctx), accountID, name)
}

// Undo reverses one action: a move goes back to the folder it came from, a flag change
// goes back to what the before snapshot says, and a draft reply MailRules saved is deleted:
// that one message, the only thing MailRules ever deletes for good (undoDraft). Undoing an
// action that is already undone, or that never changed the mailbox (dry-run, failed), does
// nothing. An action made more than store.UndoDays ago is refused with ErrTooOld. When the
// message (for a draft, the reply) is not where the action left it, the error is ErrGone
// and the action stays as it was.
// Undo does not look at dry-run: it only restores what MailRules itself changed, and
// only when asked.
func (x *Exec) Undo(ctx context.Context, actionID int64) error {
	a, err := x.Store.Action(ctx, actionID)
	if err != nil {
		return err
	}
	defer x.Accounts.Lock(a.AccountID)()
	return x.undo(ctx, actionID)
}

// undo is Undo for callers that hold the account's lock.
func (x *Exec) undo(ctx context.Context, actionID int64) error {
	a, err := x.Store.Action(ctx, actionID)
	if err != nil || a.Status != store.ActionDone || a.After == nil {
		return err
	}
	if x.now()-a.CreatedAt > store.UndoDays*24*3600 {
		return ErrTooOld
	}
	msg, err := x.Store.Message(ctx, a.MessageID)
	if err != nil {
		return err
	}
	restored := msg.Location()
	if a.Kind == store.ActionDraft {
		if err := x.undoDraft(ctx, a); err != nil {
			return err
		}
	}
	f, isFlag := flagOf[a.Kind]
	if moved := a.Kind != store.ActionDraft && a.After.Folder != a.Before.Folder; moved || isFlag {
		mb, err := x.Accounts.Mailbox(a.AccountID)
		if err != nil {
			return err
		}
		if restored, err = locate(ctx, mb, a, msg); err != nil {
			return err
		}
		if moved {
			restored, err = mb.Move(ctx, restored, a.Before.Folder)
		} else {
			err = setFlagOn(ctx, mb, restored, f.flag, slices.Contains(a.Before.Flags, f.flag))
		}
		if err != nil {
			return fmt.Errorf("undo %s: %w", a.Kind, err)
		}
	}
	a.UndoneAt = x.now()
	if err := x.Store.MarkActionUndone(context.WithoutCancel(ctx), a, restored, a.UndoneAt); err != nil {
		return err
	}
	a.Status = store.ActionUndone
	x.publish(ctx, a.AccountID, events.ActionUndone, a)
	return nil
}

// MoveChunk is how many emails go to the server in one MoveMany: a cleanup Sort's chunk
// and an undo's. One command that fails takes no more than this many with it.
const MoveChunk = 100

// undoEach undoes acts as Undo would, in the order given, and returns an error per action,
// lined up with acts. A move whose email has no other action among acts goes back together
// with the others from the same folder to the same folder (Mailbox.MoveMany), MoveChunk at
// a time; every other action, and a move the batch did not put back, is undone on its own.
func (x *Exec) undoEach(ctx context.Context, acts []store.Action) []error {
	errs := make([]error, len(acts))
	done := make([]bool, len(acts))
	per := map[int64]int{}
	for _, a := range acts {
		per[a.MessageID]++
	}
	type key struct {
		account  int64
		from, to string
		validity uint32
	}
	groups := map[key][]int{}
	var order []key
	for i, a := range acts {
		if !isMove(a.Kind) || a.Status != store.ActionDone || a.After == nil || a.After.Folder == a.Before.Folder ||
			per[a.MessageID] > 1 || x.now()-a.CreatedAt > store.UndoDays*24*3600 {
			continue
		}
		k := key{a.AccountID, a.After.Folder, a.Before.Folder, a.After.UIDValidity}
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	for _, k := range order {
		for chunk := range slices.Chunk(groups[k], MoveChunk) {
			x.undoMoves(ctx, k.account, k.to, acts, chunk, done, errs)
		}
	}
	for i, a := range acts {
		if !done[i] {
			errs[i] = x.Undo(ctx, a.ID)
		}
	}
	return errs
}

// undoMoves puts the emails of the move actions acts[idx] back in folder to with one
// MoveMany, holding the account's lock as Undo does, and marks each it put back undone. A
// failed MoveMany fails them all: a move that may have half-happened is not tried again.
// One it did not move (not where the action left it) is left for Undo to find or call gone.
func (x *Exec) undoMoves(ctx context.Context, accountID int64, to string, acts []store.Action, idx []int, done []bool, errs []error) {
	defer x.Accounts.Lock(accountID)()
	mb, err := x.Accounts.Mailbox(accountID)
	if err != nil {
		return // undone one by one, which says why
	}
	refs := make([]mail.MsgRef, len(idx))
	for k, i := range idx {
		refs[k] = acts[i].After.Ref(accountID)
	}
	moved, err := mb.MoveMany(ctx, refs, to)
	recCtx := context.WithoutCancel(ctx)
	for k, i := range idx {
		if err != nil {
			done[i], errs[i] = true, fmt.Errorf("undo %s: %w", acts[i].Kind, err)
			continue
		}
		if moved[k].UID == 0 {
			continue
		}
		a := acts[i]
		a.UndoneAt = x.now()
		done[i], errs[i] = true, x.Store.MarkActionUndone(recCtx, a, moved[k], a.UndoneAt)
		if errs[i] == nil {
			a.Status = store.ActionUndone
			x.publish(ctx, a.AccountID, events.ActionUndone, a)
		}
	}
}

// publish sends an event about one account's mailbox, for its tenant.
func (x *Exec) publish(ctx context.Context, accountID int64, name string, data any) {
	tenant, err := x.Store.AccountTenant(context.WithoutCancel(ctx), accountID)
	if err != nil {
		return // the account is gone: nobody is left to tell
	}
	x.Hub.Publish(tenant, accountID, name, data)
}

// locate finds the message an action left at a.After: by UID, or, when that folder's
// UIDVALIDITY has changed since, by Message-ID. A flag action's message may also have
// been moved on by a later MailRules action, so its last known location is tried too.
func locate(ctx context.Context, mb mail.Mailbox, a store.Action, msg store.Message) (mail.MsgRef, error) {
	want := a.After.Ref(a.AccountID)
	tries := []mail.MsgRef{want}
	if !isMove(a.Kind) && msg.Location() != want {
		tries = append(tries, msg.Location())
	}
	return find(ctx, mb, want, msg.MessageID, tries...)
}

// find returns the first of tries the message is at, or, when want's folder has a new
// UIDVALIDITY, where a Message-ID search of that folder finds it. ErrGone when neither.
func find(ctx context.Context, mb mail.Mailbox, want mail.MsgRef, messageID string, tries ...mail.MsgRef) (mail.MsgRef, error) {
	missing := func(err error) bool { return errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrNoFolder) }
	for _, ref := range tries {
		if _, err := mb.Flags(ctx, ref); err == nil {
			return ref, nil
		} else if !missing(err) {
			return mail.MsgRef{}, err
		}
	}
	st, err := mb.Status(ctx, want.Folder)
	if err == nil && st.UIDValidity != want.UIDValidity && messageID != "" {
		var ref mail.MsgRef
		if ref, err = mb.FindByMessageID(ctx, want.Folder, messageID); err == nil {
			return ref, nil
		}
	}
	if err != nil && !missing(err) {
		return mail.MsgRef{}, err
	}
	return mail.MsgRef{}, ErrGone
}

// Undid counts what one undo run did.
type Undid struct {
	Actions int // actions undone
	// Emails is how many emails at least one action was undone on: put back as they were.
	// An email a cleanup only recorded in dry-run, passed over, or whose actions all
	// failed was never changed, so it is not counted.
	Emails int
	Failed int // actions that could not be undone and are still in effect
}

// UndoBatch undoes the actions of a batch the viewer sees, on the mailboxes they see,
// newest first, and says what it undid. An action that cannot be undone does not stop the
// rest: its error is joined into the one returned, and the batch is marked undone only
// when every action was, a teammate's ones the viewer does not see included. A batch that
// never changed a mailbox (all its actions were recorded in dry-run, or failed) has
// nothing to undo: that is a no-op, and the batch stays as it is. A batch the viewer does
// not see is ErrNotFound.
func (x *Exec) UndoBatch(ctx context.Context, v store.Viewer, batchID int64) (Undid, error) {
	if _, err := x.Store.VisibleBatch(ctx, v, batchID); err != nil {
		return Undid{}, err
	}
	acts, err := x.Store.VisibleBatchActions(ctx, v, batchID)
	if err != nil {
		return Undid{}, err
	}
	var u Undid
	emails := map[int64]bool{}
	changed := false // the batch changed a mailbox at some point
	var todo []store.Action
	for _, a := range slices.Backward(acts) {
		changed = changed || a.Status == store.ActionDone || a.Status == store.ActionUndone
		if a.Status == store.ActionDone {
			todo = append(todo, a)
		}
	}
	var errs []error
	for i, err := range x.undoEach(ctx, todo) {
		if err != nil {
			u.Failed++
			errs = append(errs, fmt.Errorf("action %d: %w", todo[i].ID, err))
			continue
		}
		u.Actions++
		emails[todo[i].MessageID] = true
	}
	u.Emails = len(emails)
	if len(errs) > 0 {
		return u, errors.Join(errs...)
	}
	if !changed {
		return u, nil
	}
	all, err := x.Store.BatchActions(ctx, batchID)
	if err != nil {
		return u, err
	}
	if slices.ContainsFunc(all, func(a store.Action) bool { return a.Status == store.ActionDone }) {
		return u, nil // what someone else's mailbox holds of it is still in effect
	}
	return u, x.Store.SetBatchStatus(ctx, batchID, store.BatchUndone)
}

// Correction is someone saying a message belongs to another rule.
type Correction struct {
	By          store.Viewer // who corrects: they must see the message, and the rule is their tenant's
	MessageID   int64
	RightRuleID int64 // 0 = keep in the inbox
	// Always also stores a user sender rule, so future mail goes the same way: for the
	// message's sender (rules.MatchAddress) or its whole domain (rules.MatchDomain). "" = no.
	Always string
	Review bool // an answer given in Needs review, as opposed to a fix made from the feed
}

// Correct fixes one message: it undoes what was done to it (newest first), applies the
// right rule's actions, or none for "keep", and records the correction, which deletes the
// learned sender rule for that sender and, with Always, stores a user sender rule
// instead. The new actions are one batch, whose id is returned. It also resolves a message
// waiting in Needs review. When the new actions cannot be applied, what was undone stays
// undone; the row as it now is goes out as message.processed all the same, after the
// action.undone events, so a screen that shows the email does not keep the old picture.
// An email waiting in Needs review that is no longer where MailRules saw it is taken off
// the queue instead, with nothing done to any mailbox, and the error is ErrLeftReview.
func (x *Exec) Correct(ctx context.Context, c Correction) (batchID int64, err error) {
	msg, err := x.Store.VisibleMessage(ctx, c.By, c.MessageID)
	if err != nil {
		return 0, err
	}
	tenant := c.By.TenantID
	acts := []rules.Action{{Type: rules.ActKeep}}
	if c.RightRuleID != 0 {
		rule, err := x.Store.Rule(ctx, tenant, c.RightRuleID)
		if err != nil {
			return 0, err
		}
		acts = rule.Actions
	}
	defer x.Accounts.Lock(msg.AccountID)()
	// Read it again now that the processor is held: it may have just decided the email, asked
	// to by "Sort again" in another window. This answer then corrects that decision.
	if msg, err = x.Store.Message(ctx, msg.ID); err != nil {
		return 0, err
	}

	// An email waiting in Needs review has not been touched by MailRules, so it should be
	// where its row saw it. If the user moved or deleted it since, there is nothing to answer.
	at := msg.Location()
	if msg.State == store.StateReview {
		if at, err = x.reviewed(ctx, tenant, msg); err != nil {
			return 0, err
		}
	}
	row, err := x.Store.MessageActivity(ctx, msg.ID)
	if err != nil {
		return 0, err
	}
	if batchID, err = x.Store.CreateBatch(ctx, tenant, store.BatchCorrection, store.BatchRunning, x.now()); err != nil {
		return 0, err
	}
	status := store.BatchFailed
	defer func() {
		recCtx := context.WithoutCancel(ctx)
		err = errors.Join(err, x.Store.SetBatchStatus(recCtx, batchID, status))
		if row, rowErr := x.Store.MessageActivity(recCtx, msg.ID); rowErr == nil {
			x.Hub.Publish(tenant, msg.AccountID, events.MessageProcessed, row)
		}
	}()

	for _, a := range slices.Backward(row.Actions) {
		if err := x.undo(ctx, a.ID); err != nil {
			return batchID, fmt.Errorf("undo action %d: %w", a.ID, err)
		}
	}
	seen := msg.Location()
	if msg, err = x.Store.Message(ctx, msg.ID); err != nil { // the undo may have moved it
		return batchID, err
	}
	if msg.Location() != seen {
		at = msg.Location()
	}
	if _, err := x.Apply(ctx, DecisionRecord{MessageID: msg.ID, Ref: at}, acts, batchID); err != nil {
		if errors.Is(err, mail.ErrNotFound) { // moved or deleted outside MailRules since it was left there
			return batchID, errors.Join(ErrGone, err)
		}
		return batchID, err
	}

	example, err := json.Marshal(message.Summary{
		AccountID: msg.AccountID, From: msg.FromAddr, FromDomain: msg.FromDomain, To: msg.ToAddrs, Subject: msg.Subject,
		Body: msg.Snippet, ListID: msg.ListID, HasAttachment: msg.HasAttachment, SizeKB: float64(msg.Size) / 1024,
		ReceivedAt: time.Unix(msg.ReceivedAt, 0).UTC(), IsContact: msg.Signals.Contact, RepliedBefore: msg.Signals.RepliedBefore,
		IsBulk: msg.Signals.Bulk, IsNoreply: msg.Signals.Noreply, DMARC: msg.Signals.DMARC,
	})
	if err != nil {
		return batchID, fmt.Errorf("encode example: %w", err)
	}
	corr := store.Correction{MessageID: msg.ID, RightRuleID: c.RightRuleID, Example: string(example), CreatedAt: x.now()}
	if row.Decision != nil {
		corr.WrongRuleID = row.Decision.RuleID
	}
	if c.Review {
		corr.Kind = store.CorrectionReview
	}
	if _, err := x.Store.AddCorrection(ctx, tenant, c.By.UserID, corr, c.Always); err != nil {
		return batchID, err
	}
	status = store.BatchDone
	return batchID, nil
}

// reviewed returns where an email waiting in Needs review is now. When it is no longer
// there (and a Message-ID search of a rebuilt folder does not find it), the email leaves
// the queue as skipped, the state of an email no longer where its row saw it, the row goes
// out as message.processed, and the error is ErrLeftReview. In the tenant's dry-run the
// server is not asked, as Apply does not ask it either.
func (x *Exec) reviewed(ctx context.Context, tenantID int64, msg store.Message) (mail.MsgRef, error) {
	at := msg.Location()
	dry, err := x.Store.DryRun(ctx, tenantID, x.DryRunDefault)
	if err != nil || dry {
		return at, err
	}
	mb, err := x.Accounts.Mailbox(msg.AccountID)
	if err != nil {
		return at, err
	}
	ref, err := find(ctx, mb, at, msg.MessageID, at)
	if !errors.Is(err, ErrGone) {
		return ref, err
	}
	recCtx := context.WithoutCancel(ctx)
	if err := x.Store.SetMessageState(recCtx, msg.ID, store.StateSkipped, msg.Attempts, 0); err != nil {
		return at, err
	}
	if row, err := x.Store.MessageActivity(recCtx, msg.ID); err == nil {
		x.Hub.Publish(tenantID, msg.AccountID, events.MessageProcessed, row)
	}
	return at, ErrLeftReview
}

// UndoSince reverses every action on the mailboxes the viewer sees made at or after since
// that is still in effect, newest first: "undo the last hour". With ruleID it only takes
// the actions that rule led to. The run is recorded as one batch of kind undo in the
// viewer's tenant, whose id is returned with what was undone and how many actions could
// not be (their message is gone, or its account is not connected). One that cannot be
// undone does not stop the rest.
func (x *Exec) UndoSince(ctx context.Context, v store.Viewer, ruleID, since int64) (batchID int64, u Undid, err error) {
	// What is older than the undo window is not looked at: it could only fail as too old.
	acts, err := x.Store.DoneActionsSince(ctx, v, ruleID, max(since, x.now()-store.UndoDays*24*3600))
	if err != nil {
		return 0, Undid{}, err
	}
	batchID, u, _, err = x.undoAll(ctx, v.TenantID, acts)
	return batchID, u, err
}

// UndoMessage reverses everything still in effect on one message the viewer sees, newest
// first, as one batch of kind undo: "undo this email" in one step. An action that cannot
// be undone does not stop the others; why is the first such failure (ErrGone when the
// message is gone), nil when there was none. A message the viewer does not see is
// ErrNotFound.
func (x *Exec) UndoMessage(ctx context.Context, v store.Viewer, messageID int64) (batchID int64, u Undid, why, err error) {
	if _, err := x.Store.VisibleMessage(ctx, v, messageID); err != nil {
		return 0, Undid{}, nil, err
	}
	all, err := x.Store.MessageActions(ctx, messageID)
	if err != nil {
		return 0, Undid{}, nil, err
	}
	var acts []store.Action
	for _, a := range slices.Backward(all) {
		if a.Status == store.ActionDone { // as in "undo everything since"
			acts = append(acts, a)
		}
	}
	return x.undoAll(ctx, v.TenantID, acts)
}

// undoAll undoes acts in the order given and records the run as one undo batch of the tenant.
func (x *Exec) undoAll(ctx context.Context, tenantID int64, acts []store.Action) (batchID int64, u Undid, why, err error) {
	if batchID, err = x.Store.CreateBatch(ctx, tenantID, store.BatchUndo, store.BatchRunning, x.now()); err != nil {
		return 0, Undid{}, nil, err
	}
	emails := map[int64]bool{}
	for i, err := range x.undoEach(ctx, acts) {
		if err != nil {
			u.Failed++
			if why == nil {
				why = err
			}
			continue
		}
		u.Actions++
		emails[acts[i].MessageID] = true
	}
	u.Emails = len(emails)
	status := store.BatchDone
	if u.Failed > 0 {
		status = store.BatchFailed
	}
	recCtx := context.WithoutCancel(ctx)
	return batchID, u, why, errors.Join(
		x.Store.SetBatchProgress(recCtx, batchID, len(acts), u.Actions), x.Store.SetBatchStatus(recCtx, batchID, status))
}

package schedule

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/actions"
	"github.com/TurtleByte-IN/mailrules/internal/composer"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/message"
	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/pipeline"
	"github.com/TurtleByte-IN/mailrules/internal/rules"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

const (
	// scanLimit is how many emails of one folder a run looks at for the first time, newest
	// first, as a manual check does. An older backlog follows in the next runs.
	scanLimit = composer.MaxLimit
	// modelTries is how many emails the model may fail on before a run stops asking it.
	modelTries = 5
	// askAgain is when an email no model may be asked about now is looked at again: none is set
	// up, or the month's allowance is used up.
	askAgain = 24 * time.Hour
)

// Item is an email a rule matches now: what the next run takes.
type Item struct {
	composer.CheckRow
	seen store.Seen
}

// Kept says how many emails a chosen rule matches but for an "always keep" sender, and names one.
type Kept struct {
	Count                 int
	From, Subject, Folder string
	AccountID             int64
}

// scan is what a schedule's rules find in its mailboxes now. It changes no mailbox.
type scan struct {
	items     []Item       // newest first
	seen      []store.Seen // what was learned of every email looked at
	kept      Kept
	offline   []int64 // mailboxes that could not be reached, or read to the end
	undecided int     // emails the model could not be asked about
	listed    int     // emails in the folders
	left      int     // of those, the ones left for later runs (scanLimit)
}

// ruleset is what a schedule decides with.
type ruleset struct {
	rules   []rules.Rule       // the chosen ones that are on, in their usual order
	keep    []rules.SenderRule // the "always keep" senders: they protect. No other sender rule moves mail here
	print   string             // the chosen rules' fingerprint
	senders string             // the keep senders'
	trash   string             // where a trash action moves mail; "" = the server's own Trash
	dry     bool               // the tenant's dry-run switch
}

// load reads the rules and settings a schedule decides with. The fingerprint holds what the
// person saw when they checked the emails: the chosen rules that are on, in their order, and
// where trashed mail goes. A rule's name or its place among rules that were not chosen is not
// in it.
func (s *Service) load(ctx context.Context, c store.Schedule) (ruleset, error) {
	var set ruleset
	all, err := s.Store.Rules(ctx, c.TenantID)
	if err != nil {
		return set, err
	}
	senders, err := s.Store.SenderRules(ctx, c.TenantID)
	if err != nil {
		return set, err
	}
	toFolder, err := s.Store.TrashToFolder(ctx, c.TenantID)
	if err != nil {
		return set, err
	}
	if set.dry, err = s.Store.DryRun(ctx, c.TenantID, s.DryRunDefault); err != nil {
		return set, err
	}
	if toFolder {
		set.trash = actions.TrashFolder
	}
	type print struct {
		ID         int64
		Intent     string
		Conditions rules.Cond
		Exceptions rules.Cond
		Actions    []rules.Action
		Stack      bool
		Model      string
		Min        *float64
		Account    int64
	}
	var prints []print
	for _, r := range all {
		if r.Enabled && slices.Contains(c.RuleIDs, r.ID) {
			set.rules = append(set.rules, r)
			prints = append(prints, print{r.ID, r.Intent, r.Conditions, r.Exceptions, r.Actions, r.Stack, r.Model, r.MinConfidence, r.AccountID})
		}
	}
	var keeps []string
	for _, r := range senders {
		if r.Verdict == rules.VerdictKeep {
			set.keep = append(set.keep, r)
			keeps = append(keeps, r.MatchType+" "+r.Value)
		}
	}
	slices.Sort(keeps)
	set.print, set.senders = sign([]any{prints, set.trash}), sign(keeps)
	return set, nil
}

func sign(v any) string {
	b, _ := json.Marshal(v) // plain values always encode
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// folderWork is one folder of one mailbox to look through.
type folderWork struct {
	tester composer.Tester
	refs   []mail.MsgRef
	known  map[uint32]store.Seen
	dest   map[string]string // where archive, junk and trash go in this mailbox
}

// scan looks through the schedule's mailboxes and folders with set's rules, reading only
// emails it does not know yet or that are due to be looked at again, and asks the model only
// where no answer is on record. every says to look at what is on record in dry-run as well (a
// person checking), fresh that the schedule is new or its rules changed: what it knew does not
// count then, nor is anything stored here. progress is never called concurrently.
func (s *Service) scan(ctx context.Context, c store.Schedule, set ruleset, every, fresh bool, progress func(done, total int)) (scan, error) {
	var out scan
	now := s.now()
	// A sender the person keeps, or no longer keeps, since the last run.
	rekept := c.Senders != set.senders
	var work []folderWork
	offline := func(id int64, err error) {
		if !slices.Contains(out.offline, id) {
			out.offline = append(out.offline, id)
		}
		slog.WarnContext(ctx, "a scheduled cleanup could not read a mailbox", "schedule", c.ID, "account", id, "error", err.Error())
	}
	for _, id := range c.AccountIDs {
		acct, err := s.Store.VisibleAccount(ctx, c.Viewer(), id)
		if errors.Is(err, store.ErrNotFound) {
			continue // removed, or no longer shared with the schedule's owner
		}
		if err != nil {
			return out, err
		}
		mb, err := s.Mailbox(id)
		if err != nil {
			offline(id, err)
			continue
		}
		decider, err := s.Decider(ctx, c.Viewer(), acct)
		if err != nil {
			return out, err
		}
		decider.Now = now
		folders, err := s.Store.Folders(ctx, id)
		if err != nil {
			return out, err
		}
		dest := map[string]string{rules.ActTrash: set.trash}
		for _, f := range folders {
			switch {
			case f.SpecialUse == mail.RoleArchive:
				dest[rules.ActArchive] = f.Name
			case f.SpecialUse == mail.RoleJunk:
				dest[rules.ActJunk] = f.Name
			case f.SpecialUse == mail.RoleTrash && set.trash == "":
				dest[rules.ActTrash] = f.Name
			}
		}
		for _, folder := range c.Folders {
			refs, listed, err := mb.FetchSince(ctx, folder, time.Time{}, 0) // the whole folder, oldest first: UIDs alone
			if errors.Is(err, mail.ErrNoFolder) {
				continue // the schedule's other mailboxes have it
			}
			if err != nil {
				if ctx.Err() != nil {
					return out, ctx.Err()
				}
				offline(id, err)
				break
			}
			out.listed += listed
			w := folderWork{known: map[uint32]store.Seen{}, dest: dest,
				tester: composer.Tester{Store: s.Store, Mailbox: mb, AccountID: id, Decider: decider, BodyChars: s.BodyChars}}
			if c.ID != 0 && len(refs) > 0 {
				if w.known, err = s.known(ctx, c, refs, fresh); err != nil {
					return out, err
				}
			}
			first := 0 // emails looked at for the first time
			for _, ref := range slices.Backward(refs) {
				was, seen := w.known[ref.UID]
				switch {
				case !seen && first == scanLimit:
					out.left++
					continue
				case !seen:
					first++
				case was.State == store.SeenNever, was.State == store.SeenDone,
					was.State == store.SeenWait && was.NextAt > now.Unix(),
					was.State == store.SeenKept && !rekept && !every,
					was.State == store.SeenDry && !every:
					continue
				}
				w.refs = append(w.refs, ref)
			}
			work = append(work, w)
		}
	}

	total, done := 0, 0
	for _, w := range work {
		total += len(w.refs)
	}
	var mu sync.Mutex
	report := func() {
		if progress != nil {
			progress(done, total)
		}
	}
	report()
	for _, w := range work {
		id := w.tester.AccountID
		if slices.Contains(out.offline, id) {
			continue
		}
		rs := slices.DeleteFunc(slices.Clone(set.rules), func(r rules.Rule) bool { return r.AccountID != 0 && r.AccountID != id })
		err := w.tester.Each(ctx, w.refs, func(ctx context.Context, i int, sum *message.Summary) error {
			var v verdict
			if sum != nil {
				was := w.known[w.refs[i].UID]
				was.Ref = w.refs[i]
				mu.Lock()
				skipModel := out.undecided >= modelTries
				mu.Unlock()
				var err error
				if v, err = s.judge(ctx, c, w, rs, set.keep, *sum, was, skipModel); err != nil {
					return err
				}
				if v.asked && c.ID != 0 && !fresh { // an answer was paid for: kept at once, whatever becomes of the run
					if err := s.Store.SaveSeen(ctx, c, []store.Seen{v.seen}); err != nil {
						return err
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			done++
			report()
			switch {
			case sum == nil: // gone since the folder was listed
				return nil
			case v.undecided:
				out.undecided++
				return nil
			case v.seen.State == store.SeenKept:
				if out.kept.Count == 0 {
					out.kept = Kept{From: sum.From, Subject: sum.Subject, Folder: w.refs[i].Folder, AccountID: id}
				}
				out.kept.Count++
			case v.seen.State == store.SeenDue:
				out.items = append(out.items, Item{seen: v.seen,
					CheckRow: composer.CheckRow{Ref: w.refs[i], From: sum.From, Subject: sum.Subject, ReceivedAt: sum.ReceivedAt.Unix(), Outcome: v.out}})
			}
			out.seen = append(out.seen, v.seen)
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			offline(id, err) // the connection was lost on the way: the whole mailbox waits for the next run
		}
	}
	out.items = slices.DeleteFunc(out.items, func(it Item) bool { return slices.Contains(out.offline, it.Ref.AccountID) })
	slices.SortStableFunc(out.items, func(a, b Item) int {
		return cmp.Or(cmp.Compare(b.ReceivedAt, a.ReceivedAt), cmp.Compare(a.Ref.AccountID, b.Ref.AccountID), cmp.Compare(b.Ref.UID, a.Ref.UID))
	})
	return out, nil
}

// known is what the schedule knows of the folder refs list, after dropping what it knew of
// emails that are gone. With fresh, only the emails it must never take count.
func (s *Service) known(ctx context.Context, c store.Schedule, refs []mail.MsgRef, fresh bool) (map[uint32]store.Seen, error) {
	at := refs[0]
	known, err := s.Store.SeenIn(ctx, c, at.AccountID, at.Folder, at.UIDValidity)
	if err != nil {
		return nil, err
	}
	if fresh {
		for uid, e := range known {
			if e.State != store.SeenNever {
				delete(known, uid)
			}
		}
		return known, nil
	}
	here := make(map[uint32]bool, len(refs))
	for _, r := range refs {
		here[r.UID] = true
	}
	var gone []uint32
	for uid := range known {
		if !here[uid] {
			gone = append(gone, uid)
		}
	}
	return known, s.Store.ForgetSeen(ctx, c, at.AccountID, at.Folder, at.UIDValidity, gone)
}

// verdict is what was settled for one email. undecided: the model failed, so nothing was.
type verdict struct {
	seen      store.Seen
	out       pipeline.Outcome // for SeenDue
	asked     bool             // the model was asked now
	undecided bool
}

// answer is a model's yes as a schedule keeps it, until the email is taken.
type answer struct {
	Result        rules.Result
	RuleName      string
	Reason        string
	Model         string
	Probabilities map[int64]float64
}

func (a answer) outcome() pipeline.Outcome {
	return pipeline.Outcome{Result: a.Result, RuleName: a.RuleName, Reason: a.Reason, Asked: true,
		Usage: models.Usage{Model: a.Model}, Probabilities: a.Probabilities}
}

// judge settles one email: which rule takes it now, if any, or from when one may.
func (s *Service) judge(ctx context.Context, c store.Schedule, w folderWork, rs []rules.Rule, keep []rules.SenderRule,
	sum message.Summary, was store.Seen, skipModel bool) (verdict, error) {
	d := w.tester.Decider
	v := verdict{seen: was}
	if ids := sum.Headers["Message-Id"]; len(ids) > 0 {
		v.seen.MessageID = strings.TrimSuffix(strings.TrimPrefix(ids[0], "<"), ">")
	}
	end := func(state string, next int64) (verdict, error) {
		v.seen.State, v.seen.NextAt = state, next
		if state != store.SeenDue {
			v.seen.Answer = ""
		}
		return v, nil
	}
	if slices.ContainsFunc(d.Own, func(a string) bool { return strings.EqualFold(a, sum.From) }) {
		return end(store.SeenDone, 0)
	}
	looked := c.ID == 0
	for {
		open := slices.DeleteFunc(slices.Clone(rs), func(r rules.Rule) bool { return slices.Contains(v.seen.Asked, r.ID) })
		opt := rules.Options{MinConfidence: d.MinConfidence, Now: d.Now}
		ev := rules.Evaluate(sum, open, nil, opt)
		if v.seen.Answer == "" && len(ev.Candidates) == 0 && len(ev.Final.Actions) == 0 {
			if next := rules.NextAge(open, sum.ReceivedAt, d.Now); !next.IsZero() {
				return end(store.SeenWait, next.Unix())
			}
			return end(store.SeenDone, 0)
		}
		if k := rules.Evaluate(sum, nil, keep, opt); k.Final.Stage == rules.StageSender {
			ans := v.seen.Answer
			v, err := end(store.SeenKept, 0)
			v.seen.Answer = ans // should the person stop keeping the sender, it was paid for
			return v, err
		}
		if !looked { // before a model is asked: what the schedule did is free to look up
			looked = true
			left, acted, err := s.Store.ScheduleTook(ctx, c, was.Ref, v.seen.MessageID)
			if err != nil {
				return v, err
			}
			if left {
				return end(store.SeenNever, 0)
			}
			if len(acted) > 0 {
				v.through(acted...)
				if v.seen.Answer != "" {
					v.seen.Answer = ""
				}
				continue
			}
		}
		if v.seen.Answer != "" {
			var a answer
			if err := json.Unmarshal([]byte(v.seen.Answer), &a); err != nil {
				return v, fmt.Errorf("decode a stored answer: %w", err)
			}
			v.out = a.outcome()
		} else {
			if skipModel && len(ev.Candidates) > 0 {
				v.undecided = true
				return v, nil
			}
			var err error
			v.out, err = d.Settle(ctx, sum, open, nil)
			if errors.Is(err, pipeline.ErrModel) && ctx.Err() == nil {
				slog.WarnContext(ctx, "a scheduled cleanup could not ask the model", "schedule", c.ID, "account", was.Ref.AccountID, "error", err.Error())
				v.undecided = true
				return v, nil
			}
			if err != nil {
				return v, err
			}
			if v.out.Unasked {
				return end(store.SeenWait, d.Now.Add(askAgain).Unix())
			}
			if v.out.Asked {
				v.asked = true
				for _, r := range ev.Candidates {
					v.through(r.ID)
				}
			}
			if v.out.Review || len(v.out.Actions) == 0 {
				if !v.out.Asked {
					return end(store.SeenDone, 0)
				}
				continue // the model said no, or was not sure: the other rules may still get their turn
			}
		}
		if !w.changes(v.out.Actions, was.Ref.Folder) {
			v.through(v.out.RuleID) // it is where the rule wants it
			v.seen.Answer = ""
			continue
		}
		if v.out.Asked && v.seen.Answer == "" {
			b, err := json.Marshal(answer{Result: v.out.Result, RuleName: v.out.RuleName, Reason: v.out.Reason, Model: v.out.Usage.Model, Probabilities: v.out.Probabilities})
			if err != nil {
				return v, fmt.Errorf("encode an answer: %w", err)
			}
			v.seen.Answer = string(b)
		}
		return end(store.SeenDue, 0)
	}
}

// through notes rules that are through with the email.
func (v *verdict) through(ids ...int64) {
	asked := slices.Clone(v.seen.Asked) // not the slice the store handed out
	for _, id := range ids {
		if !slices.Contains(asked, id) {
			asked = append(asked, id)
		}
	}
	v.seen.Asked = asked
}

// changes reports whether acts would change anything about an email in folder.
func (w folderWork) changes(acts []rules.Action, folder string) bool {
	return slices.ContainsFunc(acts, func(a rules.Action) bool {
		switch a.Type {
		case rules.ActKeep:
			return false
		case rules.ActMove:
			return !sameFolder(a.Folder, folder)
		case rules.ActArchive, rules.ActTrash, rules.ActJunk:
			return !sameFolder(w.dest[a.Type], folder)
		}
		return true
	})
}

// sameFolder compares folder names; INBOX is the one IMAP name that has no case.
func sameFolder(a, b string) bool {
	return a == b || strings.EqualFold(a, "INBOX") && strings.EqualFold(b, "INBOX")
}

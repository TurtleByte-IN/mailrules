package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/TurtleByte-IN/mailrules/internal/actions"
	"github.com/TurtleByte-IN/mailrules/internal/rules"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// maxSnippet is the most message text the API ever returns.
const maxSnippet = 200

type decisionJSON struct {
	ID         int64   `json:"id"`
	Stage      string  `json:"stage"`
	RuleID     *int64  `json:"rule_id"` // null = no rule, or the rule has been deleted (rule_name still says which)
	RuleName   string  `json:"rule_name"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
	Model      string  `json:"model"`
	TokensIn   int     `json:"tokens_in"`
	TokensOut  int     `json:"tokens_out"`
	CostUSD    float64 `json:"cost_usd"`
	LatencyMS  int64   `json:"latency_ms"`
	CreatedAt  int64   `json:"created_at"`
	// SenderSource is who made the sender rule that settled the email: user | learned. null
	// for other stages, and for a sender decision too old to say.
	SenderSource *string `json:"sender_source"`
	// ModelFailed: MailRules gave up on the email because the decision model could not be asked.
	ModelFailed bool `json:"model_failed"`
}

type actionJSON struct {
	ID         int64  `json:"id"`
	MessageID  int64  `json:"message_id"`
	AccountID  int64  `json:"account_id"`
	DecisionID *int64 `json:"decision_id"`
	BatchID    *int64 `json:"batch_id"`
	Kind       string `json:"kind"`
	Folder     string `json:"folder"` // the destination a move names; empty otherwise
	FromFolder string `json:"from_folder"`
	ToFolder   string `json:"to_folder"` // where the message was afterwards; empty unless the action was done
	Status     string `json:"status"`
	Error      string `json:"error"`
	CreatedAt  int64  `json:"created_at"`
	UndoneAt   *int64 `json:"undone_at"`
}

// activityJSON is one row of the feed: an email (never its body: at most a snippet), the
// decision made for it and what was done.
type activityJSON struct {
	ID            int64         `json:"id"`
	AccountID     int64         `json:"account_id"`
	From          string        `json:"from"`
	FromName      string        `json:"from_name"` // the From display name; empty when the email had none
	FromDomain    string        `json:"from_domain"`
	Subject       string        `json:"subject"`
	Snippet       string        `json:"snippet"`
	ReceivedAt    *int64        `json:"received_at"`
	CreatedAt     int64         `json:"created_at"`
	ActedAt       int64         `json:"acted_at"`
	HasAttachment bool          `json:"has_attachment"`
	State         string        `json:"state"`
	Decision      *decisionJSON `json:"decision"`
	Actions       []actionJSON  `json:"actions"`
	Outcome       string        `json:"outcome"`  // what became of the email, as a sentence to show
	Undoable      bool          `json:"undoable"` // at least one action is in effect and can be undone
	// Correction is the user's latest word on this email, which overrules Decision.
	Correction *correctionJSON `json:"correction"`
}

type correctionJSON struct {
	Kind      string `json:"kind"`    // correction (fixed from the feed) | review (answered in Needs review)
	RuleID    *int64 `json:"rule_id"` // null = keep in the inbox
	RuleName  string `json:"rule_name"`
	CreatedAt int64  `json:"created_at"`
}

// What one action did, and what it would do, as the words of an outcome sentence. A move
// names its folder, and so does a trash: see trashFolder.
var outcomeWords = map[string][2]string{
	rules.ActMove: {"moved to ", "move to "}, rules.ActArchive: {"archived", "archive"}, rules.ActTrash: {"moved to ", "move to "},
	rules.ActJunk: {"moved to Junk", "move to Junk"}, rules.ActFlag: {"flagged", "flag"}, rules.ActUnflag: {"unflagged", "unflag"},
	rules.ActRead: {"read", "mark read"}, rules.ActUnread: {"unread", "mark unread"}, rules.ActKeep: {"kept in Inbox", "keep in Inbox"},
	store.ActionDraft: {"reply drafted", "draft a reply"},
}

// trashFolder is the folder a trash action names in words: the one it recorded, or Trash.
func trashFolder(a store.Action) string {
	if a.Folder != "" {
		return a.Folder
	}
	return "Trash"
}

// outcome says in one sentence what became of an email: "Moved to Food · read", "Kept in
// Inbox", "Would move to Food" (recorded in dry-run), "Undone · back in Inbox", "Failed:
// no Archive folder". It reads the actions of the latest decision or correction; earlier
// ones were undone by it or, in dry-run, never happened. A draft reply that failed does not
// make the email's outcome a failure: what the rule did to it stands, and the outcome says
// "no reply drafted" after it.
func outcome(row store.ActivityRow) string {
	var current []store.Action
	for _, a := range row.Actions {
		if last := row.Actions[len(row.Actions)-1]; a.BatchID == last.BatchID && a.DecisionID == last.DecisionID {
			current = append(current, a)
		}
	}
	if len(current) == 0 {
		if row.Message.State == store.StateSkipped {
			return "Kept in Inbox"
		}
		return "In Inbox" // not decided yet, or waiting in Needs review
	}
	dry := 0
	if slices.ContainsFunc(current, func(a store.Action) bool { return a.Status == store.ActionDryRun }) {
		dry = 1
	}
	var parts []string
	for _, a := range current {
		switch {
		case a.Kind == store.ActionDraft && a.Status == store.ActionFailed:
			parts = append(parts, "no reply drafted")
			continue
		case a.Status == store.ActionFailed:
			return "Failed: " + a.Error
		case a.Status == store.ActionUndone:
			continue
		}
		folder := a.Folder // only a move, or a trash, has a folder in the sentence
		switch a.Kind {
		case rules.ActTrash:
			folder = trashFolder(a)
		case store.ActionDraft:
			folder = ""
		}
		parts = append(parts, outcomeWords[a.Kind][dry]+folder)
	}
	if len(parts) == 0 {
		return "Undone · back in Inbox"
	}
	text := strings.Join(parts, " · ")
	if dry == 1 {
		return "Would " + text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

func toDecisionJSON(d store.Decision) decisionJSON {
	name := d.RuleName
	if d.RuleID == 0 && d.RuleVersion != 0 && name == "" {
		name = "Deleted rule" // decided before rule names were kept with the decision
	}
	out := decisionJSON{ID: d.ID, Stage: d.Stage, RuleID: ts(d.RuleID), RuleName: name, Confidence: d.Confidence, Reason: d.Reason,
		Model: d.Model, TokensIn: d.TokensIn, TokensOut: d.TokensOut, CostUSD: d.CostUSD, LatencyMS: d.LatencyMS, CreatedAt: d.CreatedAt, ModelFailed: d.ModelFailed}
	if d.SenderSource != "" {
		out.SenderSource = &d.SenderSource
	}
	return out
}

func toActionJSON(a store.Action) actionJSON {
	out := actionJSON{ID: a.ID, MessageID: a.MessageID, AccountID: a.AccountID, DecisionID: ts(a.DecisionID), BatchID: ts(a.BatchID),
		Kind: a.Kind, Folder: a.Folder, FromFolder: a.Before.Folder, Status: a.Status, Error: a.Error,
		CreatedAt: a.CreatedAt, UndoneAt: ts(a.UndoneAt)}
	if a.After != nil {
		out.ToFolder = a.After.Folder
		if a.Kind == store.ActionDraft {
			out.ToFolder = a.Folder // the email stays put; the reply went to Drafts
		}
	}
	return out
}

// activityJSON shapes a feed row. A row the user corrected has an action no decision led
// to; only then is the correction looked up.
func (s *server) activityJSON(ctx context.Context, row store.ActivityRow) activityJSON {
	m := row.Message
	out := activityJSON{ID: m.ID, AccountID: m.AccountID, From: m.FromAddr, FromName: m.FromName, FromDomain: m.FromDomain, Subject: m.Subject,
		Snippet: m.Snippet, ReceivedAt: ts(m.ReceivedAt), CreatedAt: m.CreatedAt, ActedAt: m.ActedAt, HasAttachment: m.HasAttachment, State: m.State,
		Actions: make([]actionJSON, 0, len(row.Actions)), Outcome: outcome(row)}
	if r := []rune(out.Snippet); len(r) > maxSnippet {
		out.Snippet = string(r[:maxSnippet])
	}
	if row.Decision != nil {
		d := toDecisionJSON(*row.Decision)
		out.Decision = &d
	}
	for _, a := range row.Actions {
		out.Actions = append(out.Actions, toActionJSON(a))
		out.Undoable = out.Undoable || a.Status == store.ActionDone && s.now().Unix()-a.CreatedAt <= store.UndoDays*24*3600
	}
	if slices.ContainsFunc(row.Actions, func(a store.Action) bool { return a.DecisionID == 0 }) {
		if cs, err := s.store.MessageCorrections(ctx, m.ID); err == nil && len(cs) > 0 {
			c := cs[len(cs)-1]
			out.Correction = &correctionJSON{Kind: c.Kind, RuleID: ts(c.RightRuleID), RuleName: c.RightRule, CreatedAt: c.CreatedAt}
		}
	}
	return out
}

var (
	stages = []string{"sender", "condition", "decider", "fallback", "none"}
	states = []string{store.StateNew, store.StateDecided, store.StateActed, store.StateReview, store.StateSkipped, store.StateError}
	kinds  = []string{rules.ActMove, rules.ActArchive, rules.ActTrash, rules.ActJunk, rules.ActFlag, rules.ActUnflag,
		rules.ActRead, rules.ActUnread, rules.ActKeep, store.ActionDraft}
)

// activityFilter reads the list parameters shared by the feed and Needs review:
// ?account=&rule=&stage=&status=&action=&outcome=&cursor=&limit=.
func activityFilter(w http.ResponseWriter, r *http.Request) (store.ActivityFilter, bool) {
	q := r.URL.Query()
	f := store.ActivityFilter{Stage: q.Get("stage"), State: q.Get("status"), Action: q.Get("action"), Outcome: q.Get("outcome"), Limit: 50}
	for name, dst := range map[string]*int64{"account": &f.AccountID, "rule": &f.RuleID} {
		if v := q.Get(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				invalid(w, name, "The "+name+" must be a positive integer.")
				return f, false
			}
			*dst = n
		}
	}
	if v := q.Get("cursor"); v != "" {
		var ok bool
		if f.After, ok = parseFeedCursor(v); !ok {
			invalid(w, "cursor", "The cursor is not one this list gave out.")
			return f, false
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			invalid(w, "limit", "The limit must be between 1 and 100.")
			return f, false
		}
		f.Limit = n
	}
	for name, c := range map[string]struct {
		got  string
		want []string
	}{"stage": {f.Stage, stages}, "status": {f.State, states}, "action": {f.Action, kinds}, "outcome": {f.Outcome, store.Outcomes}} {
		if c.got != "" && !slices.Contains(c.want, c.got) {
			invalid(w, name, "Unknown "+name+".")
			return f, false
		}
	}
	return f, true
}

// feedCursor writes where a page of the feed ends as "<acted_at>_<id>"; it is opaque to
// clients.
func feedCursor(c store.FeedCursor) string {
	return strconv.FormatInt(c.ActedAt, 10) + "_" + strconv.FormatInt(c.ID, 10)
}

func parseFeedCursor(s string) (store.FeedCursor, bool) {
	at, id, found := strings.Cut(s, "_")
	var c store.FeedCursor
	var errAt, errID error
	c.ActedAt, errAt = strconv.ParseInt(at, 10, 64)
	c.ID, errID = strconv.ParseInt(id, 10, 64)
	return c, found && errAt == nil && errID == nil && c.ActedAt >= 0 && c.ID > 0
}

// page lists one page of the feed. It asks for one row more than the page holds: when that
// row exists there is a next page, and the cursor is where the last row shown sits.
func (s *server) page(w http.ResponseWriter, r *http.Request, f store.ActivityFilter) (map[string]any, bool) {
	limit := f.Limit
	f.Limit++
	rows, err := s.store.Activity(r.Context(), viewer(r), f)
	if err != nil {
		internalError(w, r, err)
		return nil, false
	}
	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		c := feedCursor(rows[limit-1].Cursor())
		next = &c
	}
	items := make([]activityJSON, len(rows))
	for i, row := range rows {
		items[i] = s.activityJSON(r.Context(), row)
	}
	return map[string]any{"items": items, "next_cursor": next}, true
}

func (s *server) handleActivity(w http.ResponseWriter, r *http.Request) {
	f, ok := activityFilter(w, r)
	if !ok {
		return
	}
	if body, ok := s.page(w, r, f); ok {
		writeJSON(w, http.StatusOK, body)
	}
}

// handleReview lists the mail waiting in Needs review, newest first; each row's decision
// names the rule the model would have picked. total is the whole queue, for the nav badge;
// undecided is how much of it handleDecideAgain would take.
func (s *server) handleReview(w http.ResponseWriter, r *http.Request) {
	f, ok := activityFilter(w, r)
	if !ok {
		return
	}
	f.State = store.StateReview
	body, ok := s.page(w, r, f)
	if !ok {
		return
	}
	total, err := s.store.CountMessages(r.Context(), viewer(r), store.StateReview)
	if err != nil {
		internalError(w, r, err)
		return
	}
	undecided, err := s.store.CountUndecided(r.Context(), viewer(r))
	if err != nil {
		internalError(w, r, err)
		return
	}
	body["total"], body["undecided"] = total, undecided
	writeJSON(w, http.StatusOK, body)
}

type signalsJSON struct {
	Bulk          bool   `json:"bulk"`
	Noreply       bool   `json:"noreply"`
	IsContact     bool   `json:"is_contact"`
	RepliedBefore bool   `json:"replied_before"`
	DMARC         string `json:"dmarc"`
}

// traceStep is one line of the "Why this happened" panel.
type traceStep struct {
	Kind       string   `json:"kind"` // a decision stage, or action | correction
	Label      string   `json:"label"`
	Detail     string   `json:"detail"`
	RuleID     *int64   `json:"rule_id"`
	RuleName   string   `json:"rule_name"`
	Confidence *float64 `json:"confidence"`
	Model      string   `json:"model"`
	TokensIn   int      `json:"tokens_in"`
	TokensOut  int      `json:"tokens_out"`
	CostUSD    float64  `json:"cost_usd"`
	LatencyMS  int64    `json:"latency_ms"`
	Status     string   `json:"status"` // an action's status; empty for other kinds
	At         int64    `json:"at"`
	Active     bool     `json:"active"` // the step that settled where the email is now
	// Candidates is what the decision model gave each rule it chose between, likeliest
	// first; empty when it gives no such spread, and for steps that are not a decision.
	Candidates []candidateJSON `json:"candidates"`
}

type candidateJSON struct {
	RuleID      *int64  `json:"rule_id"` // null = none of the rules
	RuleName    string  `json:"rule_name"`
	Probability float64 `json:"probability"`
}

// candidates lists a decision's per-rule probabilities, likeliest first, named by the
// tenant's rules.
func (s *server) candidates(ctx context.Context, tenantID int64, d store.Decision) []candidateJSON {
	out := make([]candidateJSON, 0, len(d.Probabilities))
	if len(d.Probabilities) == 0 {
		return out
	}
	names := map[int64]string{}
	rs, _ := s.store.Rules(ctx, tenantID) // without the names the ids still say which rule
	for _, r := range rs {
		names[r.ID] = r.Name
	}
	for id, p := range d.Probabilities {
		out = append(out, candidateJSON{RuleID: ts(id), RuleName: names[id], Probability: p})
	}
	slices.SortFunc(out, func(a, b candidateJSON) int {
		return cmp.Or(cmp.Compare(b.Probability, a.Probability), cmp.Compare(a.RuleName, b.RuleName))
	})
	return out
}

type messageJSON struct {
	activityJSON
	To            []string    `json:"to"`
	ListID        string      `json:"list_id"`
	Size          int64       `json:"size"`
	Signals       signalsJSON `json:"signals"`
	Folder        string      `json:"folder"`         // where it arrived
	CurrentFolder string      `json:"current_folder"` // where MailRules last left it
	Attempts      int         `json:"attempts"`
	NextAttemptAt *int64      `json:"next_attempt_at"`
	Trace         []traceStep `json:"trace"`
}

var stageLabels = map[string]string{"sender": "Sender rules", "condition": "Conditions", "decider": "Decision model",
	"fallback": "Fallback model", "none": "No rule"}

var actionWords = map[string]string{rules.ActArchive: "Archived", rules.ActJunk: "Moved to Junk",
	rules.ActFlag: "Flagged", rules.ActUnflag: "Unflagged", rules.ActRead: "Marked read", rules.ActUnread: "Marked unread",
	rules.ActKeep: "Kept in the inbox"}

func actionDetail(a store.Action) string {
	text := actionWords[a.Kind]
	switch a.Kind {
	case rules.ActMove:
		text = "Moved to " + a.Folder
	case rules.ActTrash:
		text = "Moved to " + trashFolder(a)
	case store.ActionDraft:
		text = "Drafted a reply"
		if a.Folder != "" {
			text += " in " + a.Folder
		}
	}
	switch a.Status {
	case store.ActionDryRun:
		text += " (dry run: nothing was changed)"
	case store.ActionFailed:
		text += " (failed: " + a.Error + ")"
	case store.ActionUndone:
		text += " (undone)"
	}
	return text
}

// trace lays out, oldest first, every decision made for a message, every action taken on
// it and every correction made to it. The caller has checked that the viewer sees it.
func (s *server) trace(ctx context.Context, tenantID int64, row store.ActivityRow) ([]traceStep, error) {
	decisions, err := s.store.MessageDecisions(ctx, row.Message.ID)
	if err != nil {
		return nil, err
	}
	corrections, err := s.store.MessageCorrections(ctx, row.Message.ID)
	if err != nil {
		return nil, err
	}
	steps := []traceStep{}
	for _, d := range decisions {
		dj := toDecisionJSON(d)
		step := traceStep{Kind: d.Stage, Label: stageLabels[d.Stage], Detail: d.Reason, RuleID: dj.RuleID, RuleName: dj.RuleName,
			Model: d.Model, TokensIn: d.TokensIn, TokensOut: d.TokensOut, CostUSD: d.CostUSD, LatencyMS: d.LatencyMS, At: d.CreatedAt,
			Candidates: s.candidates(ctx, tenantID, d)}
		if d.Stage != "none" || d.Model != "" {
			step.Confidence = &d.Confidence
		}
		steps = append(steps, step)
	}
	for _, a := range row.Actions {
		steps = append(steps, traceStep{Kind: "action", Label: "Action", Detail: actionDetail(a), Status: a.Status, At: a.CreatedAt, Candidates: []candidateJSON{}})
	}
	for _, c := range corrections {
		step := traceStep{Kind: "correction", Label: "Your correction", Detail: "Kept in the inbox", RuleID: ts(c.RightRuleID), At: c.CreatedAt,
			Candidates: []candidateJSON{}}
		if c.RightRuleID != 0 {
			step.RuleName = c.RightRule
			step.Detail = "You chose " + c.RightRule
		}
		steps = append(steps, step)
	}
	// A correction is recorded after the actions it led to, so on equal times it stays last.
	slices.SortStableFunc(steps, func(a, b traceStep) int { return cmp.Compare(a.At, b.At) })
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Kind != "action" {
			steps[i].Active = true
			break
		}
	}
	return steps, nil
}

func (s *server) handleMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "message")
	if !ok {
		return
	}
	row, err := s.store.ActivityFor(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	trace, err := s.trace(r.Context(), viewer(r).TenantID, row)
	if err != nil {
		internalError(w, r, err)
		return
	}
	m := row.Message
	writeJSON(w, http.StatusOK, map[string]any{"message": messageJSON{
		activityJSON: s.activityJSON(r.Context(), row), To: append([]string{}, m.ToAddrs...), ListID: m.ListID, Size: m.Size,
		Signals: signalsJSON{m.Signals.Bulk, m.Signals.Noreply, m.Signals.Contact, m.Signals.RepliedBefore, m.Signals.DMARC},
		Folder:  m.Folder, CurrentFolder: m.Location().Folder, Attempts: m.Attempts, NextAttemptAt: ts(m.NextAttemptAt), Trace: trace,
	}})
}

// freeMail are the well-known domains anyone can get an address at. A sender rule for one
// of them would route every stranger's mail, so "always for this domain" is refused there.
var freeMail = []string{"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "yahoo.com", "icloud.com", "me.com",
	"mac.com", "proton.me", "protonmail.com", "aol.com", "gmx.com", "zoho.com", "fastmail.com"}

// correct is the body of both fix endpoints: file the message under another rule, or keep
// it in the inbox (rule_id null). review says the message was answered in Needs review.
func (s *server) correct(w http.ResponseWriter, r *http.Request, m store.Message, review bool) {
	messageID := m.ID
	var in struct {
		RuleID          *int64 `json:"rule_id"`
		AlwaysForSender bool   `json:"always_for_sender"`
		AlwaysFor       string `json:"always_for"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	c := actions.Correction{By: viewer(r), MessageID: messageID, Always: in.AlwaysFor, Review: review}
	if c.Always == "" && in.AlwaysForSender {
		c.Always = rules.MatchAddress
	}
	switch {
	case c.Always != "" && c.Always != rules.MatchAddress && c.Always != rules.MatchDomain:
		invalid(w, "always_for", "Choose address or domain.")
		return
	case c.Always != "" && !allowed(r, store.RoleAdmin):
		roleRequired(w, store.RoleAdmin, "make a rule for every email from a sender")
		return
	case c.Always == rules.MatchDomain && m.FromDomain == "":
		invalid(w, "always_for", "This email has no sender domain to make a rule for.")
		return
	case c.Always == rules.MatchDomain && slices.ContainsFunc(freeMail, func(d string) bool { return m.FromDomain == d || strings.HasSuffix(m.FromDomain, "."+d) }):
		writeError(w, http.StatusUnprocessableEntity, "domain_too_broad", "Anyone can have an address at "+m.FromDomain+
			", so a rule for the whole domain would catch mail from strangers. Make the rule for this sender's address instead.", "always_for")
		return
	}
	if in.RuleID != nil {
		if _, err := s.store.Rule(r.Context(), viewer(r).TenantID, *in.RuleID); err != nil {
			invalid(w, "rule_id", "No such rule.")
			return
		}
		c.RightRuleID = *in.RuleID
	}
	batchID, err := s.Exec.Correct(r.Context(), c)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	row, err := s.store.ActivityFor(r.Context(), viewer(r), messageID)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batch_id": batchID, "item": s.activityJSON(r.Context(), row)})
}

// handleMessageUndo undoes everything still in effect on one email, newest first, as one
// undo batch, and answers with the row as it is now. An action that cannot be undone does
// not stop the others; only when none could be undone is the request refused, with the
// reason of the first (409 message_gone when the email is gone).
func (s *server) handleMessageUndo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "message")
	if !ok {
		return
	}
	if _, err := s.store.VisibleMessage(r.Context(), viewer(r), id); err != nil {
		fail(w, r, err, "message")
		return
	}
	batchID, u, why, err := s.Exec.UndoMessage(r.Context(), viewer(r), id)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if u.Actions == 0 && u.Failed > 0 {
		fail(w, r, why, "message")
		return
	}
	row, err := s.store.ActivityFor(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batch_id": batchID, "item": s.activityJSON(r.Context(), row), "undone": u.Actions, "failed": u.Failed})
}

func (s *server) handleCorrect(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "message")
	if !ok {
		return
	}
	m, err := s.store.VisibleMessage(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	s.correct(w, r, m, false)
}

// handleReviewResolve settles a message waiting in Needs review: approve the suggested
// rule, choose another, or keep it in the inbox.
func (s *server) handleReviewResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "message_id", "message")
	if !ok {
		return
	}
	m, err := s.store.VisibleMessage(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "message")
		return
	}
	if m.State != store.StateReview {
		writeError(w, http.StatusConflict, "not_in_review", "This message is not waiting in Needs review.", "")
		return
	}
	s.correct(w, r, m, true)
}

// handleDecideAgain has the emails given up on because the decision model failed, in the
// mailboxes the person sees, decided again (store.DecideAgain). The mailboxes' own workers do
// it, so dry-run, the plan's allowance and the rules are looked at as for any email.
func (s *server) handleDecideAgain(w http.ResponseWriter, r *http.Request) {
	taken, err := s.store.DecideAgain(r.Context(), viewer(r), s.now().Unix())
	if err != nil {
		internalError(w, r, err)
		return
	}
	queued := 0
	for account, n := range taken {
		queued += n
		if s.WakeAccount != nil {
			s.WakeAccount(account)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": queued})
}

func (s *server) handleActionUndo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "action")
	if !ok {
		return
	}
	if _, err := s.store.VisibleAction(r.Context(), viewer(r), id); err != nil {
		fail(w, r, err, "action")
		return
	}
	if err := s.Exec.Undo(r.Context(), id); err != nil {
		fail(w, r, err, "action")
		return
	}
	a, err := s.store.Action(r.Context(), id)
	if err != nil {
		fail(w, r, err, "action")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": toActionJSON(a)})
}

type batchJSON struct {
	ID        int64          `json:"id"`
	Kind      string         `json:"kind"`
	Status    string         `json:"status"`
	Total     *int64         `json:"total"` // null = not counted up front (live batches)
	Done      int            `json:"done"`
	CreatedAt int64          `json:"created_at"`
	Actions   map[string]int `json:"actions"` // how many of the batch's own actions have each status
	// What a cleanup batch sorted and what its model calls have cost so far; null, empty
	// and zero for the other kinds.
	AccountID *int64  `json:"account_id"`
	Folder    string  `json:"folder"`
	Since     *int64  `json:"since"`
	Tokens    int     `json:"tokens"`
	CostUSD   float64 `json:"cost_usd"`
	Skipped   int     `json:"skipped"` // cleanup Sort: selected emails passed over because they moved since the check
	// What the cleanup's check covered: the most emails it was allowed and how many the range
	// held before that cut. null for the other kinds and for a cleanup made before it was recorded.
	Limit   *int64 `json:"limit"`
	Matched *int64 `json:"matched"`
	// RunID joins the batches of one manual run over several mailboxes: the same number on
	// each, one batch per mailbox (MAI-43). null for every other batch.
	RunID *int64 `json:"run_id"`
	// ScheduleRunID is the run of a cleanup schedule that made the batch; null for every other.
	ScheduleRunID *int64 `json:"schedule_run_id"`
}

// batchJSON adds the status counts of the batch's actions on the mailboxes v sees.
func (s *server) batchJSON(ctx context.Context, v store.Viewer, b store.Batch) (batchJSON, error) {
	out := batchJSON{ID: b.ID, Kind: b.Kind, Status: b.Status, Total: ts(int64(b.Total)), Done: b.Done, CreatedAt: b.CreatedAt,
		AccountID: ts(b.AccountID), Folder: b.Folder, Since: ts(b.Since), Tokens: b.Tokens, CostUSD: b.CostUSD, Skipped: b.Skipped, RunID: ts(b.RunID), ScheduleRunID: ts(b.ScheduleRun)}
	if b.ScanLimit > 0 {
		limit, matched := int64(b.ScanLimit), int64(b.ScanMatched)
		out.Limit, out.Matched = &limit, &matched
	}
	if b.Kind == store.BatchCleanup {
		total := int64(b.Total) // counted up front, so 0 means an empty selection
		out.Total = &total
	}
	var err error
	out.Actions, err = s.store.BatchActionCounts(ctx, v, b.ID)
	return out, err
}

// writeBatch answers with a batch the viewer sees, and after an undo with how it went.
func (s *server) writeBatch(w http.ResponseWriter, r *http.Request, id int64, extra map[string]any) {
	b, err := s.store.VisibleBatch(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "batch")
		return
	}
	bj, err := s.batchJSON(r.Context(), viewer(r), b)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if extra == nil {
		extra = map[string]any{}
	}
	extra["batch"] = bj
	writeJSON(w, http.StatusOK, extra)
}

func (s *server) handleBatch(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r, "id", "batch"); ok {
		s.writeBatch(w, r, id, nil)
	}
}

// handleBatchUndo undoes a batch's actions on the mailboxes the viewer sees, newest first.
// One that cannot be undone (its message is gone) does not stop the rest: the answer
// counts both, and the emails put back.
func (s *server) handleBatchUndo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "batch")
	if !ok {
		return
	}
	b, err := s.store.VisibleBatch(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "batch")
		return
	}
	if s.now().Unix()-b.CreatedAt > store.UndoDays*24*3600 {
		fail(w, r, actions.ErrTooOld, "batch")
		return
	}
	u, err := s.Exec.UndoBatch(r.Context(), viewer(r), id)
	if err != nil && u.Failed == 0 { // not an action that would not undo: the database, say
		internalError(w, r, err)
		return
	}
	s.writeBatch(w, r, id, undid(u))
}

// undid is the counts of an UndoResult.
func undid(u actions.Undid) map[string]any {
	return map[string]any{"undone": u.Actions, "emails": u.Emails, "failed": u.Failed}
}

// undoSince undoes everything done in the mailboxes the viewer sees since a time, by one
// rule or (ruleID 0) by all of them, and answers with the undo batch it was recorded as.
func (s *server) undoSince(w http.ResponseWriter, r *http.Request, ruleID, from int64) {
	batchID, u, err := s.Exec.UndoSince(r.Context(), viewer(r), ruleID, from)
	if err != nil {
		internalError(w, r, err)
		return
	}
	s.writeBatch(w, r, batchID, undid(u))
}

// handleUndoSince is "undo the last hour": everything done since ?since=.
func (s *server) handleUndoSince(w http.ResponseWriter, r *http.Request) {
	if from, ok := since(w, r); ok {
		s.undoSince(w, r, 0, from)
	}
}

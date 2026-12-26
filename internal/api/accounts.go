package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/mail/presets"
	"github.com/TurtleByte-IN/mailrules/internal/mail/publicnet"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

type presetJSON struct {
	Name           string `json:"name"`
	Label          string `json:"label"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	TLSMode        string `json:"tls_mode"`
	HelpURL        string `json:"help_url"`
	LocalPartLogin bool   `json:"local_part_login"`
	PasteLabel     string `json:"secret_label"` // what the provider calls the secret the user pastes
	// Password: the wizard connects it with a pasted password or app password. False for a
	// provider that takes only its own sign-in (Outlook), and for one a module's sign-in
	// form connects instead (FormURL).
	Password bool `json:"password"`
	// OneClickURL is where the browser starts the provider's sign-in, when a module of
	// this build signs in to the preset (ext.MailboxSignIn); null otherwise.
	OneClickURL *string `json:"one_click_url"`
	// FormURL is where the wizard posts the steps of the provider's sign-in form, when a
	// module of this build answers one (ext.MailboxForm); null otherwise.
	FormURL *string `json:"form_url"`
	// Workspace: on the Gmail preset when a module of this build signs in to Google, what
	// the wizard's separate Google Workspace tile shows; null otherwise.
	Workspace *workspaceJSON `json:"workspace"`
}

// accountJSON is an account as the API shows it. The password is not a field of
// store.Account either, so there is nothing here to leak.
type accountJSON struct {
	ID           int64    `json:"id"`
	Label        string   `json:"label"`
	Preset       string   `json:"preset"`
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	TLSMode      string   `json:"tls_mode"`
	Username     string   `json:"username"`
	WatchFolder  string   `json:"watch_folder"`
	Status       string   `json:"status"`
	LastError    string   `json:"last_error"`
	LastEventAt  *int64   `json:"last_event_at"` // when the status last changed
	LastMailAt   *int64   `json:"last_mail_at"`  // when the newest email seen arrived
	Capabilities []string `json:"capabilities"`
	CanMove      bool     `json:"can_move"`
	FolderCount  int      `json:"folder_count"`
	CreatedAt    int64    `json:"created_at"`
	Shared       bool     `json:"shared"` // everyone in the tenant sees it
	Mine         bool     `json:"mine"`   // the viewer owns it, so may manage it
	// CertFingerprint is the server certificate accepted for the account; empty when the
	// system's trust store decides.
	CertFingerprint string `json:"cert_fingerprint"`
	// OneClick: the mailbox signs in with one-click sign-in, through the module that signs
	// in to its preset, not with a password.
	OneClick bool `json:"one_click"`
	// Module: a module connected the mailbox, with one-click sign-in or through its sign-in
	// form, so its password and server are the module's and it reconnects through the
	// module (store.Account.Module).
	Module bool `json:"module"`
	// PlanEnded: its secret was deleted after the plan ended, which is why it stopped (LastError).
	PlanEnded bool `json:"plan_ended"`
}

// certJSON is a server certificate as the person checks it before accepting it.
type certJSON struct {
	Fingerprint string `json:"fingerprint"`
	Subject     string `json:"subject"`
	Issuer      string `json:"issuer"`
	NotBefore   int64  `json:"not_before"`
	NotAfter    int64  `json:"not_after"`
}

type folderJSON struct {
	Name       string `json:"name"`
	Delimiter  string `json:"delimiter"`
	SpecialUse string `json:"special_use"`
}

// accountJSON shapes an account as v sees it.
func (s *server) accountJSON(ctx context.Context, v store.Viewer, a store.Account) accountJSON {
	out := accountJSON{ID: a.ID, Label: a.Label, Preset: a.Preset, Host: a.Host, Port: a.Port, TLSMode: a.TLSMode,
		Username: a.Username, WatchFolder: a.WatchFolder, Status: a.Status, LastError: s.lastError(ctx, v, a),
		LastEventAt: ts(a.LastEventAt), Capabilities: append([]string{}, a.Capabilities...), CreatedAt: a.CreatedAt,
		Shared: a.Shared, Mine: a.UserID == v.UserID, CertFingerprint: a.CertFingerprint, OneClick: a.OAuth, Module: a.Module || a.OAuth}
	_, out.PlanEnded = store.PlanEndedError(a, store.PlanEndedReader{})
	for _, c := range a.Capabilities {
		out.CanMove = out.CanMove || c == "MOVE" || c == "UIDPLUS"
	}
	if folders, err := s.store.Folders(ctx, a.ID); err == nil {
		out.FolderCount = len(folders)
	}
	if at, err := s.store.LastMailAt(ctx, a.ID); err == nil {
		out.LastMailAt = ts(at)
	}
	return out
}

// lastError is a's LastError as v reads it. Why a mailbox stopped once the plan had ended follows the
// plan as it is now, the reader's role and whether the mailbox is theirs (store.PlanEndedError): all of
// it is read now, since an event stream outlives a change of any.
func (s *server) lastError(ctx context.Context, v store.Viewer, a store.Account) string {
	if _, ok := store.PlanEndedError(a, store.PlanEndedReader{}); !ok {
		return a.LastError
	}
	u, err := s.store.User(ctx, v.UserID)
	var p store.PlanState
	if err == nil {
		p, err = s.store.TenantPlan(ctx, v.TenantID, s.now().Unix())
	}
	if err != nil {
		slog.WarnContext(ctx, "could not read who sees a mailbox's status, or their plan; shown as stored", "account", a.ID, "error", err.Error())
		return a.LastError
	}
	says, _ := store.PlanEndedError(a, store.PlanEndedReader{Ended: p.Ended(), Owner: u.Role == store.RoleOwner, Mine: a.UserID == v.UserID})
	return says
}

func foldersJSON(folders []store.Folder) []folderJSON {
	out := make([]folderJSON, len(folders))
	for i, f := range folders {
		out[i] = folderJSON{f.Name, f.Delimiter, f.SpecialUse}
	}
	return out
}

// handlePresets lists the presets the wizard offers: every one that takes a password, and
// one that takes only its provider's sign-in (Outlook) when a module signs in to it.
func (s *server) handlePresets(w http.ResponseWriter, _ *http.Request) {
	var out []presetJSON
	for _, p := range presets.All() {
		oneClick, form := s.oneClickURL(p.Name), s.formURL(p.Name)
		if p.OAuthOnly && oneClick == nil {
			continue
		}
		// A provider a module's form connects (Proton through the operator's Bridge) has
		// only that tile: the password tile would point at a Bridge on the daemon's own
		// machine. This is the one place that decides it.
		password := !p.OAuthOnly && form == nil
		out = append(out, presetJSON{p.Name, p.Label, p.Host, p.Port, p.TLSMode, p.HelpURL, p.LocalPartLogin, p.PasteLabel, password, oneClick, form, s.workspace(p.Name)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

type accountInput struct {
	Preset      string `json:"preset"`
	Label       string `json:"label"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	TLSMode     string `json:"tls_mode"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	WatchFolder string `json:"watch_folder"`
	// CertFingerprint accepts the server certificate with this SHA-256 fingerprint, which
	// a test answered with cert_untrusted showed.
	CertFingerprint string `json:"cert_fingerprint"`
}

// certFingerprint reads an accepted fingerprint; "" is none. On a bad one it has answered.
func certFingerprint(w http.ResponseWriter, s string) (string, bool) {
	if strings.TrimSpace(s) == "" {
		return "", true
	}
	fp, err := mail.ParseFingerprint(s)
	if err != nil {
		invalid(w, "cert_fingerprint", "The certificate fingerprint is 64 hexadecimal digits, as SHA-256 fingerprints are shown.")
		return "", false
	}
	return fp, true
}

// account turns the wizard's form into an account, with the preset's defaults filled in.
func (in accountInput) account(w http.ResponseWriter) (store.Account, bool) {
	preset, ok := presets.Get(in.Preset)
	if !ok {
		invalid(w, "preset", "Choose a provider: icloud, gmail, fastmail, yahoo, zoho, proton or generic.")
		return store.Account{}, false
	}
	if preset.OAuthOnly {
		invalid(w, "preset", preset.Label+" takes no app password: connect it with one-click sign-in.")
		return store.Account{}, false
	}
	a := store.Account{Label: strings.TrimSpace(in.Label), Preset: preset.Name, Host: preset.Host, Port: preset.Port,
		TLSMode: preset.TLSMode, Username: strings.TrimSpace(in.Username), WatchFolder: strings.TrimSpace(in.WatchFolder)}
	if h := strings.TrimSpace(in.Host); h != "" {
		a.Host = h
	}
	if in.Port != 0 {
		a.Port = in.Port
	}
	if in.TLSMode != "" {
		a.TLSMode = in.TLSMode
	}
	if a.WatchFolder == "" {
		a.WatchFolder = "INBOX"
	}
	if a.Label == "" {
		a.Label = a.Username
	}
	switch {
	case a.Username == "":
		invalid(w, "username", "Enter the email address or username you sign in with.")
	case in.Password == "":
		invalid(w, "password", "Enter the app password.")
	case a.Host == "":
		invalid(w, "host", "Enter the IMAP server's host name.")
	case a.Port < 1 || a.Port > 65535:
		invalid(w, "port", "The port must be between 1 and 65535.")
	case a.TLSMode != presets.TLSImplicit && a.TLSMode != presets.TLSStartTLS:
		invalid(w, "tls_mode", "The TLS mode is implicit or starttls.")
	default:
		a.CertFingerprint, ok = certFingerprint(w, in.CertFingerprint)
		return a, ok
	}
	return store.Account{}, false
}

// connected is what a successful login found.
type connected struct {
	account store.Account // with the username that worked and the server's capabilities
	folders []store.Folder
	status  mail.FolderStatus // of the watch folder
	caps    mail.Caps
}

// firstConnect reads on a connection just made what first connect needs: the server's
// capabilities, the folders and the watch folder's position. It closes mb.
func firstConnect(ctx context.Context, mb mail.Mailbox, a store.Account) (connected, error) {
	defer mb.Close()
	c := connected{account: a, caps: mb.Capabilities()}
	c.account.Capabilities = c.caps.All
	folders, err := mb.Folders(ctx)
	if err != nil {
		return connected{}, err
	}
	for _, f := range folders {
		c.folders = append(c.folders, store.Folder{Name: f.Name, Delimiter: f.Delimiter, SpecialUse: f.SpecialUse})
	}
	if c.status, err = mb.Status(ctx, a.WatchFolder); err != nil {
		return connected{}, err
	}
	return c, nil
}

// notPublicMessage answers a server the hosted build does not connect to (mail.ErrNotPublic).
const notPublicMessage = "The hosted version of MailRules can only connect to mail servers on the public internet."

// publicOnly reports whether a's server must be on the public internet: in the hosted build
// (MAILRULES_MODE=cloud), for a server the person named rather than one a module chose
// (store.Account.Module). The daemon's connections hold to the same at dial time.
func (s *server) publicOnly(a store.Account) bool {
	return s.Settings.Env.Mode == "cloud" && !a.Module
}

// tryAccount logs in with credentials that are not stored yet, or with a one-click
// mailbox's stored secret, and reads what first connect needs. On failure it has answered
// already. The password is used for the login and nothing else; the error text sent to
// the browser is ours, not the server's. In the hosted build a server the person named
// that is not on the public internet is refused before anything is dialed, so the answer
// says nothing of what listens there.
func (s *server) tryAccount(w http.ResponseWriter, r *http.Request, a store.Account, password string) (connected, bool) {
	refuse := func(code, message, path string) (connected, bool) {
		writeError(w, http.StatusUnprocessableEntity, code, message, path)
		return connected{}, false
	}
	if s.publicOnly(a) {
		if err := publicnet.Check(r.Context(), s.Resolver, a.Host); errors.Is(err, mail.ErrNotPublic) {
			slog.InfoContext(r.Context(), "account server refused: not on the public internet", "host", a.Host, "error", err.Error())
			return refuse("host_not_public", notPublicMessage, "host")
		}
	}
	var (
		mb       mail.Mailbox
		username = a.Username
		err      error
	)
	if a.OAuth {
		mb, err = s.ConnectOAuth(r.Context(), a, nil)
	} else {
		mb, username, err = s.Connect(r.Context(), a, password)
	}
	if err == nil {
		a.Username = username
		var c connected
		if c, err = firstConnect(r.Context(), mb, a); err == nil {
			return c, true
		}
	}
	slog.InfoContext(r.Context(), "account connection test failed", "host", a.Host, "error", err.Error())
	var certErr *mail.CertError
	switch {
	case errors.Is(err, mail.ErrNotPublic): // the name resolved elsewhere when it was dialed
		return refuse("host_not_public", notPublicMessage, "host")
	case errors.Is(err, mail.ErrUnverified): // before ErrAuth and ErrReconnect, which it comes wrapped with
		return refuse("account_unverified", unverifiedMessage(a.Username), "")
	case errors.Is(err, mail.ErrReconnect), errors.Is(err, mail.ErrAuth) && a.Module:
		// A mailbox a module's form connected logs in with a password the person never saw
		// (Bridge's): only signing in through the form again fixes it, as for one-click.
		p, _ := presets.Get(a.Preset)
		return refuse("reconnect_needed", p.Label+" no longer accepts MailRules' sign-in. Reconnect to sign in again.", "")
	case errors.Is(err, mail.ErrAuth):
		msg := "The mail server refused the sign-in. Check the username and use an app password, not your account password."
		if a.Preset == "proton" {
			msg = "Proton Mail Bridge refused the sign-in. Use your Proton address and the Bridge password from Bridge's Mailbox details, not your Proton password."
		} else if p, _ := presets.Get(a.Preset); p.HelpURL != "" {
			msg += " Create one here: " + p.HelpURL
		}
		return refuse("auth_failed", msg, "password")
	case errors.As(err, &certErr):
		c := certErr.Cert
		cert := &certJSON{Fingerprint: c.Fingerprint, Subject: c.Subject, Issuer: c.Issuer,
			NotBefore: c.NotBefore.Unix(), NotAfter: c.NotAfter.Unix()}
		code, msg := "cert_untrusted", "The certificate of "+a.Host+" is not one this system trusts: "+certErr.Reason+
			". Accept it only if it is your own server's certificate, such as the one Proton Mail Bridge makes."
		if certErr.Pinned != "" {
			code, msg = "cert_changed", "The certificate of "+a.Host+" is not the one accepted for this mailbox. "+
				"Accept the new one only if you know it was replaced, for example after reinstalling Proton Mail Bridge."
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]apiError{"error": {Code: code, Message: msg, Path: "cert_fingerprint", Cert: cert}})
		return connected{}, false
	case errors.Is(err, mail.ErrTLS):
		return refuse("tls_failed", "The secure connection to "+a.Host+" could not be set up. Check the host, port and TLS mode.", "host")
	case errors.Is(err, mail.ErrNoFolder):
		return refuse("no_folder", "The server has no folder named "+a.WatchFolder+".", "watch_folder")
	}
	addr := a.Host + ":" + strconv.Itoa(a.Port)
	if a.Preset == "proton" {
		return refuse("connection_failed", "Could not reach Proton Mail Bridge at "+addr+
			". Check that Bridge is running and signed in on this machine, and that the port is the IMAP port in Bridge's Mailbox details.", "host")
	}
	return refuse("connection_failed", "Could not reach "+addr+". Check the host and port.", "host")
}

// handleAccountTest logs in to a mailbox not added yet, as the wizard's test does. A tenant
// with all the mailboxes it may have is told so before anything is dialed.
func (s *server) handleAccountTest(w http.ResponseWriter, r *http.Request) {
	var in accountInput
	if !readJSON(w, r, &in) {
		return
	}
	a, ok := in.account(w)
	if !ok {
		return
	}
	if !s.mailboxRoom(w, r) {
		return
	}
	c, ok := s.tryAccount(w, r, a, in.Password)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": c.account.Username, "folders": foldersJSON(c.folders), "can_move": c.caps.CanMove(), "idle": c.caps.Idle,
	})
}

// handleStoredAccountTest checks a connected account's stored login on a connection of its
// own, opened for this and closed again. The account's watcher is not touched: its
// connection, its status and what it is doing stay as they are. It uses the owner's stored
// password, so only the owner may.
func (s *server) handleStoredAccountTest(w http.ResponseWriter, r *http.Request) {
	a, ok := s.ownAccount(w, r)
	if !ok {
		return
	}
	if a.SecretGone {
		s.secretGone(w, r, a)
		return
	}
	var secret string
	if !a.OAuth { // a one-click mailbox's secret goes to the module that signs in to it, nowhere else
		var err error
		if secret, err = s.store.AccountSecret(r.Context(), a.ID); err != nil {
			internalError(w, r, err)
			return
		}
	}
	c, ok := s.tryAccount(w, r, a, secret)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": c.account.Username, "folders": foldersJSON(c.folders), "can_move": c.caps.CanMove(), "idle": c.caps.Idle,
	})
}

// secretGone answers for a mailbox of the person's own whose secret was deleted (their sign-in was
// deleted, then they signed in again, or the plan had ended): nothing can log in to it until they enter
// a new password, or, for a mailbox a module connected, sign in to the provider again.
func (s *server) secretGone(w http.ResponseWriter, r *http.Request, a store.Account) {
	code, path, why := "auth_failed", "password", "This mailbox's password was deleted with your previous sign-in. Enter a new app password."
	if a.OAuth || a.Module {
		code, path, why = "reconnect_needed", "", "This mailbox's sign-in was deleted with your previous MailRules sign-in. Sign in to the provider again."
	}
	if _, ended := store.PlanEndedError(a, store.PlanEndedReader{}); ended {
		why = s.lastError(r.Context(), viewer(r), a)
	}
	writeError(w, http.StatusUnprocessableEntity, code, why, path)
}

func (s *server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	v := viewer(r)
	accounts, err := s.store.VisibleAccounts(r.Context(), v)
	if err != nil {
		internalError(w, r, err)
		return
	}
	out := make([]accountJSON, len(accounts))
	for i, a := range accounts {
		out[i] = s.accountJSON(r.Context(), v, a)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// handleAccountCreate checks the account against its server before anything is stored,
// records what first connect found (folders, and the watch position: only mail that
// arrives from now on is sorted), and starts watching. A tenant with all the mailboxes it
// may have is refused before anything is dialed, and again as the mailbox is stored.
func (s *server) handleAccountCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in accountInput
	if !readJSON(w, r, &in) {
		return
	}
	a, ok := in.account(w)
	if !ok {
		return
	}
	if !s.mailboxRoom(w, r) {
		return
	}
	c, ok := s.tryAccount(w, r, a, in.Password)
	if !ok {
		return
	}
	exists, err := s.alreadyConnected(ctx, viewer(r).TenantID, c.account.Host, c.account.Username)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if exists {
		writeError(w, http.StatusConflict, "account_exists", "This mailbox is already connected.", "username")
		return
	}
	acct, err := s.saveAccount(ctx, user(r), c, in.Password)
	var full *store.MailboxLimitError
	if errors.As(err, &full) { // another mailbox took the last place meanwhile
		writeError(w, http.StatusConflict, "mailbox_limit", full.Error(), "")
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"account": s.accountJSON(ctx, viewer(r), acct)})
}

// alreadyConnected reports whether the tenant has a mailbox with this username on this
// host. A mailbox connected twice in one tenant would be sorted twice by the same rules, so
// the check spans the tenant, teammates' private mailboxes included. What it finds is only
// ever a refusal, never the other mailbox.
func (s *server) alreadyConnected(ctx context.Context, tenantID int64, host, username string) (bool, error) {
	existing, err := s.store.TenantAccounts(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for _, e := range existing {
		if strings.EqualFold(e.Host, host) && strings.EqualFold(e.Username, username) {
			return true, nil
		}
	}
	return false, nil
}

// saveAccount stores a mailbox for u with its secret and what first connect found
// (folders, and the watch position: only mail that arrives from now on is sorted), and
// starts watching it. One over the mailboxes their tenant may have (mailboxLimit) is a
// *store.MailboxLimitError, saying what u can do about it, and nothing is stored.
func (s *server) saveAccount(ctx context.Context, u store.User, c connected, secret string) (store.Account, error) {
	c.account.UserID, c.account.CreatedAt = u.ID, s.now().Unix()
	acct, err := s.store.CreateAccountWithin(ctx, c.account, secret, s.mailboxLimit(), c.account.CreatedAt)
	if full := (*store.MailboxLimitError)(nil); errors.As(err, &full) {
		return store.Account{}, s.mailboxesFull(ctx, u, *full)
	}
	if err == nil {
		err = s.store.SaveFolders(ctx, acct.ID, c.folders)
	}
	if err == nil {
		err = s.store.SetFolderPosition(ctx, acct.ID, acct.WatchFolder, c.status.UIDValidity, c.status.UIDNext-1)
	}
	if err != nil {
		return store.Account{}, err
	}
	s.StartAccount(acct)
	return acct, nil
}

func (s *server) handleAccount(w http.ResponseWriter, r *http.Request) {
	if a, ok := s.visibleAccount(w, r); ok {
		writeJSON(w, http.StatusOK, map[string]any{"account": s.accountJSON(r.Context(), viewer(r), a)})
	}
}

// handleAccountPatch edits the label, the watched folder, the app password, the server
// (host, port and TLS mode), the accepted server certificate, whether the account is shared
// with the tenant, or pauses and resumes the account; the password and server of a mailbox a
// module connected are the module's and are refused. Only the owner may: to anyone else the
// account answers as missing. A new server is logged in to first, as the wizard's test does,
// and nothing is saved unless that works; it drops the accepted certificate unless one is
// sent with it. A change of server, folder, password, certificate or pause restarts the
// account's supervisor, so the change is in force when the response arrives.
func (s *server) handleAccountPatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, ok := s.ownAccount(w, r)
	if !ok {
		return
	}
	var password, cert string
	paused, shared := a.Status == worker.StatusPaused, a.Shared
	wasPaused, oldFolder, oldHost, oldPort, oldTLS := paused, a.WatchFolder, a.Host, a.Port, a.TLSMode
	sent, ok := readPatch(w, r, map[string]any{"label": &a.Label, "watch_folder": &a.WatchFolder, "password": &password,
		"paused": &paused, "shared": &shared, "cert_fingerprint": &cert, "host": &a.Host, "port": &a.Port, "tls_mode": &a.TLSMode})
	if !ok {
		return
	}
	a.Label, a.WatchFolder, a.Host = strings.TrimSpace(a.Label), strings.TrimSpace(a.WatchFolder), strings.TrimSpace(a.Host)
	if a.OAuth || a.Module {
		// The sign-in and server of a mailbox a module connected are the module's: they
		// change only by signing in through the module again (Reconnect). The certificate
		// of a one-click mailbox is its provider's; that of a form's server (Bridge's) may
		// still be accepted when it changes.
		msg, fields := "This mailbox signs in with one-click sign-in. To sign in again, use Reconnect.", []string{"password", "host", "port", "tls_mode", "cert_fingerprint"}
		if !a.OAuth {
			p, _ := presets.Get(a.Preset)
			msg, fields = "MailRules signs in to this mailbox through "+p.Label+"'s sign-in. To sign in again, use Reconnect.", fields[:4]
		}
		for _, f := range fields {
			if sent[f] {
				invalid(w, f, msg)
				return
			}
		}
	}
	switch {
	case a.Label == "":
		invalid(w, "label", "The label cannot be empty.")
		return
	case a.WatchFolder == "":
		invalid(w, "watch_folder", "Name the folder to watch.")
		return
	case sent["password"] && password == "":
		invalid(w, "password", "Enter the app password.")
		return
	case a.Host == "":
		invalid(w, "host", "Enter the IMAP server's host name.")
		return
	case a.Port < 1 || a.Port > 65535:
		invalid(w, "port", "The port must be between 1 and 65535.")
		return
	case a.TLSMode != presets.TLSImplicit && a.TLSMode != presets.TLSStartTLS:
		invalid(w, "tls_mode", "The TLS mode is implicit or starttls.")
		return
	}
	if sent["password"] {
		if err := s.placeFor(ctx, a); err != nil {
			noPlace(w, r, err)
			return
		}
	}
	moved := a.Host != oldHost || a.Port != oldPort || a.TLSMode != oldTLS
	if moved {
		a.CertFingerprint = "" // accepted for the old server
	}
	if sent["cert_fingerprint"] {
		if a.CertFingerprint, ok = certFingerprint(w, cert); !ok {
			return
		}
	}
	if moved {
		if !s.tryMove(w, r, a, password) {
			return
		}
	}
	certChanged := sent["cert_fingerprint"] || moved
	restart := a.WatchFolder != oldFolder || sent["password"] || certChanged || paused != wasPaused
	if restart {
		s.StopAccount(a.ID) // before the row changes, so the old supervisor cannot write over it
	}
	switch {
	case paused:
		a.Status = worker.StatusPaused
	case a.SecretGone && (a.OAuth || a.Module):
		a.Status = worker.StatusReconnectNeeded // nothing starts it until the person signs in through the module again
	case a.SecretGone && !sent["password"]:
		a.Status = worker.StatusAuthFailed // nothing starts it until a new password comes
	case wasPaused, certChanged:
		a.Status = "new" // until the supervisor reports
	}
	if sent["password"] {
		// First: when someone took the last place meanwhile, nothing else is saved either.
		if err := s.setSecret(ctx, a.ID, password); err != nil {
			noPlace(w, r, err)
			return
		}
		a.SecretGone = false
	}
	err := s.store.UpdateAccount(ctx, a)
	if err == nil && certChanged {
		err = s.store.SetAccountCert(ctx, a.ID, a.CertFingerprint)
	}
	if err == nil && shared != a.Shared {
		if err = s.store.SetAccountShared(ctx, a.ID, shared); err == nil {
			a.Shared = shared
		}
	}
	if err != nil {
		fail(w, r, err, "account")
		return
	}
	if restart && !paused {
		s.StartAccount(a)
	}
	s.publish(r, a.ID, events.AccountStatus, a)
	writeJSON(w, http.StatusOK, map[string]any{"account": s.accountJSON(ctx, viewer(r), a)})
}

// noPlace answers err, from placeFor or store.SetAccountSecretWithin: 409 mailbox_limit when the
// mailbox has no place to come back to, at the password that would have started it.
func noPlace(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNoPlace) {
		writeError(w, http.StatusConflict, "mailbox_limit", err.Error(), "password")
		return
	}
	fail(w, r, err, "account")
}

// tryMove logs in to the server an account is being moved to, with the new password or
// else the stored one, before anything is saved. A mailbox the tenant already has there is
// refused, as on create. On failure it has answered.
func (s *server) tryMove(w http.ResponseWriter, r *http.Request, a store.Account, password string) bool {
	existing, err := s.store.TenantAccounts(r.Context(), a.TenantID)
	if err != nil {
		internalError(w, r, err)
		return false
	}
	for _, e := range existing {
		if e.ID != a.ID && strings.EqualFold(e.Host, a.Host) && strings.EqualFold(e.Username, a.Username) {
			writeError(w, http.StatusConflict, "account_exists", "This mailbox is already connected.", "host")
			return false
		}
	}
	if password == "" {
		password, err = s.store.AccountSecret(r.Context(), a.ID)
		if errors.Is(err, store.ErrNoSecret) {
			s.secretGone(w, r, a)
			return false
		}
		if err != nil {
			internalError(w, r, err)
			return false
		}
	}
	_, ok := s.tryAccount(w, r, a, password)
	return ok
}

// handleAccountDelete removes a mailbox and everything MailRules kept of it. Only its
// owner may.
func (s *server) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	a, ok := s.ownAccount(w, r)
	if !ok {
		return
	}
	s.StopAccount(a.ID)
	changed, err := s.store.DeleteAccount(r.Context(), a.ID, s.now().Unix())
	if err != nil {
		fail(w, r, err, "account")
		return
	}
	for _, rule := range changed {
		slog.InfoContext(r.Context(), "a rule was changed as its mailbox was removed",
			"rule_id", rule.ID, "rule", rule.Name, "switched_off", rule.MailboxRemoved)
	}
	if len(changed) > 0 {
		s.publish(r, 0, events.RulesChanged, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAccountReconnect drops the account's connection and connects again, which is also
// how an account that stopped on wrong credentials or a TLS failure is started again. Only
// its owner may.
func (s *server) handleAccountReconnect(w http.ResponseWriter, r *http.Request) {
	a, ok := s.ownAccount(w, r)
	if !ok {
		return
	}
	if a.Status == worker.StatusPaused {
		writeError(w, http.StatusConflict, "account_paused", "This account is paused. Resume it first.", "")
		return
	}
	if a.SecretGone {
		s.secretGone(w, r, a)
		return
	}
	s.StartAccount(a)
	writeJSON(w, http.StatusOK, map[string]any{"account": s.accountJSON(r.Context(), viewer(r), a)})
}

func (s *server) handleAccountFolders(w http.ResponseWriter, r *http.Request) {
	a, ok := s.visibleAccount(w, r)
	if !ok {
		return
	}
	folders, err := s.store.Folders(r.Context(), a.ID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": foldersJSON(folders)})
}

// unverifiedMessage says what to do when Microsoft took the sign-in but won't open the
// mailbox. A personal Microsoft address has not been verified at Outlook.com yet; any other
// address is a work mailbox whose admin has switched IMAP off, which only the admin can fix.
func unverifiedMessage(address string) string {
	if personalMicrosoft(address) {
		return "Outlook.com hasn't verified this account yet, so it won't open the mailbox to MailRules. " +
			"Open Outlook.com, go to Settings → Mail → Forwarding and IMAP, verify your account there, then connect again."
	}
	return "Microsoft won't open this mailbox to MailRules because IMAP is switched off for it. " +
		"Ask your IT admin to switch IMAP on for your mailbox, then connect again."
}

// personalMicrosoft reports whether address is a personal Microsoft one: outlook.com,
// hotmail.*, live.* or msn.com.
func personalMicrosoft(address string) bool {
	_, d, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), "@")
	return d == "outlook.com" || d == "msn.com" || strings.HasPrefix(d, "hotmail.") || strings.HasPrefix(d, "live.")
}

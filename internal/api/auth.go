package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/crypto"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/telemetry"
)

const (
	sessionCookie = "mailrules_session"
	csrfCookie    = "mailrules_csrf"
	csrfHeader    = "X-CSRF-Token"
	sessionTTL    = 30 * 24 * time.Hour
	minPassword   = crypto.MinPasswordLen
	// maxAccountFailures is how many failed sign-ins one email gets in a minute, from any
	// address. It is above the per-address limit of 5 so that the owner mistyping a few
	// times is not locked out by their own typos, and low enough that rotating addresses
	// cannot brute-force a password.
	maxAccountFailures = 10
)

type userKey struct{}

type userJSON struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *server) setCookie(w http.ResponseWriter, name, value string, httpOnly bool, maxAge int) {
	// Secure is off only on localhost (plain HTTP); the CSRF cookie must be readable by the UI.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: both exceptions are deliberate, see above
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: httpOnly, Secure: s.secure, SameSite: http.SameSiteStrictMode,
	})
}

// csrf is double-submit: every response hands out a token cookie, and every
// non-GET request must echo it in the X-CSRF-Token header.
func (s *server) csrf(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(csrfCookie)
		if err != nil || c.Value == "" {
			token, err := randomToken()
			if err != nil {
				internalError(w, r, err)
				return
			}
			s.setCookie(w, csrfCookie, token, false, int(sessionTTL.Seconds()))
			c = nil
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			header := r.Header.Get(csrfHeader)
			if c == nil || header == "" || subtle.ConstantTimeCompare([]byte(header), []byte(c.Value)) != 1 {
				writeError(w, http.StatusForbidden, "csrf_failed", "Missing or wrong X-CSRF-Token header. Call GET /api/auth/me first to receive the token cookie.", "")
				return
			}
		}
		next(w, r)
	})
}

// currentUser resolves the session cookie, sliding the expiry forward at most once an hour.
func (s *server) currentUser(r *http.Request) (store.User, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return store.User{}, store.ErrNotFound
	}
	now := s.now()
	hash := hashToken(c.Value)
	u, expiresAt, err := s.store.SessionUser(r.Context(), hash, now.Unix())
	if err != nil {
		return store.User{}, err
	}
	if fresh := now.Add(sessionTTL).Unix(); fresh-expiresAt > 3600 {
		if err := s.store.ExtendSession(r.Context(), hash, fresh); err != nil {
			return store.User{}, err
		}
	}
	return u, nil
}

func (s *server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, err := s.currentUser(r)
		if err != nil {
			s.writeNoSession(w, r, err)
			return
		}
		// Everything the request has the store do is scoped to the person's tenant: on Postgres
		// the policies then hide every other tenant's rows, even from a query that forgot to.
		// What it changes is recorded in the tenant's audit log under them.
		ctx := store.WithTenant(context.WithValue(r.Context(), userKey{}, u), u.TenantID)
		ctx = store.WithActor(ctx, store.Actor{UserID: u.ID, Name: u.Email, IP: s.clientIP(r)})
		telemetry.AddAttrs(ctx, slog.Int64("tenant_id", u.TenantID)) // for what is logged about the request, its outer layers too
		next(w, r.WithContext(ctx))
	}
}

// writeNoSession tells the UI which screen to show: the module's sign-in, first-run setup
// or login.
func (s *server) writeNoSession(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, err)
		return
	}
	if m := s.signIn(); m != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]apiError{"error": {
			Code: "unauthenticated", Message: "Sign in to continue.", SignIn: m.SignIn}})
		return
	}
	has, err := s.store.HasUsers(r.Context())
	if err != nil {
		internalError(w, r, err)
		return
	}
	if !has {
		writeError(w, http.StatusUnauthorized, "setup_required", "No admin account yet. Run first-time setup.", "")
		return
	}
	writeError(w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.", "")
}

// passwordOnly refuses a password route (first-run setup, sign-in, password change) with
// 404 not_available in a build where a module signs people in.
func (s *server) passwordOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.signIn() != nil {
			writeError(w, http.StatusNotFound, "not_available", "This build of MailRules signs people in through its sign-in service, not with a password.", "")
			return
		}
		next(w, r)
	}
}

// startSession replaces any session the browser already holds with a fresh one.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if err := s.store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			return err
		}
	}
	token, err := randomToken()
	if err != nil {
		return err
	}
	now := s.now()
	if err := s.store.CreateSession(r.Context(), hashToken(token), userID, now.Unix(), now.Add(sessionTTL).Unix()); err != nil {
		return err
	}
	s.setCookie(w, sessionCookie, token, true, int(sessionTTL.Seconds()))
	return nil
}

func (s *server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var in credentials
	if !readJSON(w, r, &in) {
		return
	}
	in.Email = strings.TrimSpace(in.Email)
	if !strings.Contains(in.Email, "@") {
		writeError(w, http.StatusBadRequest, "invalid_input", "Enter an email address.", "email")
		return
	}
	if len(in.Password) < minPassword {
		writeError(w, http.StatusBadRequest, "invalid_input", "Password must be at least 12 characters.", "password")
		return
	}
	if has, err := s.store.HasUsers(r.Context()); err != nil {
		internalError(w, r, err)
		return
	} else if has {
		writeError(w, http.StatusConflict, "already_set_up", "Setup is already done. Sign in instead.", "")
		return
	}
	hash, err := crypto.HashPassword(in.Password)
	if err != nil {
		internalError(w, r, err)
		return
	}
	u, err := s.store.CreateFirstUser(r.Context(), in.Email, hash, s.now().Unix())
	if errors.Is(err, store.ErrAlreadySetUp) {
		writeError(w, http.StatusConflict, "already_set_up", "Setup is already done. Sign in instead.", "")
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u.ID); err != nil {
		internalError(w, r, err)
		return
	}
	s.security(r, ext.SecuritySignIn, ext.SecurityOK, u)
	s.writeSession(w, r, http.StatusCreated, u)
}

// clientIP is the address a request counts against. It is the connection's peer, unless
// the peer is a trusted proxy: then it is the right-most address in X-Forwarded-For that
// is not itself a trusted proxy, which is the last one a proxy we trust vouched for. The
// header is never read for any other peer, since anyone can write it.
func (s *server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !s.isTrustedProxy(peer) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}
		addr, err := netip.ParseAddr(hop)
		if err != nil {
			break // not an address a proxy would write: count the proxy itself
		}
		if !s.isTrustedProxy(addr) {
			return addr.Unmap().WithZone("").String()
		}
	}
	return host
}

func (s *server) isTrustedProxy(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	for _, p := range s.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// accountKey is what the per-account limit counts under: the email as people type it.
func accountKey(email string) string {
	k := strings.ToLower(strings.TrimSpace(email))
	if len(k) > 254 {
		k = k[:254]
	}
	return k
}

func (s *server) tooManyLogins(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many failed sign-ins. Wait a minute and try again.", "")
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	now := s.now()
	if wait := s.logins.blockedFor(ip, now); wait > 0 {
		s.security(r, ext.SecuritySignIn, rateLimited, store.User{})
		s.tooManyLogins(w, wait)
		return
	}
	var in credentials
	if !readJSON(w, r, &in) {
		return
	}
	account := accountKey(in.Email)
	if wait := s.accountLogins.blockedFor(account, now); wait > 0 {
		s.security(r, ext.SecuritySignIn, rateLimited, store.User{})
		s.tooManyLogins(w, wait)
		return
	}
	u, err := s.store.UserByEmail(r.Context(), strings.TrimSpace(in.Email))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, err)
		return
	}
	hash := u.PasswordHash
	if hash == "" {
		s.dummyMu.Do(func() { s.dummy, _ = crypto.HashPassword("no such account") })
		hash = s.dummy
	}
	// A user made from a sign-in service's identity has no password: it never matches.
	if !crypto.VerifyPassword(hash, in.Password) || u.ID == 0 || u.PasswordHash == "" {
		s.logins.fail(ip, now)
		s.accountLogins.fail(account, now)
		s.security(r, ext.SecuritySignIn, wrongPassword, u)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "Wrong email or password.", "")
		return
	}
	if err := s.startSession(w, r, u.ID); err != nil {
		internalError(w, r, err)
		return
	}
	s.security(r, ext.SecuritySignIn, ext.SecurityOK, u)
	s.writeSession(w, r, http.StatusOK, u)
}

type passwordChange struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// handlePasswordChange replaces the signed-in admin's password. It needs the current
// password, so a stolen session alone cannot take the account over, and it ends every
// session, this browser's too: this browser then gets a fresh one so the owner stays in.
func (s *server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	u, _ := r.Context().Value(userKey{}).(store.User)
	// Wrong guesses at the current password are counted per user, in the sign-in limiter
	// under a key no IP address can equal, so a stolen session cannot brute-force it.
	key := "password:" + strconv.FormatInt(u.ID, 10)
	now := s.now()
	if wait := s.logins.blockedFor(key, now); wait > 0 {
		s.security(r, ext.SecurityPasswordChange, rateLimited, u)
		s.tooManyLogins(w, wait)
		return
	}
	var in passwordChange
	if !readJSON(w, r, &in) {
		return
	}
	// A user made from a sign-in service's identity has no password to check or replace.
	if u.PasswordHash == "" || !crypto.VerifyPassword(u.PasswordHash, in.CurrentPassword) {
		s.logins.fail(key, now)
		s.security(r, ext.SecurityPasswordChange, wrongPassword, u)
		writeError(w, http.StatusBadRequest, "invalid_input", "The current password is wrong.", "current_password")
		return
	}
	if len(in.NewPassword) < minPassword {
		writeError(w, http.StatusBadRequest, "invalid_input", "Password must be at least 12 characters.", "new_password")
		return
	}
	hash, err := crypto.HashPassword(in.NewPassword)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if err := s.store.SetPassword(r.Context(), u.ID, hash); err != nil {
		internalError(w, r, err)
		return
	}
	s.security(r, ext.SecurityPasswordChange, ext.SecurityOK, u)
	if err := s.startSession(w, r, u.ID); err != nil {
		internalError(w, r, err)
		return
	}
	s.writeSession(w, r, http.StatusOK, u)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		u, _, unknown := s.store.SessionUser(r.Context(), hashToken(c.Value), s.now().Unix())
		if err := s.store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			internalError(w, r, err)
			return
		}
		if unknown == nil {
			s.security(r, ext.SecuritySignOut, ext.SecurityOK, u)
		}
	}
	s.setCookie(w, sessionCookie, "", true, -1)
	w.WriteHeader(http.StatusNoContent)
}

// deletionOnly refuses the account deletion route with 404 not_available in a build where
// no module signs people in: self-host.
func (s *server) deletionOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.signIn() == nil {
			writeError(w, http.StatusNotFound, "not_available", "This build of MailRules cannot delete accounts.", "")
			return
		}
		next(w, r)
	}
}

type accountDeletion struct {
	Email string `json:"email"`
}

// handleDeleteAccount deletes the signed-in person's account, who confirms it with their
// email. When the sign-in module can, the sign-in service deletes them first
// (ext.Module.DeleteIdentity), and when it fails nothing is deleted here; without it their
// login at the service stays. Then they are forgotten for good (store.DeleteOwnAccount),
// which ends every session of theirs; this browser's cookie is cleared.
func (s *server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	u, _ := r.Context().Value(userKey{}).(store.User)
	var in accountDeletion
	if !readJSON(w, r, &in) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(in.Email), u.Email) {
		writeError(w, http.StatusBadRequest, "invalid_input", "That is not the email address you sign in with.", "email")
		return
	}
	id, err := s.store.UserIdentity(r.Context(), u.ID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_available", "This account was not made by the sign-in service, so it cannot be deleted here.", "")
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	_, org, err := s.store.TenantOrganisation(r.Context(), u.TenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	// A team keeps an owner: its last one hands that on before leaving. Decided before the
	// service is asked, it holds until they are gone.
	leaving, err := s.store.StartLeaving(r.Context(), u.TenantID, u.ID, s.now().Unix())
	switch {
	case errors.Is(err, store.ErrNotFound): // removed from the team meanwhile
		s.writeNoSession(w, r, err)
		return
	case err != nil && !errors.Is(err, store.ErrLastOwner):
		internalError(w, r, err)
		return
	case err != nil:
		writeError(w, http.StatusConflict, "last_owner", "You are your team's only Owner. Make someone else an Owner on Members first, then delete your account.", "")
		return
	}
	if del := s.signIn().DeleteIdentity; del != nil {
		if err := s.letGo(r.Context(), leaving, func(ctx context.Context) error {
			return del(ctx, ext.Identity{Provider: id.Provider, Subject: id.Subject, Email: u.Email, Tenant: org})
		}); err != nil {
			slog.ErrorContext(r.Context(), "the sign-in service did not delete an account; nothing was deleted here", "user_id", u.ID, "error", err.Error())
			msg := "The sign-in service could not delete your account, so nothing was deleted. Try again in a few minutes."
			if errors.Is(err, errNotSaid) {
				msg = "The sign-in service did not confirm the deletion. MailRules keeps checking and finishes it if it went through. If your account still works later, delete it again."
			}
			writeError(w, statusUpstream, "sign_in_error", msg, "")
			return
		}
	}
	s.security(r, ext.SecurityAccountDeleted, ext.SecurityOK, u)
	slog.InfoContext(r.Context(), "a person deleted their account", "user_id", u.ID, "tenant_id", u.TenantID)
	// Finish here even if the browser goes away: the service may have deleted them already.
	if err := s.finishLeaving(context.WithoutCancel(r.Context()), leaving); err != nil {
		internalError(w, r, err)
		return
	}
	s.setCookie(w, sessionCookie, "", true, -1)
	w.WriteHeader(http.StatusNoContent)
}

// sessionJSON is the contract's Session: the user, how many people are in their tenant,
// and where the browser goes after signing out when a module signs people in.
type sessionJSON struct {
	User    userJSON `json:"user"`
	Members int      `json:"members"`
	SignOut string   `json:"sign_out,omitempty"`
}

// writeSession answers status with u's Session.
func (s *server) writeSession(w http.ResponseWriter, r *http.Request, status int, u store.User) {
	members, err := s.store.TenantMembers(r.Context(), u.TenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	out := sessionJSON{User: userJSON{ID: u.ID, Email: u.Email, Role: u.Role}, Members: members}
	if m := s.signIn(); m != nil {
		out.SignOut = m.SignOut
	}
	writeJSON(w, status, out)
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, err := s.currentUser(r)
	if err != nil {
		s.writeNoSession(w, r, err)
		return
	}
	s.writeSession(w, r, http.StatusOK, u)
}

// failureLimiter blocks a client after max failures inside window.
// ponytail: in process memory, so a second daemon instance would count separately;
// move to the sessions database if the daemon ever runs as more than one process.
type failureLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	fails  map[string][]time.Time
}

func newFailureLimiter(limit int, window time.Duration) *failureLimiter {
	return &failureLimiter{max: limit, window: window, fails: map[string][]time.Time{}}
}

// recent drops failures older than the window. Caller holds mu.
func (l *failureLimiter) recent(key string, now time.Time) []time.Time {
	kept := l.fails[key][:0]
	for _, t := range l.fails[key] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.fails, key)
		return nil
	}
	l.fails[key] = kept
	return kept
}

func (l *failureLimiter) blockedFor(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.recent(key, now)
	if len(kept) < l.max {
		return 0
	}
	return l.window - now.Sub(kept[0])
}

// maxTracked is how many keys a limiter holds before it forgets the ones whose failures
// have all aged out; without it, a stream of made-up emails or addresses would grow it forever.
const maxTracked = 4096

func (l *failureLimiter) fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.fails) >= maxTracked {
		for k := range l.fails {
			l.recent(k, now)
		}
	}
	l.fails[key] = append(l.recent(key, now), now)
}

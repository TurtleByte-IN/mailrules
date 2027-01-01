// Package daemon runs the MailRules command line: the daemon and web UI (serve), and the
// migrate, accounts, users, eval, rules, dry-run and version commands. cmd/mailrules, the free
// self-host build, runs it with no modules; a build that adds modules (ext.Module) calls
// Run from its own main with them.
package daemon

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/actions"
	"github.com/TurtleByte-IN/mailrules/internal/api"
	"github.com/TurtleByte-IN/mailrules/internal/config"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/mail/imap"
	"github.com/TurtleByte-IN/mailrules/internal/mail/presets"
	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/moved"
	"github.com/TurtleByte-IN/mailrules/internal/pipeline"
	"github.com/TurtleByte-IN/mailrules/internal/settings"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/summary"
	"github.com/TurtleByte-IN/mailrules/internal/telemetry"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

const usage = `usage: mailrules <command> [flags]

  serve     run the daemon and web UI
  migrate   apply database migrations
  accounts  add, list or test mail accounts
  users     reset-password: set a new admin password from the host, when the
            old one is lost; it ends every session
  eval      measure decider accuracy on labeled mail:
            eval --labels testdata/labeled.jsonl --decider jev,clef:clef-flash
  rules     import or export the rules as YAML; validate a rules file, or
            test it over .eml files
  dry-run   on | off: switch the global dry-run; with no argument, show it.
            While it is on, decisions are logged and no mailbox is changed.
  log-tag   print the tag that stands for an email address in a log that
            redacts them (LOG_REDACT_ADDRESSES): log-tag me@example.com
  version   print the version
`

// Run runs the command args name, as `mailrules <command> [flags]` would. version is the
// build's version; modules are the features compiled in from outside this repository,
// served by `serve`. It stops on SIGINT or SIGTERM.
func Run(args []string, version string, modules ...ext.Module) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command given")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx, ended := tellCommand(ctx, args, modules)
	err := run(ctx, args, version, modules)
	ended(err)
	return err
}

func run(ctx context.Context, args []string, version string, modules []ext.Module) error {
	switch args[0] {
	case "version":
		fmt.Println(version)
		return nil
	case "migrate":
		cfg, err := config.Load(args[1:], os.Getenv)
		if err != nil {
			return err
		}
		return migrate(ctx, cfg)
	case "accounts":
		return accountsCLI{stdin: os.Stdin, stdout: os.Stdout, getenv: os.Getenv, modules: modules}.run(ctx, args[1:])
	case "users":
		return usersCLI{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv}.run(ctx, args[1:])
	case "eval":
		return eval(ctx, args[1:], os.Stdout)
	case "rules":
		return rulesCmd(ctx, args[1:], os.Getenv, os.Stdout)
	case "dry-run":
		return dryRunCmd(ctx, args[1:], os.Getenv, os.Stdout)
	case "log-tag":
		return logTag(args[1:], os.Getenv, os.Stdout)
	case "serve":
		cfg, err := config.Load(args[1:], os.Getenv)
		if err != nil {
			return err
		}
		if err := cfg.Validate(); err != nil {
			return err
		}
		return serve(ctx, cfg, version, modules)
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serve(ctx context.Context, cfg *config.Config, version string, modules []ext.Module) error {
	return serveIMAP(ctx, cfg, version, modules, nil)
}

// serveIMAP is serve with the TLS settings of every IMAP connection: nil verifies servers
// against the system's roots, as the daemon does; tests pass the test server's.
func serveIMAP(ctx context.Context, cfg *config.Config, version string, modules []ext.Module, imapTLS *tls.Config) error {
	// Every error logged from here on is handed, as logged, to each module that takes them
	// (ext.Module.Errors), until serve returns: the sinks stop last.
	metrics := telemetry.NewMetrics(version)
	sinks := errorSinks(modules, version, metrics)
	errs := make([]io.Writer, len(sinks))
	for i, s := range sinks {
		errs[i] = s
	}
	var addressKey []byte
	if cfg.RedactAddresses() {
		key, err := telemetry.LogKey(cfg.DataDir)
		if err != nil {
			return fmt.Errorf("LOG_REDACT_ADDRESSES: %w", err)
		}
		addressKey = key
	}
	// With OTEL_EXPORTER_OTLP_ENDPOINT, the metrics and every line the log writes are sent to
	// an OpenTelemetry receiver as well, until serve returns: the export stops after the
	// sinks. Without it, nothing of it starts.
	logOut, stopExport, err := startExport(ctx, cfg, version, metrics)
	if err != nil {
		return err
	}
	defer stopExport()
	slog.SetDefault(telemetry.NewLogger(withModuleLogs(logOut, modules), cfg.LogLevel, addressKey, errs...))
	if cfg.OTLPEndpoint != "" {
		slog.Info("sending the metrics and the log to OpenTelemetry", "service_name", cfg.ServiceName, "environment", cfg.Environment)
	}
	if len(sinks) > 0 {
		sinkCtx, stopSinks := context.WithCancel(context.WithoutCancel(ctx))
		var handing sync.WaitGroup
		defer func() { stopSinks(); handing.Wait() }()
		for _, s := range sinks {
			handing.Go(func() { s.Run(sinkCtx) })
		}
	}
	if !cfg.ListensLocally() {
		slog.Warn("web UI is reachable from other machines; put it behind a reverse proxy with TLS", "listen", cfg.Listen)
	}
	if err := api.CheckModules(cfg.Mode, modules); err != nil {
		return err
	}
	if err := checkPlanMail(cfg, modules); err != nil {
		return err
	}

	proxies, err := cfg.TrustedProxyPrefixes()
	if err != nil {
		return err
	}

	if cfg.Mode == "cloud" && !cfg.Postgres() {
		slog.Warn("cloud mode on SQLite: tenants are kept apart by the queries alone; the hosted service runs on Postgres with row-level security (MAILRULES_DATABASE_URL)")
	}
	dbs, err := openDatabases(ctx, cfg)
	if err != nil {
		return err
	}
	defer dbs.Close()
	st, wst := dbs.app, dbs.worker
	// Rules that still name a mailbox removed before MAI-132 are fixed once, as removing it
	// now would have.
	fixed, err := st.ReconcileRemovedMailboxes(ctx, time.Now().Unix())
	if err != nil {
		return err
	}
	for _, r := range fixed {
		slog.Info("a rule naming a removed mailbox was changed", "rule_id", r.ID, "rule", r.Name, "switched_off", r.MailboxRemoved)
	}
	k, err := openKeys(ctx, cfg, st, modules)
	if err != nil {
		return err
	}
	// Every secret is sealed and opened under its tenant's key, which the keyring unwraps:
	// one keyring for both pools, so a tenant's key is unwrapped once for both.
	st, wst = st.WithKeyring(k.ring), wst.WithKeyring(k.ring)
	next := api.NextPlan(modules)
	st, wst = st.WithNextPlan(next), wst.WithNextPlan(next)
	if told := api.Audited(modules); told != nil {
		st, wst = st.WithAudited(told), wst.WithAudited(told)
	}
	if err := upgradeKeys(ctx, cfg, st, k); err != nil {
		return err
	}

	// The decider, its models, the thresholds and the provider keys can be changed in the
	// browser, so the pipeline asks for them per message (sett.Live) instead of holding a router.
	prices, err := models.LoadPrices(cfg.PricesFile)
	if err != nil {
		return err
	}
	deps := models.Deps{Caller: models.NewCaller(cfg.ModelConcurrency), Prices: prices}
	sett := &settings.Settings{Store: st, Env: cfg, Deps: deps,
		Workspaces: models.AnthropicWorkspaces{Deps: deps}} // finds the workspace a Claude key that covers a whole organisation needs
	// Logs now if self-host's decider is not ready, rather than at the first email. Another
	// tenant's settings are read when its first email arrives.
	sett.Live(ctx, store.SelfHostTenant)

	// One supervisor per account. They stop with ctx and get a few seconds to finish
	// queued mail; the database closes only after they have.
	accounts, err := st.Accounts(ctx)
	if err != nil {
		return err
	}
	hub := events.NewHub()
	ctx, stopAll := context.WithCancel(ctx)
	supervisors := &worker.Manager{}
	retention := make(chan struct{})
	defer supervisors.Wait()
	defer func() { <-retention }()
	defer stopAll() // runs first, so the waits above return even when the HTTP server is what failed
	// The retention job forgets old snippets and old messages: now, and then every hour.
	go func() {
		defer close(retention)
		worker.Retention{Store: st, Days: sett.RetentionDays}.Run(ctx)
	}()
	// A cleanup that was running when the daemon last stopped will never finish.
	if err := st.FailRunningBatches(ctx); err != nil {
		return err
	}
	// The executor is the one place that changes a mailbox; the HTTP layer reaches it for
	// undo and corrections.
	exec := &actions.Exec{Store: st, Accounts: supervisors, Hub: hub, DryRunDefault: cfg.DryRun}
	// A build that sells plans (ext.Module.Billing) notifies only for the tenants whose plan
	// includes notifications; ended is whether a tenant's plan has ended, when nothing of it
	// is sorted and its mailboxes stay stopped. A build that sells none has neither.
	ended := planEnded(st, modules)
	if ended != nil {
		exec.Notices = api.PlanFeature(st, modules, "notifications")
	}
	// A build with a module that writes draft replies queues one for every email a rule that
	// drafts acts on live; one that sells plans only for tenants whose plan includes them.
	drafts := draftsModule(modules)
	if drafts != nil {
		exec.Drafts = api.PlanFeature(st, modules, "draft_replies")
	}
	// The mailbox workers act and read plans through the worker pool: the same executor, on
	// the worker role's connections.
	wexec := *exec
	wexec.Store = wst
	wended := planEnded(wst, modules)
	if ended != nil {
		wexec.Notices = api.PlanFeature(wst, modules, "notifications")
	}
	if drafts != nil {
		wexec.Drafts = api.PlanFeature(wst, modules, "draft_replies")
	}
	// One-click mailboxes sign in through the module that connects them.
	logins := newMailLogins(wst, modules)
	logins.tlsConfig, logins.cloud = imapTLS, cfg.Mode == "cloud"
	// The build's module that learns from the person's moves, when it has one: one watcher
	// for every mailbox, swept on each mailbox's own connection, and the worker that hands
	// what it finds to the module. The free build has neither.
	var watchMoves func(context.Context, mail.Mailbox, store.Account) error
	var movesEvery time.Duration
	if mv := movesModule(modules); mv != nil {
		handing := newMoveWorker(wst, mv, hub)
		w := moved.New(wst)
		w.Serves, w.Found = mv.Serves, handing.found
		watchMoves, movesEvery = w.Sweep, cmp.Or(mv.Every, ext.MoveSweepEvery)
		handed := make(chan struct{})
		defer func() { stopAll(); <-handed }()
		go func() {
			defer close(handed)
			handing.Run(ctx)
		}()
	}
	// start is also how the HTTP layer starts an account added, resumed or reconnected at runtime.
	// A build that sells plans (ext.Module.Billing) gives each tenant its monthly allowance of
	// AI-sorted emails; without one there is none. A mailbox of a tenant whose plan has ended
	// is not started: it starts when a plan is bought (ext.Host.SetPlan). Its pipeline stops
	// at the moment a plan ends between two looks (pipeline.Pipeline.Halted).
	allowance := api.Allowance(wst, modules)
	failures := &pipeline.Failures{}
	start := func(acct store.Account) {
		if wended != nil {
			switch over, err := wended(ctx, acct.TenantID, time.Now()); {
			case err != nil:
				// Its pipeline checks again before each email.
				slog.Warn("could not read the plan of a mailbox's tenant; starting it", "account", acct.ID, "error", err.Error())
			case over:
				supervisors.Stop(acct.ID)
				slog.Info("not starting a mailbox: its tenant's plan has ended", "account", acct.ID, "tenant_id", acct.TenantID)
				return
			}
		}
		supervisors.Start(ctx, &worker.Supervisor{
			Account: acct, Store: wst, Hub: hub, Open: openAccount(logins, acct),
			Pipeline: pipeline.Pipeline{Store: wst, Live: sett.Live, Override: sett.RouterFor, Exec: &wexec, Hub: hub, BodyChars: cfg.BodyChars,
				Allowance: allowance, Halted: wended, Failures: failures},
			Moves: watchMoves, MovesEvery: movesEvery,
		})
	}
	watcher := newAccountWatcher(st, start)
	watcher.Seed(accounts)
	for _, acct := range accounts {
		if acct.Status != worker.StatusPaused {
			start(acct)
		}
	}
	// Mailboxes added with `mailrules accounts add` while this runs are picked up here.
	watching := make(chan struct{})
	defer func() { stopAll(); <-watching }()
	go func() {
		defer close(watching)
		watcher.Run(ctx, accountPollInterval)
	}()
	// The removal job removes the data of people a sign-in module forgot, once their wait
	// is over: now, and then every hour. It stops their mailboxes first.
	removals := make(chan struct{})
	defer func() { stopAll(); <-removals }()
	go func() {
		defer close(removals)
		worker.Removal{Store: st, Stop: supervisors.Stop, Start: watcher.Start, Hub: hub}.Run(ctx)
	}()
	// Notices of what rules did go to the module that delivers them, when the build has one:
	// those still waiting now, then each within seconds of the rule acting.
	if n := notifications(modules); n != nil {
		notices := newNoticeWorker(wst, n, hub, cfg.PublicURL)
		handing := make(chan struct{})
		defer func() { stopAll(); <-handing }()
		go func() {
			defer close(handing)
			notices.Run(ctx)
		}()
		if n.Start != nil {
			started := make(chan struct{})
			defer func() { stopAll(); <-started }()
			go func() {
				defer close(started)
				n.Start(ctx, notices.deliveries)
			}()
		}
	}
	// Replies rules asked for are written by the module that drafts them, when the build has
	// one, and saved through the executor: those still waiting now, then each within seconds
	// of the rule acting, off the mailboxes' own work, so a slow model holds up no sorting.
	if drafts != nil {
		w := &draftWorker{store: wst, exec: &wexec, drafts: drafts, model: sett.Drafter, allowance: allowance,
			hub: hub, bodyChars: cfg.BodyChars}
		drafting := make(chan struct{})
		defer func() { stopAll(); <-drafting }()
		go func() {
			defer close(drafting)
			w.Run(ctx)
		}()
	}
	// Mailboxes a module connected and that were removed, or whose owner was forgotten, go
	// to that module: those still waiting now, then each within seconds. It runs in every
	// build, so what no module takes is still dropped after RemovedMailboxDays.
	telling := make(chan struct{})
	defer func() { stopAll(); <-telling }()
	go func() {
		defer close(telling)
		(&removedWorker{store: wst, modules: modules}).Run(ctx)
	}()
	// Seats a team freed are given back at the billing module (MAI-247): those waiting now,
	// then each within seconds. It runs in every build, so a check no module can handle is
	// dropped.
	seatTurns := &api.SeatTurns{} // the API's too, below
	seating := make(chan struct{})
	defer func() { stopAll(); <-seating }()
	go func() {
		defer close(seating)
		(&seatWorker{store: wst, lower: api.LowerSeats(wst, modules, seatTurns), hub: hub}).Run(ctx)
	}()
	// What a team that was deleted pays for is ended at the billing service (MAI-412): what is
	// waiting now, then each within seconds. A build that sells no plans has nothing to end.
	ending := make(chan struct{})
	defer func() { stopAll(); <-ending }()
	go func() {
		defer close(ending)
		(&planEndWorker{store: wst, end: planEnder(modules)}).Run(ctx)
	}()
	dryRun, err := st.DryRun(ctx, store.SelfHostTenant, cfg.DryRun)
	if err != nil {
		return err
	}
	sum, err := newSummary(st, cfg)
	if err != nil {
		return err
	}
	// The summary email's loop checks every minute whether one is due. The defer stops it
	// before waiting for it, like the other defers.
	summaries := make(chan struct{})
	defer func() { stopAll(); <-summaries }()
	go func() {
		defer close(summaries)
		sum.Run(ctx)
	}()
	// In a build that sells plans, the end-of-plan job reminds the owners of a tenant whose
	// trial ends in 3 days, keeps the mailboxes of a tenant whose plan ended stopped, sends
	// it the warnings through the summary email's mail server (checkPlanMail made sure there
	// is one), deletes its secrets and then the rest: now, and then every minute.
	if ended != nil {
		sender := sum.Sender
		ending := make(chan struct{})
		defer func() { stopAll(); <-ending }()
		go func() {
			defer close(ending)
			worker.PlanEnd{Store: st, Stop: supervisors.Stop, Start: watcher.Start, Hub: hub, Sender: sender, PublicURL: cfg.PublicURL}.Run(ctx)
		}()
	}
	// A hosted build that asks for them (ext.Module.SetupHelp) emails the owner of a new
	// tenant three times in its first days, through the same mail server, which a build
	// that sells plans has (api.CheckModules, checkPlanMail): now, and then every minute.
	// The free build has no module, and sends none.
	if h := setupHelp(modules); h != nil {
		helping := make(chan struct{})
		defer func() { stopAll(); <-helping }()
		go func() {
			defer close(helping)
			worker.SetupHelp{Store: st, Sender: sum.Sender, PublicURL: cfg.PublicURL, PricingURL: h.PricingURL,
				Trial: trialTerms(modules), DryRunDefault: cfg.DryRun}.Run(ctx)
		}()
	}

	opts := api.Options{
		Store: st, SecureCookies: cfg.SecureCookies(), TrustedProxies: proxies, Hub: hub, Exec: exec, Settings: sett,
		Metrics: metrics, NoMetricsEndpoint: !cfg.MetricsEndpoint, Version: version,
		Connect: func(ctx context.Context, acct store.Account, password string) (mail.Mailbox, string, error) {
			mb, username, err := dial(ctx, acct, password, imapTLS, logins.cloud)
			if err != nil {
				return nil, "", err // not mb: a nil *imap.Mailbox is not a nil mail.Mailbox
			}
			return mb, username, nil
		},
		ConnectOAuth: logins.open,
		StartAccount: watcher.Start, StopAccount: supervisors.Stop, WakeAccount: supervisors.Wake, Summary: sum,
		StartCheck: supervisors.StartCheck, Checks: supervisors.Checks(), SortAll: supervisors.SortAll,
		Modules: modules, SeatTurns: seatTurns,
	}
	// Cleanups that run by themselves: what is due, every minute from the first one on. The
	// handler shares the service, which holds the checks people switch them on with.
	opts.Schedules = api.NewSchedules(opts)
	opts.Schedules.Ctx = ctx
	cleaning := make(chan struct{})
	defer func() { stopAll(); <-cleaning }()
	go func() {
		defer close(cleaning)
		opts.Schedules.Run(ctx)
	}()
	// Removals and account deletions whose outcome at the sign-in service is not known, as
	// when this stopped in the middle of one, are finished or taken back: now, and then every
	// minute.
	settling := make(chan struct{})
	defer func() { stopAll(); <-settling }()
	go func() {
		defer close(settling)
		api.NewLeavingJob(opts).Run(ctx)
	}()
	srv := &http.Server{Addr: cfg.Listen, Handler: api.NewHandler(opts), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("listening", "listen", cfg.Listen, "version", version, "dry_run", dryRun, "accounts", len(accounts))

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down http server: %w", err)
	}
	return nil
}

// checkPlanMail refuses a build that sells plans (ext.Module.Billing) while the daemon has no
// mail server: when a plan ends, people must be warned by email before their passwords and
// then their data are deleted, and without one they never would be.
func checkPlanMail(cfg *config.Config, modules []ext.Module) error {
	if !slices.ContainsFunc(modules, func(m ext.Module) bool { return m.Billing != nil }) {
		return nil
	}
	if missing := cfg.SMTPMissing(); len(missing) > 0 {
		return fmt.Errorf("this build sells plans, so it emails people before it deletes the data of a plan that ended, and it has no mail server: set %s",
			strings.Join(missing, ", "))
	}
	return nil
}

// planEnded is, in a build that sells plans (ext.Module.Billing), whether a tenant's plan
// has ended at now (store.TenantPlan): nothing of it is sorted and its mailboxes do not
// run. The self-host tenant has no plan. nil in a build that sells none.
func planEnded(st *store.Store, modules []ext.Module) func(ctx context.Context, tenantID int64, now time.Time) (bool, error) {
	if !slices.ContainsFunc(modules, func(m ext.Module) bool { return m.Billing != nil }) {
		return nil
	}
	return func(ctx context.Context, tenantID int64, now time.Time) (bool, error) {
		if tenantID == store.SelfHostTenant {
			return false, nil
		}
		p, err := st.TenantPlan(ctx, tenantID, now.Unix())
		if err != nil {
			return false, err
		}
		return p.Ended(), nil
	}
}

// newSummary returns the summary email's service, sending through the mail server the
// environment sets, or through none while MAILRULES_SMTP_* lack something.
func newSummary(st *store.Store, cfg *config.Config) (*summary.Service, error) {
	if missing := cfg.SMTPMissing(); len(missing) > 0 {
		slog.Info("summary email cannot be sent until these are set", "missing", strings.Join(missing, ", "))
		return summary.New(st, cfg, nil), nil
	}
	password, err := cfg.SMTPSecret()
	if err != nil {
		return nil, err
	}
	return summary.New(st, cfg, &mailer.SMTP{Addr: cfg.SMTPAddr(), TLS: cfg.SMTPTLS, Username: cfg.SMTPUser, Password: password, From: cfg.SMTPFrom}), nil
}

// dryRunCmd shows or sets the global dry-run switch. It lives in the database, so a
// running daemon follows it from its next action on.
func dryRunCmd(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) > 1 || (len(args) == 1 && args[0] != "on" && args[0] != "off") {
		return errors.New("usage: mailrules dry-run [on|off]")
	}
	cfg, err := config.Load(nil, getenv)
	if err != nil {
		return err
	}
	st, done, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer done()
	// The command line acts for the first user, in that user's tenant (self-host's one).
	tenant := store.SelfHostTenant
	if u, err := st.FirstUser(ctx); err == nil {
		tenant = u.TenantID
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	commandOn(ctx, tenant)
	if len(args) == 1 {
		if err := st.SetDryRun(ctx, tenant, args[0] == "on"); err != nil {
			return err
		}
	}
	on, err := st.DryRun(ctx, tenant, cfg.DryRun)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "dry-run is %s\n", map[bool]string{true: "on: decisions are logged, no mailbox is changed", false: "off: rules change mailboxes"}[on])
	return err
}

// logTag prints the tag each address in args is logged as when LOG_REDACT_ADDRESSES is
// on, so an operator can find an address's lines without the log holding it. It reads
// the key from the data directory and never makes one.
func logTag(args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: mailrules log-tag <address> [<address> ...]")
	}
	cfg, err := config.Load(nil, getenv)
	if err != nil {
		return err
	}
	key, err := telemetry.ReadLogKey(cfg.DataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no %s: this data directory's log has never redacted addresses (LOG_REDACT_ADDRESSES)", telemetry.LogKeyFile(cfg.DataDir))
	}
	if err != nil {
		return err
	}
	for _, a := range args {
		if _, err := fmt.Fprintf(out, "%s %s\n", telemetry.AddressTag(key, a), a); err != nil {
			return err
		}
	}
	return nil
}

// openAccount returns how a supervisor connects to an account. The password is decrypted
// for each connection and kept nowhere else; a one-click mailbox signs in through logins.
// A mailbox whose secret was deleted (store.ErrNoSecret) fails as a refused sign-in: the
// supervisor stops on auth_failed, or reconnect_needed for a mailbox a module connected.
func openAccount(logins *mailLogins, acct store.Account) func(context.Context) (mail.Mailbox, error) {
	return func(ctx context.Context) (mail.Mailbox, error) {
		if acct.OAuth {
			return logins.open(ctx, acct, nil)
		}
		password, err := logins.st.AccountSecret(ctx, acct.ID)
		if errors.Is(err, store.ErrNoSecret) {
			return nil, fmt.Errorf("%w: %w", mail.ErrAuth, err)
		}
		if err != nil {
			return nil, err
		}
		preset, _ := presets.Get(acct.Preset)
		mb, err := imap.Open(ctx, imap.Config{
			AccountID: acct.ID, Host: acct.Host, Port: acct.Port, TLSMode: acct.TLSMode, Dial: publicDial(logins.cloud, acct),
			Username: acct.Username, Password: password, Preset: preset, TLSConfig: logins.tlsConfig, CertFingerprint: acct.CertFingerprint,
		})
		if err != nil {
			return nil, err
		}
		return mb, nil
	}
}

// eval runs each named decider over a labeled file and prints its report.
// Settings come from the environment; nothing is written to the database.
func eval(ctx context.Context, args []string, out io.Writer) error {
	cfg, err := config.Load(nil, os.Getenv)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	labelsPath := fs.String("labels", "testdata/labeled.jsonl", "labeled emails and their rule set")
	deciders := fs.String("decider", cfg.DeciderSpec(), "comma-separated deciders, each name or name:model")
	if err := fs.Parse(args); err != nil {
		return err
	}
	f, err := os.Open(*labelsPath)
	if err != nil {
		return fmt.Errorf("open labels: %w", err)
	}
	defer f.Close()
	labels, err := models.LoadLabels(f)
	if err != nil {
		return err
	}
	prices, err := models.LoadPrices(cfg.PricesFile)
	if err != nil {
		return err
	}
	deps := models.Deps{Caller: models.NewCaller(cfg.ModelConcurrency), Prices: prices}
	for _, spec := range strings.Split(*deciders, ",") {
		router, err := models.NewRouter(cfg, strings.TrimSpace(spec), deps, nil)
		if err != nil {
			return err
		}
		models.Evaluate(ctx, router, labels).Write(out)
	}
	return nil
}

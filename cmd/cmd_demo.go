package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/ansibleruntime"
	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/demo"
	"github.com/kordloom/switchtender/internal/dispatch"
	"github.com/kordloom/switchtender/internal/live"
	"github.com/kordloom/switchtender/internal/logutil"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/server"
	"github.com/kordloom/switchtender/spanbeat"
)

// demoAddr holds the value of the demo --addr flag.
var demoAddr string

// demoDialTimeout bounds each probe listenDemo makes for a server already answering at --addr. A
// local port with nothing on it refuses at once, so it only matters for an address that drops the
// connection attempt.
const demoDialTimeout = time.Second

// demoDB holds the value of the demo --db flag.
var demoDB string

// demoNoSeed holds the value of the demo --no-seed flag.
var demoNoSeed bool

// demoSeedOnly holds the value of the demo --seed-only flag.
var demoSeedOnly bool

// demoSpanCadence holds the value of the demo --span-cadence flag, how often a span beat is
// appended to the audit chain. Zero leaves beats off.
var demoSpanCadence time.Duration

// demoAnchorTSA holds the value of the demo --anchor-tsa flag, the RFC 3161 authority the seeded
// chain is anchored at.
var demoAnchorTSA string

// demoAnchorAuthorities returns the RFC 3161 authorities the demo asks, in order, to anchor its
// seeded chain. A --anchor-tsa the caller set names the only one asked, and set empty it names
// none. Left at its default, freetsa.org is asked first and two free commercial authorities follow
// it, since freetsa.org answering 500 for a stretch left the public demo with no anchor at all.
//
// Each of them returns a token carrying its own certificate chain, which is all an offline verifier
// reads: the signature is checked against the carried certificate, and whether that authority is
// believed is the relying party's call, made with --tsa-cert. No authority here is trusted by the
// verifier more than any other.
func demoAnchorAuthorities(cmd *cobra.Command) []string {
	switch {
	case demoAnchorTSA == "":
		return nil
	case demoAnchorTSA != defaultTSA || cmd.Flags().Changed("anchor-tsa"):
		return []string{demoAnchorTSA}
	}
	return []string{defaultTSA, "http://timestamp.digicert.com", "http://timestamp.sectigo.com"}
}

// demoCmd runs a seeded, read-only SwitchTender instance for evaluation. It fills a fresh database
// with sample projects, templates, inventories, and real runs, then serves it with every mutating
// request rejected, so it is safe to expose publicly.
var demoCmd = &cobra.Command{
	Use:   "demo",
	Short: "Run a seeded, read-only demo instance.",
	Args:  cobra.NoArgs,
	RunE:  runDemo,
}

// init registers demo command flags.
func init() {
	demoCmd.Flags().StringVar(&demoAddr, "addr", defaultServeAddr, "Address the demo listens on.")
	demoCmd.Flags().StringVar(&demoDB, "db", "",
		"Database to seed and serve. Empty uses a fresh temporary SQLite file, removed when the demo "+
			"stops.")
	demoCmd.Flags().BoolVar(&demoNoSeed, "no-seed", false,
		"Serve the database as it already stands instead of seeding it. Use with a database a "+
			"previous --seed-only run prepared, so a public demo can swap in fresh data without "+
			"a gap in service.")
	demoCmd.Flags().BoolVar(&demoSeedOnly, "seed-only", false,
		"Seed the database and exit without serving, so the result can be swapped in later. "+
			"The result is served by demo --no-seed. serve refuses it on purpose: seeded runs "+
			"carry no approval seal and no adoption record.")
	demoCmd.Flags().StringVar(&demoAnchorTSA, "anchor-tsa", defaultTSA,
		"RFC 3161 authority that anchors the seeded chain, so the demo shows a real anchor. "+
			"Left unset, timestamp.digicert.com and timestamp.sectigo.com are asked when this one "+
			"fails. Empty seeds without anchoring; an unreachable authority is skipped with a "+
			"warning.")
	// The demo is the one build that actually sits behind a reverse proxy on the public internet,
	// and it had no way to be told so. Every per-client bound then keyed on the proxy's own address,
	// which is one address: the 32-stream-per-caller cap became a cap of 32 for every visitor at
	// once, and the held run at the center of the approvals story is non-terminal, so each visitor
	// who opens it and walks away holds a slot until they close the tab.
	demoCmd.Flags().StringSliceVar(&serveTrustedProxy, "trusted-proxy", nil,
		"CIDR of a reverse proxy whose client IP header to believe, repeatable. Required behind a "+
			"proxy: without it every visitor shares one per-client budget.")
	demoCmd.Flags().StringVar(&serveClientIPHeader, "client-ip-header", "",
		"Header carrying the real client address from a trusted proxy. Defaults to the leftmost "+
			"X-Forwarded-For entry.")
	demoCmd.Flags().DurationVar(&demoSpanCadence, "span-cadence", 0,
		"Append a span beat to the audit chain this often, for example 60s. Whole seconds only. "+
			"Zero leaves beats off.")
}

// demoPaths returns the database the demo seeds and serves, and the directory its producer identity
// lives in. An empty --db means a fresh temporary SQLite file.
//
// The identity follows the resolved database, the way serve and audit bundle do, rather than the
// raw flag. Reading the flag put it in the working directory whenever --db was empty, since the
// directory of an empty path is the current one. That is where a default install keeps its
// production key, because the default database path is a bare filename, so running the demo from a
// serve directory published the production install identity, public key, and fingerprint on the
// demo's unauthenticated trust document. Run anywhere else it dropped a fresh private key into an
// unrelated directory.
func demoPaths() (db, keyDir string, err error) {
	db = demoDB
	if db == "" {
		f, err := os.CreateTemp("", "switchtender-demo-*.db")
		if err != nil {
			return "", "", fmt.Errorf("demo database: %w", err)
		}
		db = f.Name()
		_ = f.Close()
	}
	return db, filepath.Dir(db), nil
}

// ownsDemoFiles reports whether a demo run made its database and assets only for itself, so they are
// its to remove when it stops. A --db run keeps what it was pointed at, and a --seed-only run keeps
// the database it seeded, which is what it is for.
func ownsDemoFiles(dbFlag string, seedOnly bool) bool {
	return dbFlag == "" && !seedOnly
}

// removeDemoFiles removes a temporary demo database, the files SQLite keeps beside it, and the demo's
// assets directory. Anything else beside the database stays, including the producer identity.
func removeDemoFiles(db, assets string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(db + suffix)
	}
	_ = os.RemoveAll(assets)
}

// demoAnsibleLocator returns the locator the demo starts Ansible through, built the way serve
// builds its own. It looks for the managed runtime where `switchtender ansible install` writes one
// with no flags: beside the database SWITCHTENDER_DB names, or beside the default database in the
// working directory. A --db moves it beside that database, as serve's --db does.
//
// The demo's own temporary database is never where a runtime was installed, so its folder is not
// consulted.
func demoAnsibleLocator(cmd *cobra.Command) *ansibleruntime.Locator {
	db := demoDB
	if db == "" {
		db = dbFromEnv(cmd, defaultDBPath)
	}
	return ansibleLocator(db)
}

// demoRunner returns the runner the demo seeds and serves through: the host Ansible runner,
// starting its commands from where ansible says.
func demoRunner(ansible *ansibleruntime.Locator) roundhouse.Runner {
	return roundhouse.NewAnsibleRunner(roundhouse.WithAnsibleLocator(ansible))
}

// demoPythonNeed returns the Python versions `switchtender ansible install` needs with no
// --version, read from the lock that command installs so the two cannot disagree.
func demoPythonNeed() string {
	lock, err := ansibleruntime.LockFor("")
	if err != nil {
		return "a python3 the release supports"
	}
	return "Python " + lock.PythonMin + " to " + lock.PythonMax
}

// checkDemoAnsible returns nil when the Ansible commands seeding starts are where ansible says,
// and otherwise the one line a reader acts on. Seeding runs real playbooks, so the check comes
// before a database is made.
//
// With nothing configured and no managed runtime in use, the line names the fix: Ansible on PATH,
// or `switchtender ansible install` with the Python versions that command needs. dbFlag is the
// --db value: with one set the runtime belongs beside that database, where the plain command
// would not put it, so the command names the directory. A configured directory without Ansible,
// or a managed runtime that cannot be used, is a different fault that installing a runtime does
// not mend, so that line carries the reason alone.
//
// A noSeed run serves a database seeded elsewhere and starts no playbook, so it is not checked.
func checkDemoAnsible(ansible *ansibleruntime.Locator, dbFlag string, noSeed bool) error {
	if noSeed {
		return nil
	}
	const need = "demo needs Ansible, because seeding runs real playbooks"
	cmds := ansible.Locate()
	for _, name := range []string{"ansible-playbook", "ansible-inventory"} {
		_, err := cmds.Path(name)
		if err == nil {
			continue
		}
		if cmds.Source != ansibleruntime.SourcePath {
			return fmt.Errorf("%s: %w", need, err)
		}
		install := "`switchtender ansible install` in this folder"
		if dbFlag != "" && ansible.Root() != "" {
			install = "`switchtender ansible install --dir " + ansible.Root() + "`"
		}
		return fmt.Errorf("%s: put ansible-playbook and ansible-inventory on PATH, or run %s, "+
			"which needs %s: %w", need, install, demoPythonNeed(), err)
	}
	return nil
}

// demoDispatcher returns the dispatcher the demo seeds and serves through, over bundle with runner,
// and a cleanup that closes it and removes the cache its projects sync into.
//
// The stale-lease janitor is off for the demo. It abandons a split or pipeline parent still pending
// past a cutoff it measures against the real clock, which assumes the parent's created time tracks
// that clock. The seed clock deliberately parks created times hours in the past, so every fresh
// parent would read as long abandoned and be interrupted the instant it was submitted. The demo is
// one process driving every run to completion in hand, with no dead coordinator to reclaim, so the
// janitor has nothing to do here anyway.
//
// Projects are wired as serve wires them. Every run the demo holds comes from one of its seeded
// projects, the git folders the seed materializes on this server, and a held run is pinned to the
// commit its project holds, which takes a syncer. Without one the demo refused every run that named
// a project, and a held run must name one. The checkouts are this process's scratch, so the cache
// is a temporary folder removed when the demo stops. A project's collections are installed by the
// ansible-galaxy ansible names, as serve installs them, so they come from the Ansible its runs use.
func demoDispatcher(bundle storeBundle, runner roundhouse.Runner, ansible *ansibleruntime.Locator,
	hub *live.Hub, clock func() time.Time, log *zap.Logger) (*dispatch.Dispatcher, func(), error) {
	cache, err := os.MkdirTemp("", "switchtender-demo-projects-*")
	if err != nil {
		return nil, nil, fmt.Errorf("demo project cache: %w", err)
	}
	syncer, err := project.NewSyncer(cache, galaxySyncerOpts(ansible)...)
	if err != nil {
		_ = os.RemoveAll(cache)
		return nil, nil, fmt.Errorf("demo project cache: %w", err)
	}
	disp := dispatch.New(bundle.Runs(), runner, log, dispatch.WithPublisher(hub),
		dispatch.WithAudits(bundle.Audits()),
		dispatch.WithClock(clock),
		dispatch.WithNoJanitor(),
		dispatch.WithPolicies(bundle.Policies()),
		dispatch.WithDecisions(bundle.Decisions()),
		dispatch.WithPresence(bundle.Attention()),
		dispatch.WithProjects(bundle.Projects(), syncer))
	return disp, func() {
		disp.Close()
		_ = os.RemoveAll(cache)
	}, nil
}

// listenDemo binds the demo's address before anything is seeded, so a port another server holds is
// refused at once rather than after the minutes seeding takes, and the address stays the demo's from
// then on.
//
// A bind alone does not prove the port is free. macOS binds 127.0.0.1:8080 beside a server listening
// on every address at 8080, and then that one address reaches the demo while localhost and the LAN
// reach the other server. serve listens on the same default, so a demo started beside the getting
// started server split it that way. So the address is dialed first, and a connection that is
// accepted means a server already answers there.
func listenDemo(addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: --addr %q: %w", ErrUsage, addr, err)
	}
	taken := fmt.Errorf("%w: another server already answers at %s, such as switchtender serve on "+
		"the same default address; stop it, or give the demo another port with --addr%s",
		errAddrTaken, addr, nextAddrHint(host, port))
	for _, target := range demoDialTargets(host) {
		conn, derr := net.DialTimeout("tcp", net.JoinHostPort(target, port), demoDialTimeout)
		if derr == nil {
			_ = conn.Close()
			return nil, taken
		}
	}
	ln, err := net.Listen("tcp", addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, taken
	}
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	return ln, nil
}

// demoDialTargets returns the hosts listenDemo dials to find a server already answering on the
// demo's port. An address that listens on every interface is reached through loopback.
func demoDialTargets(host string) []string {
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return []string{"127.0.0.1", "::1"}
	}
	return []string{host}
}

// nextAddrHint returns an example --addr on the port after port, empty when port is not a number
// with a port after it.
func nextAddrHint(host, port string) string {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n >= 65535 {
		return ""
	}
	return ", for example --addr " + net.JoinHostPort(host, strconv.Itoa(n+1))
}

// runDemo seeds a database and serves it read-only until interrupted.
func runDemo(cmd *cobra.Command, _ []string) error {
	log, err := logutil.New()
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer func() { _ = log.Sync() }()
	// The demo anchors its seeded chain through the guarded timestamp client, which never reads the
	// ambient HTTPS_PROXY, so a proxied evaluator needs the same egress setting serve takes.
	if err := applyEgressProxy(log); err != nil {
		return err
	}

	if demoNoSeed && demoSeedOnly {
		return errors.New("--no-seed and --seed-only are opposites; pass at most one")
	}
	if demoSpanCadence != 0 && (demoSpanCadence < time.Second || demoSpanCadence%time.Second != 0) {
		return fmt.Errorf("--span-cadence must be a whole number of seconds, at least 1s, got %s",
			demoSpanCadence)
	}

	// Seeding runs real playbooks, so a machine with no Ansible is told so here, before a database
	// is made or a playbook is started.
	ansible := demoAnsibleLocator(cmd)
	if err := checkDemoAnsible(ansible, demoDB, demoNoSeed); err != nil {
		return err
	}
	// The address is taken before a database is made or seeding starts, so a port another server
	// holds is refused now rather than after seeding. A --seed-only run serves nothing.
	var ln net.Listener
	if !demoSeedOnly {
		ln, err = listenDemo(demoAddr)
		if err != nil {
			return err
		}
		defer func() { _ = ln.Close() }()
	}

	db, keyDir, err := demoPaths()
	if err != nil {
		return err
	}
	// A temporary database this run made, and the assets it wrote, are this run's to remove once it
	// stops serving. Both stayed in the temp directory after every run, and a machine that ran the
	// demo often held hundreds of them.
	if ownsDemoFiles(demoDB, demoSeedOnly) {
		defer removeDemoFiles(db, demo.AssetsDir())
	}
	// Interrupts are caught from here on rather than once serving starts, so a stop during seeding,
	// which runs playbooks and takes a while, still returns through the cleanup above. Caught only at
	// serving, a stop during seeding killed the process where it stood.
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Behind a reverse proxy, every per-client budget has to key on the client rather than on the
	// proxy. Without this the demo's own 32-stream-per-caller cap applied to all visitors together,
	// so the thirty-third open run page anywhere in the world was refused.
	var proxies []*net.IPNet
	for _, c := range serveTrustedProxy {
		_, n, perr := net.ParseCIDR(strings.TrimSpace(c))
		if perr != nil {
			return fmt.Errorf("--trusted-proxy %q is not a CIDR: %w", c, perr)
		}
		proxies = append(proxies, n)
	}
	server.SetTrustedProxies(proxies)
	server.SetClientIPHeader(serveClientIPHeader)

	bundle, err := openBundle(db)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = bundle.Close() }()
	store := bundle.Runs()

	hub := live.NewHub()
	// A clock parked in the recent past so seeded runs carry a believable history: their records, the
	// audit entries that record their outcomes, and the receipts built from those entries all agree on
	// a time hours ago rather than the single instant the seed ran. The seeder steps it between runs.
	// It governs only the run and outcome timestamps, never the leases the store ages against.
	seedClock := demo.NewSeedClock()
	// The demo serves the policy endpoints, so it enforces them too. Displaying policies that gate
	// nothing teaches the wrong thing about how the product behaves.
	disp, closeDisp, err := demoDispatcher(bundle, demoRunner(ansible), ansible, hub, seedClock.Now,
		log)
	if err != nil {
		return err
	}
	defer closeDisp()

	if demoNoSeed {
		log.Info("demo: serving the database as it stands, no seeding")
	} else {
		log.Info("demo: seeding sample data, this runs real playbooks and takes a couple of minutes")
	}
	seedDeps := demo.Deps{
		Submitter: disp, Runs: store, Projects: bundle.Projects(),
		Inventories: bundle.Inventories(), Templates: bundle.Templates(),
		Credentials: bundle.Credentials(),
		Policies:    bundle.Policies(), Users: bundle.Users(), Tokens: bundle.Tokens(),
		Approver:   disp,
		InvSources: bundle.InventorySources(),
		Audit:      bundle.Audits(),
		Schedules:  bundle.Schedules(),
		Clock:      seedClock,
		AnchorTSAs: demoAnchorAuthorities(cmd),
	}
	// The demo's chain commits to the install that produced it, the same binding serve makes, and it
	// has to be in place before seeding so every seeded entry carries it. Without it the demo's
	// published receipts name no producer, which is exactly the lift the threat model says the
	// binding prevents: keep the claims and the genuine anchor, rewrite the producer, re-sign, and a
	// relying party pinning that second key reads the demo's history as its own. The demo is the one
	// install whose bundles strangers actually fetch, so it is the worst one to leave unbound.
	//
	// The anchor binds to the same identity, so a fetched bundle names the install the anchor does.
	// No identity is not fatal: the seed continues unbound and unanchored.
	if id, ierr := loadProducerIdentity(ctx, bundle.Audits(), db); ierr == nil {
		if binder, ok := bundle.Audits().(audit.InstallBinder); ok {
			binder.BindInstall(id.InstallID)
		} else {
			log.Warn("demo: audit store cannot be bound to this install, so its entries will not " +
				"commit to who produced them")
		}
		if len(seedDeps.AnchorTSAs) > 0 {
			seedDeps.InstallID = id.InstallID
		}
	} else {
		log.Warn("demo: no producer identity, so entries are not bound to this install and " +
			"anchoring is skipped: " + ierr.Error())
	}
	if !demoNoSeed {
		err := demo.Seed(ctx, seedDeps, log)
		if ctx.Err() != nil {
			// A stop asked for during seeding is not a seeding failure, whatever the step it cut
			// short reported.
			log.Info("demo: interrupted while seeding")
			return nil
		}
		if err != nil {
			return fmt.Errorf("seed demo: %w", err)
		}
	}
	if demoSeedOnly {
		log.Info("demo: seeded, exiting without serving")
		return nil
	}

	// The demo serves read-only, but beats are server-initiated writes to the audit store rather
	// than API mutations, so the live feed works there too. A --seed-only run returns above and
	// never starts the emitter.
	if demoSpanCadence > 0 {
		beats := spanbeat.NewEmitter(auditBeatStore{store: bundle.Audits()}, demoSpanCadence, log)
		beats.Start()
		defer beats.Close()
		log.Info("span beats enabled", zap.Duration("cadence", demoSpanCadence))
	}

	sealer := newSealerFromEnv(log)
	// The demo publishes a signing identity too, so a visitor can fetch the trust document and check
	// an exported bundle end to end rather than take the description on faith.
	var demoProducer *audit.Identity
	if id, err := audit.LoadIdentity(keyDir); err != nil {
		log.Warn("producer identity unavailable: " + err.Error())
	} else {
		demoProducer = &id
	}
	httpServer := &http.Server{
		Addr: demoAddr,
		Handler: server.New(store, disp, log, server.WithStreamer(hub),
			server.WithSchedules(bundle.Schedules()),
			server.WithProjects(bundle.Projects()),
			server.WithTemplates(bundle.Templates()),
			server.WithInventories(bundle.Inventories()),
			server.WithCredentials(bundle.Credentials(), sealer),
			server.WithInventorySources(bundle.InventorySources(), disp),
			server.WithInventoryPreviewer(disp),
			server.WithTriggers(bundle.Triggers(), sealer),
			server.WithNotificationTargets(bundle.Notifications()),
			server.WithFactCache(bundle.FactCache()),
			server.WithAttention(attentionSource(bundle, nil)),
			server.WithTeams(bundle.Teams()),
			// The users page asks for organizations, so without this the demo answered 404 on a
			// page a visitor is invited to open, and showed no organizations at all. Serve wires
			// this; the demo did not, which made a shipped feature invisible in the one place it
			// is being shown off.
			server.WithOrgs(bundle.Orgs()),
			server.WithGrants(bundle.Grants(), false),
			server.WithAudit(bundle.Audits()),
			server.WithProducerIdentity(demoProducer, resolveVersion()),
			server.WithPolicies(bundle.Policies()),
			server.WithUsers(bundle.Users()),
			server.WithApprover(disp),
			server.WithBranchGaps(disp),
			server.WithDecisions(bundle.Decisions()),
			server.WithDocs(docsFS),
			server.WithReadOnly(true), server.WithDemo(true)).Handler(),
		// The same timeouts serve sets. The demo is the one process actually exposed to the public
		// internet, and it was the one without them: Go falls an unset IdleTimeout back to
		// ReadTimeout, and an unset ReadTimeout means no timeout, so abandoned keep-alive
		// connections were never closed.
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("switchtender demo serving (read-only)", zap.String("addr", ln.Addr().String()))
		serveErr := httpServer.Serve(ln)
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		errCh <- serveErr
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return <-errCh
	}
}

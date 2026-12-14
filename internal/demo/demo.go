// Package demo seeds a SwitchTender store with sample data by running real jobs through the engine:
// Ansible playbooks plus Bash, Python, Terraform, and Go. A public read-only instance then serves
// what those runs produced. Part of what a visitor reads there is measured and part of it is
// declared, and the line between the two is drawn here, in one place, because the demo is what a
// skeptical evaluator opens first.
//
// Measured. Every seeded run except the one the policy gate holds is a process this host really
// executed, and its events, per-task and per-host results, exit statuses, and durations are read
// back from that process's own output. The split shards, the mixed-tool pipelines, and the flaky
// host on the fleet page are what those runs did. The audit chain is appended and hash linked the
// way a live mutation appends it, each run's receipt redeems against its own creation entry, and
// the anchor, where an authority is configured and reachable, is a token that authority signed.
// The count on the drift page is a byte comparison the check playbook really performed.
//
// Declared. The estate is a fixture. Every host in the sample inventory is the single box serving
// the demo, reached over a local connection, so each host's identity is declared in
// assets/facts.yml and published through the same facts channel a gather uses, and each host's
// current configuration is written out per host by the seeder from assets/config. Which host fails
// is chosen as well: site.yml runs /bin/false on the host a run's fail_host variable names, so the
// failure is a real nonzero exit on a real task, staged so fleet memory has something to remember.
// The creation entry each run carries and the change history seedConfig appends name API calls the
// seeder performed directly rather than over HTTP. Their times are chosen too. The seed clock parks
// the runs across the recent past so the history reads like a fleet that has been working, while
// each run's duration stays the real elapsed time of the process that produced it. A run's origin
// is declared as well, and it names the record that really fired it: seedConfig returns the ids it
// minted and the run seeding asks for them by name.
//
// It did not always. The origins used to be fixed strings like "tpl_deploy_web" chosen here, which
// nothing in the store answered to. That was harmless while the origin chip only opened a list
// page, and it stopped being harmless the day the Templates page grew a History button that
// searches runs by the template's real id: the button was wrong on every row while promising "See
// every run this template has produced". A seeded record that names a record nothing stored is a
// dead end waiting for a feature to find it.
//
// Where no record exists to name, the origin is the API rather than an invented id. Gathering the truth
// about the one box reports that box once per host, which leaves the fleet, host, and drift pages
// showing one machine six times and publishes the demo server's own hostname and address to anyone
// who loads a page. Staging the runs, their results, or the chain would fake the evidence this
// product exists to produce, on the install strangers use to decide whether to believe any of it.
package demo

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/auth"
	"github.com/kordloom/switchtender/internal/credential"
	"github.com/kordloom/switchtender/internal/inventory"
	"github.com/kordloom/switchtender/internal/invsource"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/schedule"
	"github.com/kordloom/switchtender/internal/template"
	"github.com/kordloom/switchtender/internal/user"
	"github.com/kordloom/switchtender/internal/util"
)

// assets holds the playbook, inventory, and Terraform configuration the seeder runs.
//
//go:embed assets
var assets embed.FS

// Submitter accepts the run shapes the seeder produces. The dispatcher satisfies it.
type Submitter interface {
	// Submit accepts a single run.
	Submit(ctx context.Context, playbook, inventory string, opts ...run.SubmitOption) (*run.Run, error)
	// SubmitSplit accepts a run sharded across the inventory.
	SubmitSplit(ctx context.Context, playbook, inventory string, shards int, opts ...run.SubmitOption) (*run.Run, error)
	// SubmitPipeline accepts ordered playbook steps as one pipeline.
	SubmitPipeline(ctx context.Context, name, inventory string, steps []run.PipelineStep, opts ...run.SubmitOption) (*run.Run, error)
}

// Approver decides on a run the policy gate is holding. The dispatcher satisfies it.
type Approver interface {
	// Approve releases a held run for execution and records who decided.
	Approve(ctx context.Context, id string, by outcome.Decider) (*run.Run, error)
}

// Deps are the stores and submitter the seeder writes through.
type Deps struct {
	// Submitter runs the demo runs through the engine.
	Submitter Submitter
	// Runs reads run state while the seeder waits for terminal runs.
	Runs run.Store
	// Projects, Inventories, Templates, and Credentials hold the browsable sample configuration.
	Projects    project.Store
	Inventories inventory.Store
	Templates   template.Store
	Credentials credential.Store
	// Policies and Users hold sample governance rules and accounts, so those pages show real data.
	Policies policy.Store
	Users    user.Store
	// Tokens holds the agent's token, minted the way the command line mints one, so the agent the
	// demo shows asks for its runs through the real gate with a real credential. Nil skips the
	// agent's runs, so a bare Deps still seeds.
	Tokens auth.Store
	// Approver decides on the held run the governance seed approves. Nil seeds the run the gate is
	// still holding and skips the approved one, so a bare Deps still seeds.
	Approver Approver
	// InvSources holds sample dynamic inventory sources, so that page shows the relationship
	// between a source and the inventory it refreshes.
	InvSources invsource.Store
	// Audit records the sample change history, so the tamper-evident chain has something to
	// verify rather than an empty page.
	Audit audit.Store
	// Schedules holds the sample cron entries, so that page shows real cadences.
	Schedules schedule.Store
	// AnchorTSAs are the RFC 3161 authorities the seeder asks, in order, to fix the seeded chain's
	// head, so the demo shows a real anchor rather than none. Each is asked again after a short
	// pause before the next is tried, since a free authority answering 500 for a minute is routine.
	// Empty skips anchoring, which is what tests and hermetic seeds want. Failure at every authority
	// is a log line, never an error, so an offline demo still seeds; it simply stays unanchored the
	// way any offline install would.
	AnchorTSAs []string
	// InstallID names the install whose chain the anchor fixes. Required when AnchorTSAs is set,
	// and it is what makes the tree anchor's root recomputable at all.
	InstallID string
	// Repos is the folder holding the demo's git repositories, one per seeded project, each a working
	// copy with its history in .git. Empty means the folder materialize writes, which is where Seed
	// puts them. The seeded projects name these folders as their remotes.
	Repos string
	// Clock parks the timestamps of seeded runs in the recent past and steps forward between them, so
	// the run history spreads across the last several hours the way a live fleet's would rather than
	// piling into the seed instant. Nil seeds every run at the real wall clock. It must be the same
	// clock the dispatcher was given through dispatch.WithClock, or the record and its outcome entry
	// disagree on when the run happened.
	Clock *SeedClock
}

// The demo lays its seeded runs across a window of the recent past so the overview's activity chart,
// the runs list, and fleet memory read like a fleet that has been working, not one seeded in a single
// instant. The window opens seedRunWindow ago and closes no later than seedRunMargin before now, and
// the seeder steps the clock seedRunGap forward once each run's record and outcome have landed.
const (
	// Wide enough that the gaps below cannot consume it. Sixteen runs at seedRunGap need 640
	// minutes and the old 11 hour window offered 645, so the last runs seeded arrived at the ceiling
	// with nothing left to spend: the clock then returned the same instant to every later read, and
	// the governance showcase, seeded last, was created, approved and executed at one timestamp,
	// which is precisely the story that run exists to tell.
	seedRunWindow = 16 * time.Hour
	seedRunMargin = 15 * time.Minute
	seedRunGap    = 40 * time.Minute
	// seedHistoryDays is how many nights of scheduled audits precede the run window, so the runs
	// list and the overview's two-week chart read like a fleet audited every night rather than one
	// seeded in an afternoon. The clock opens this much earlier than the window, and the nightly
	// runs are placed in that stretch at the times their schedule really fires.
	seedHistoryDays = 14
	seedHistorySpan = seedHistoryDays * 24 * time.Hour
	// seedHistoryBackshiftHours pushes the seeded change history back so all of it predates the run
	// window. The runs commit their outcomes to the same chain after this history is appended, so
	// keeping the history older leaves the chain's times descending with its sequence, the way a live
	// chain reads, rather than a run outcome from hours ago landing beneath a newer config change.
	// Derived from the window rather than written beside it. The two were independent constants that
	// had to satisfy backshift > window, which nothing enforced, so widening the window silently put
	// the seeded history inside it and the chain's times stopped descending with its sequence.
	seedHistoryBackshiftHours = int((seedHistorySpan+seedRunWindow)/time.Hour) + 1
	// seedScheduleZone is the zone every seeded cron expression is read in, and the one the schedules
	// page names beside each cadence. Without it a schedule is read in whatever zone the server
	// happens to sit in and the page shows the expression alone, so "0 2 * * *" tells a visitor that
	// something fires at two o'clock somewhere they cannot see. UTC is the only zone that is always
	// resolvable, including on an install with no timezone database, so naming it can never be the
	// reason a seeded schedule is refused.
	seedScheduleZone = "UTC"
)

// The seeded projects and what the demo's held runs name inside them. A run an approval stands in
// front of must come from a project, since a playbook or a Terraform root named by a path binds
// nothing, so the governance showcase, the waiting release, and the agent's restart and apply are
// each drawn from one of these by name.
const (
	// webProject is the project holding the web tier's playbooks and the estate's inventory.
	webProject = "web-platform"
	// dbProject is the project holding the database playbooks and the Terraform roots.
	dbProject = "database-ops"
	// projectPlaybook is the web tier's deploy playbook inside webProject.
	projectPlaybook = "site.yml"
	// projectRestart is the playbook the agent's restart runs inside webProject.
	projectRestart = "restart-app.yml"
	// projectInventory is the estate's inventory inside webProject and inside dbProject, the same
	// hosts as assets/inv.ini.
	projectInventory = "inv.ini"
	// projectNetwork is the network root inside dbProject that the seeded plans check and the
	// agent's apply plans.
	projectNetwork = "infra/network"
	// projectMigrate is the database migration playbook inside dbProject.
	projectMigrate = "migrate.yml"
	// projectAudit is the nightly audit playbook inside webProject.
	projectAudit = "audit.yml"
	// projectFacts is the fleet facts playbook inside webProject.
	projectFacts = "facts.yml"
	// projectDrift is the configuration drift check inside webProject.
	projectDrift = "drift.yml"
	// projectLegacyNetwork is the decommissioned network root inside dbProject, whose state still
	// holds the subnets its configuration dropped, so a plan there destroys them and the plan gate
	// has a real destroy to hold.
	projectLegacyNetwork = "infra/legacy-network"
)

// SeedClock is the demo's stand-in for the wall clock. Its cursor opens in the past and advances by
// the real time that elapses between readings, so a run whose tasks took six seconds shows a
// six-second duration, and the cursor is strictly monotonic, so a run's created, claimed, started,
// and ended stamps can never invert however the seeder and the dispatcher's worker goroutines
// interleave their reads. An earlier design advanced a fixed millisecond per read, which collapsed
// every run's span to a couple of milliseconds; a later one read a fixed shift off the real clock,
// which restored real durations but let a between-run step race the workers and stamp a claim hours
// after the run it belonged to had ended. This design keeps both properties: real elapsed durations
// and an order that can never go backward. It never passes its ceiling, so no seeded time is near or
// past now.
type SeedClock struct {
	// mu serializes reads and steps so concurrent shard executions and the seeder never race.
	mu sync.Mutex
	// cursor is the last time handed out; every read advances it by real elapsed time.
	cursor time.Time
	// realAt is the real wall time at the last read, so the next read advances the cursor by however
	// much real time has passed since.
	realAt time.Time
	// ceiling is the latest time the clock will ever return, holding every stamp safely before now.
	ceiling time.Time
	// windowAt is where the run window opens, after the nightly history the clock opens on.
	windowAt time.Time
	// last is the previous value handed out, so saturation is detectable rather than silent.
	last time.Time
}

// NewSeedClock returns a clock whose cursor opens seedHistorySpan before the run window, which
// itself opens seedRunWindow before now.
func NewSeedClock() *SeedClock {
	now := time.Now()
	return &SeedClock{
		cursor:   now.Add(-seedRunWindow - seedHistorySpan),
		realAt:   now,
		ceiling:  now.Add(-seedRunMargin),
		windowAt: now.Add(-seedRunWindow),
	}
}

// Now advances the cursor by the real time elapsed since the last read and returns it, strictly after
// the previous reading and never past the ceiling. It is the function handed to dispatch.WithClock.
func (c *SeedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	real := time.Now()
	step := real.Sub(c.realAt)
	if step < time.Millisecond {
		step = time.Millisecond
	}
	c.realAt = real
	c.cursor = c.cursor.Add(step)
	if c.cursor.After(c.ceiling) {
		c.cursor = c.ceiling
	}
	c.last = c.cursor
	return c.cursor
}

// jumpTo moves the cursor forward to at, so the next seeded run lands then, without passing the
// ceiling. It never moves the cursor backward, which keeps every stamp handed out in order.
func (c *SeedClock) jumpTo(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.After(c.ceiling) {
		at = c.ceiling
	}
	if at.After(c.cursor) {
		c.cursor = at
	}
}

// openRunWindow moves the cursor to where the run window opens, once the nightly history before it
// is seeded. A seed that placed no history opens the window here all the same.
func (c *SeedClock) openRunWindow() {
	c.jumpTo(c.windowAt)
}

// advance steps the cursor forward by gap so the next seeded run lands that much later, without
// passing the ceiling. It does not touch realAt, so the next real-elapsed step is unaffected.
func (c *SeedClock) advance(gap time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cursor = c.cursor.Add(gap)
	if c.cursor.After(c.ceiling) {
		c.cursor = c.ceiling
	}
}

// Seed populates the stores with sample configuration and a set of runs that exercise the matrix,
// splits, mixed-tool pipelines, and cross-run fleet memory. It runs real jobs locally, so it needs
// ansible on the PATH and uses bash, python3, terraform, and go when they are present. A tool whose
// binary is missing is logged and skipped rather than left as a broken failure. It returns when
// every seeded run has finished.
func Seed(ctx context.Context, d Deps, log *zap.Logger) error {
	dir, err := materialize()
	if err != nil {
		return fmt.Errorf("materialize demo assets: %w", err)
	}
	// The projects publish the working copies materialize just committed, so a held run drawn from
	// one syncs and pins a commit this server holds.
	d.Repos = filepath.Join(dir, "repos")
	ids := seedConfig(ctx, d, log)

	// Every Ansible run is drawn from a project and names its playbook and inventory inside it, the
	// way a real install runs them. They used to name files in the materialized temporary directory,
	// so the public demo's runs list and every run page showed paths such as
	// /tmp/switchtender-demo-assets-NNN/site.yml, which read as debris rather than as an estate.
	playbook, inv := projectPlaybook, projectInventory
	web := run.WithProject(ids.id(ids.Projects, webProject, ""))
	db := run.WithProject(ids.id(ids.Projects, dbProject, ""))

	// Two weeks of the nightly audit, fired the way its schedule fires it, before the run window.
	if err := seedNightlyHistory(ctx, d, projectAudit, inv, ids, log); err != nil {
		return err
	}
	if d.Clock != nil {
		d.Clock.openRunWindow()
	}

	// Plain runs where db01 flaps between failing and passing, so fleet memory marks it flaky.
	var replayed string
	failByRun := []string{"", "db01", "", "db01", ""}
	for i, failHost := range failByRun {
		// Alternate origins so the runs list shows the full provenance vocabulary.
		source, sourceID, actor := "schedule", ids.id(ids.Schedules, "Nightly audit", "sch_nightly"), "deploy-bot"
		if i%2 == 1 {
			source, sourceID, actor = "template", ids.id(ids.Templates, "Deploy web", "tpl_deploy_web"), "admin"
		}
		opts := seedOpts(ctx, d, source, sourceID, actor,
			map[string]string{"env": "prod", "team": "platform"}, append(failVars(failHost), web)...)
		r, err := d.Submitter.Submit(ctx, playbook, inv, opts...)
		if err != nil {
			return fmt.Errorf("seed run: %w", err)
		}
		settle(ctx, d, r.ID)
		// The first of these is what the rerun below replays. A run chipped "Rerun" whose tooltip
		// offers to open the run it replayed has to have one: seeded without it the chip was a
		// plain span promising a link that did not exist, and the detail page carried no "Rerun
		// of" row at all.
		if replayed == "" {
			replayed = r.ID
		}
	}

	// A split where one shard fails, showing the merged matrix and failed-shard isolation.
	split, err := d.Submitter.SubmitSplit(ctx, playbook, inv, 3,
		seedOpts(ctx, d, "template", ids.id(ids.Templates, "Deploy web", "tpl_deploy_web"), "admin",
			map[string]string{"env": "prod", "ticket": "OPS-482", "change": "OPS-482-web-rollout"},
			append(failVars("db01"), web)...)...)
	if err != nil {
		return fmt.Errorf("seed split: %w", err)
	}
	settle(ctx, d, split.ID)

	// A clean three-step Ansible pipeline. It carries the same change label as the split above, so
	// the demo holds a change that failed and was then put right. That mixed outcome is the shape a
	// real change takes and the one a single run can never show, and a demo where every change is
	// one green run demonstrates nothing.
	steps := []run.PipelineStep{
		{Name: "prepare", Playbook: playbook},
		{Name: "migrate", Playbook: playbook},
		{Name: "verify", Playbook: playbook},
	}
	pipe, err := d.Submitter.SubmitPipeline(ctx, "Release 4.2", inv, steps,
		seedOpts(ctx, d, "api", "", "deploy-bot",
			map[string]string{"env": "prod", "ticket": "REL-42", "change": "OPS-482-web-rollout"},
			web)...)
	if err != nil {
		return fmt.Errorf("seed pipeline: %w", err)
	}
	settle(ctx, d, pipe.ID)

	// One more failure on a different host for variety. It is labeled for the estate it targets: the
	// demo seeds one inventory, so a run against it labeled with another environment contradicts the
	// inventory page a click away.
	last, err := d.Submitter.Submit(ctx, playbook, inv,
		seedOpts(ctx, d, "rerun", "", "admin",
			map[string]string{"env": "prod", "team": "edge"},
			append(failVars("edge01"), run.WithRerunOf(replayed), web)...)...)
	if err != nil {
		return fmt.Errorf("seed run: %w", err)
	}
	settle(ctx, d, last.ID)

	// A run behind each of the two remaining templates. Every seeded template now has history, so
	// no History button lands on "no runs match your search" on a read-only demo where a visitor
	// cannot launch one. Each runs the playbook its own template names, rather than being pointed at
	// site.yml to make the count work: a template whose history shows a run of something else is
	// the same lie in a quieter voice.
	migrate, err := d.Submitter.Submit(ctx, projectMigrate, inv,
		seedOpts(ctx, d, "template", ids.id(ids.Templates, "Migrate database", "tpl_migrate"), "admin",
			map[string]string{"env": "prod", "team": "data"}, db)...)
	if err != nil {
		return fmt.Errorf("seed migrate run: %w", err)
	}
	settle(ctx, d, migrate.ID)

	audit, err := d.Submitter.Submit(ctx, projectAudit, inv,
		seedOpts(ctx, d, "template", ids.id(ids.Templates, "Nightly audit", "tpl_nightly"), "deploy-bot",
			map[string]string{"env": "prod", "team": "platform"}, web)...)
	if err != nil {
		return fmt.Errorf("seed audit run: %w", err)
	}
	settle(ctx, d, audit.ID)

	// One fact-gathering play, so every host page shows its distribution, kernel, and the rest
	// rather than an empty panel.
	// No schedule is seeded for fact gathering, so this records the API as its origin rather than
	// naming a schedule nothing stored. A run whose origin names a record that does not exist is
	// how the Templates History button came to be wrong on every row.
	factsOpts := seedOpts(ctx, d, "api", "", "deploy-bot", map[string]string{"env": "prod"}, web)
	if factsRun, err := d.Submitter.Submit(ctx, projectFacts, inv, factsOpts...); err == nil {
		settle(ctx, d, factsRun.ID)
	} else {
		log.Warn("demo: seed fact gather: " + err.Error())
	}

	// A dry run of a check playbook surfaces configuration drift per host on the Drift page.
	driftOpts := seedOpts(ctx, d, "schedule", ids.id(ids.Schedules, "Hourly drift check",
		"sch_drift_check"), "deploy-bot", map[string]string{"env": "prod"}, run.WithDryRun(true), web)
	if driftRun, err := d.Submitter.Submit(ctx, projectDrift, inv, driftOpts...); err == nil {
		settle(ctx, d, driftRun.ID)
	} else {
		log.Warn("demo: seed drift check: " + err.Error())
	}

	if err := seedMultiTool(ctx, d, ids, log); err != nil {
		return err
	}

	seedGovernance(ctx, d, projectPlaybook, projectInventory, ids, log)
	// Like every terraform run here it needs terraform on the host, and seedMultiTool has already
	// said once, naming terraform, what a visitor will not see when it is missing.
	if have("terraform") {
		seedHeldDestroy(ctx, d, ids.id(ids.Projects, dbProject, ""), log)
	}

	// A person's release waiting at its approval step, and then the agent, last, so what the agent
	// asked for and what the gate did about it sit at the top of the runs list.
	seedWaitingWorkflow(ctx, d, ids.id(ids.Projects, webProject, ""), log)
	seedAgent(ctx, d, ids, log)

	normalizeClaimStamps(ctx, d, log)

	linkScheduleLastRuns(ctx, d, log)

	seedAnchors(ctx, d, log)

	// After the runs, so it backdates readings beside the ones those gathers just wrote rather than
	// being overwritten by them.
	seedEstateHistory(ctx, d)

	log.Info("demo: seeded sample projects, templates, inventories, and runs")
	return nil
}

// seedAnchors fixes the seeded chain at a public timestamp authority, once by its newest link and
// once by its tree root, so the demo's verify endpoint and its receipts each show a real anchor.
//
// The homepage dares a visitor to pull the demo's history and try to refute it. With zero anchors
// the strongest verdict a verifier can reach is "nothing was altered", while "nothing was removed
// from the end" goes unanswered, and the one box built to demonstrate the product undersells it.
// The tokens are real ones from a real authority. A reference anchor would point a refuter at a
// location holding nothing, which is worse than no anchor at all.
func seedAnchors(ctx context.Context, d Deps, log *zap.Logger) {
	if len(d.AnchorTSAs) == 0 || d.InstallID == "" {
		return
	}
	anchors, ok := d.Audit.(audit.AnchorStore)
	if !ok {
		return
	}
	var chain []*audit.Entry
	if err := d.Audit.ChainScan(ctx, 0, func(e *audit.Entry) error {
		chain = append(chain, e)
		return nil
	}); err != nil || len(chain) == 0 {
		log.Warn("demo: anchoring skipped: could not read the chain")
		return
	}
	newest := chain[len(chain)-1]

	a, tsa := mintSeedAnchor(ctx, d.AnchorTSAs, audit.AnchorShapeLinear, d.InstallID, newest,
		newest.Seq, newest.Hash, log)
	if a == nil {
		log.Warn("demo: no timestamp authority answered, seeding continues unanchored")
		return
	}
	saveSeedAnchor(ctx, anchors, a, tsa, log)
	size, root, err := audit.TreeHead(chain, d.InstallID)
	if err != nil {
		return
	}
	// The authority that just answered goes first, so both shapes usually name the same one.
	rest := slices.DeleteFunc(slices.Clone(d.AnchorTSAs), func(u string) bool { return u == tsa })
	order := append([]string{tsa}, rest...)
	a, tsa = mintSeedAnchor(ctx, order, audit.AnchorShapeTree, d.InstallID, newest, size, root, log)
	if a == nil {
		log.Warn("demo: no timestamp authority anchored the tree root")
		return
	}
	saveSeedAnchor(ctx, anchors, a, tsa, log)
}

// seedAnchorAttempts is how many times the seeder asks one timestamp authority before moving on to
// the next, and seedAnchorRetryWait is the pause between those asks.
const (
	seedAnchorAttempts  = 2
	seedAnchorRetryWait = time.Second
)

// mintSeedAnchor asks each authority in tsas in turn for an anchor of shape over link at seq, and
// returns the first anchor a verifier would accept with the authority that issued it, or nil when
// none did. Both shapes cover newest, so a token dated before it is refused here rather than failing
// every bundle the demo serves.
func mintSeedAnchor(ctx context.Context, tsas []string, shape, installID string, newest *audit.Entry,
	seq int64, link string, log *zap.Logger) (*audit.Anchor, string) {
	for _, tsa := range tsas {
		for attempt := 1; attempt <= seedAnchorAttempts; attempt++ {
			if attempt > 1 {
				select {
				case <-ctx.Done():
					return nil, ""
				case <-time.After(seedAnchorRetryWait):
				}
			}
			actx, cancel := context.WithTimeout(ctx, 20*time.Second)
			a, err := audit.NewAnchor(actx, nil, audit.AnchorRFC3161, tsa, shape, installID, seq, link,
				time.Now())
			cancel()
			if err == nil {
				err = audit.CheckAnchorTime(a, newest.At)
			}
			if err == nil {
				return a, tsa
			}
			log.Warn("demo: "+shape+" anchor not issued", zap.String("tsa", tsa),
				zap.Int("attempt", attempt), zap.Error(err))
		}
	}
	return nil, ""
}

// saveSeedAnchor stores an anchor the seeder minted, logging rather than failing when it cannot.
func saveSeedAnchor(ctx context.Context, anchors audit.AnchorStore, a *audit.Anchor, tsa string,
	log *zap.Logger) {
	if err := anchors.SaveAnchor(ctx, a); err != nil {
		log.Warn("demo: "+a.Shape+" anchor could not be saved", zap.Error(err))
		return
	}
	log.Info("demo: chain anchored", zap.String("shape", a.Shape), zap.String("tsa", tsa))
}

// seedGovernance seeds the run that shows the policy gate carried all the way through: held by a
// rule, decided on by a second person, and only then executed. The change the gate is still holding
// is seedHeldDestroy's. It is held, so it runs playbook and inv from the web-platform project, as
// the Deploy web template it is attributed to does, pinned to the commit the project held.
//
// Every other seeded run goes straight from submit to execution, so the demo showed the engine and it
// showed the evidence but never the gate between them. A visitor reading that this is the boundary
// every change comes through found the rules listed as configuration and not one run any of them had
// ever stopped, which left the product's central claim as the one thing the demo could not show.
func seedGovernance(ctx context.Context, d Deps, playbook, inv string, ids seededIDs, log *zap.Logger) {
	if d.Approver == nil {
		return
	}
	// The same gate carried all the way through: held by the production rule, released by somebody
	// other than the person who asked for it, then executed. This is the run whose evidence carries a
	// decision and the digest of the exact spec that decision released.
	opts := seedOpts(ctx, d, "template", ids.id(ids.Templates, "Deploy web", "tpl_deploy_web"), "deploy-bot",
		map[string]string{"env": "prod", "ticket": "OPS-512"},
		run.WithRequireApproval(true), run.WithHeldByPolicy("any production run"),
		run.WithProject(ids.id(ids.Projects, webProject, "")))
	r, err := d.Submitter.Submit(ctx, playbook, inv, opts...)
	if err != nil {
		log.Warn("demo: seed approved run: " + err.Error())
		return
	}
	if _, err := d.Approver.Approve(ctx, r.ID,
		outcome.Decider{Name: "admin", Type: "user"}); err != nil {
		log.Warn("demo: approve seeded run: " + err.Error())
		return
	}
	settle(ctx, d, r.ID)
}

// seedHeldDestroy seeds the change the gate is refusing right now, produced the way the product
// produces one. deploy-bot asks for an apply of the decommissioned legacy network, the terraform
// rule's destroy limit sends it through the plan gate, the plan destroys three subnets, and the
// apply the gate proposes waits for a second person. Nothing on it is set by hand, so the rule it
// cites is a rule that holds it, and the plan an approver would read is in the plan run's log. The
// root is drawn from the database project, as a real apply's would be, so the held run names
// infra/legacy-network rather than a temporary directory on this server.
func seedHeldDestroy(ctx context.Context, d Deps, projectID string, log *zap.Logger) {
	plan, err := d.Submitter.Submit(ctx, "", "", seedOpts(ctx, d, "api", "", "deploy-bot",
		map[string]string{"env": "prod", "ticket": "OPS-511"},
		run.WithTool(run.ToolTerraform), run.WithCommand(projectLegacyNetwork),
		run.WithProject(projectID))...)
	if err != nil {
		log.Warn("demo: seed held destroy: " + err.Error())
		return
	}
	// The plan run settles. The apply it proposes is held and never does, so settling the plan is
	// what keeps the next run's window in order.
	settle(ctx, d, plan.ID)
}

// normalizeClaimStamps pulls each seeded run's claimed_at back into its own window. The dispatcher's
// worker claims a run through the store, and the store stamps claimed_at from the real wall clock, not
// the demo's seed clock, so a run whose record sits hours in the past was otherwise marked claimed at
// the seed instant, moments before now. That left the run timeline reading created and ended hours ago
// but claimed just now, a contradiction against the audit trail that a careful reader would catch. Here
// the claim is reseated between the run's creation and its start, where a real claim falls, so the
// timeline reads in order. It runs only for the historical seed: without the seed clock the store's
// claim stamp already matches the rest of the run, so there is nothing to correct.
func normalizeClaimStamps(ctx context.Context, d Deps, log *zap.Logger) {
	if d.Clock == nil || d.Runs == nil {
		return
	}
	tops, err := d.Runs.List(ctx)
	if err != nil {
		return
	}
	// List returns only the top-level runs, so a split's shards and a pipeline's steps, which carry
	// their own claim stamps and show their own timelines, are reached through the parent.
	for _, r := range tops {
		normalizeOneClaim(ctx, d, r, log)
		shards, _ := d.Runs.Shards(ctx, r.ID)
		for _, s := range shards {
			normalizeOneClaim(ctx, d, s, log)
		}
		steps, _ := d.Runs.Steps(ctx, r.ID)
		for _, s := range steps {
			normalizeOneClaim(ctx, d, s, log)
		}
	}
}

// normalizeOneClaim reseats a single run's claim stamp between its creation and its start, where a real
// claim falls, and persists it. A run never claimed, or already claimed in order, is left untouched.
func normalizeOneClaim(ctx context.Context, d Deps, r *run.Run, log *zap.Logger) {
	if r.ClaimedAt == nil {
		return
	}
	target := r.CreatedAt
	if r.StartedAt != nil && r.StartedAt.After(r.CreatedAt) {
		// Sit the claim midway between creation and start, so created, claimed, started reads as
		// three ordered instants rather than collapsing the claim onto the start.
		target = r.CreatedAt.Add(r.StartedAt.Sub(r.CreatedAt) / 2)
	}
	if !r.ClaimedAt.After(target) {
		return
	}
	r.ClaimedAt = &target
	// A failed save leaves the run's claim at the real wall clock while its other stamps sit in the
	// seed window, the exact contradiction this pass removes, so surface it rather than swallow it.
	if err := d.Runs.Save(ctx, r); err != nil && log != nil {
		log.Warn("demo: normalize claim stamp: save failed: " + err.Error())
	}
}

// seedMultiTool runs one Bash, Python, Terraform, and Go job plus a mixed-tool pipeline, so the demo
// shows the engine driving every tool rather than Ansible alone. Bash always runs. Python, Terraform,
// and Go run only when their binary is present, so a missing tool is skipped rather than left as
// an exec-not-found failure. The mixed pipeline provisions with whichever infra tool is available,
// then migrates with Ansible and verifies with Bash, so it is always a real multi-tool graph that
// finishes cleanly on whatever host serves the demo.
//
// The Terraform plan and the pipeline are drawn from the database project, the way a real install
// runs a Terraform root, so each names its root by the project-relative infra/network. Named by a
// path on this server instead, the plan check keyed the Fleet and Drift rows on the materialized
// temporary directory, and the public demo listed a host called /tmp/switchtender-demo-assets-NNN/...
func seedMultiTool(ctx context.Context, d Deps, ids seededIDs, log *zap.Logger) error {
	dbProjectID := ids.id(ids.Projects, dbProject, "")
	// The tools this host cannot run, so the end of seeding can say what the demo will not show
	// rather than leaving three skips in the log for somebody to notice.
	var missing []string
	bash, err := d.Submitter.Submit(ctx, "", "",
		// Attributed to the template whose command this run is executing. It used to be an API run,
		// so the Rotate logs template's History opened on "no runs match your search" while a run
		// of exactly that script sat in the runs list one page away, on a read-only demo where a
		// visitor cannot launch one to fix it.
		seedOpts(ctx, d, "template", ids.id(ids.Templates, "Rotate logs", "tpl_rotate"), "deploy-bot",
			map[string]string{"env": "prod"},
			run.WithTool(run.ToolBash), run.WithCommand(scriptLogRotate))...)
	if err != nil {
		return fmt.Errorf("seed bash run: %w", err)
	}
	settle(ctx, d, bash.ID)

	if have("python3") {
		py, err := d.Submitter.Submit(ctx, "", "",
			seedOpts(ctx, d, "template", ids.id(ids.Templates, "Reconcile inventory", "tpl_reconcile"), "admin", map[string]string{"env": "prod"},
				run.WithTool(run.ToolPython), run.WithCommand(scriptReconcile))...)
		if err != nil {
			return fmt.Errorf("seed python run: %w", err)
		}
		settle(ctx, d, py.ID)
	} else {
		log.Info("demo: python3 not on PATH, skipping the python run")
	}

	if have("terraform") {
		tf, err := d.Submitter.Submit(ctx, "", "",
			seedOpts(ctx, d, "api", "", "deploy-bot", map[string]string{"env": "prod", "team": "network"},
				run.WithTool(run.ToolTerraform), run.WithCommand(projectNetwork), run.WithDryRun(true),
				run.WithProject(dbProjectID))...)
		if err != nil {
			return fmt.Errorf("seed terraform run: %w", err)
		}
		settle(ctx, d, tf.ID)
	} else {
		missing = append(missing, "terraform")
	}

	if have("go") {
		gorun, err := d.Submitter.Submit(ctx, "", "",
			seedOpts(ctx, d, "template", ids.id(ids.Templates, "Fleet capacity report", "tpl_capacity"), "admin", map[string]string{"env": "prod"},
				run.WithTool(run.ToolGo), run.WithCommand(scriptFleetGo))...)
		if err != nil {
			return fmt.Errorf("seed go run: %w", err)
		}
		settle(ctx, d, gorun.ID)
	} else {
		missing = append(missing, "go")
	}

	steps := []run.PipelineStep{
		infraStep(projectNetwork),
		{Name: "migrate", Tool: run.ToolAnsible, Playbook: projectMigrate},
		{Name: "smoke-test", Tool: run.ToolBash, Command: scriptSmoke},
	}
	pipe, err := d.Submitter.SubmitPipeline(ctx, "Provision and migrate", projectInventory, steps,
		seedOpts(ctx, d, "template", ids.id(ids.Templates, "Provision network", "tpl_provision"), "admin",
			map[string]string{"env": "prod", "ticket": "OPS-503"}, run.WithProject(dbProjectID))...)
	if err != nil {
		return fmt.Errorf("seed mixed pipeline: %w", err)
	}
	settle(ctx, d, pipe.ID)

	// A demo that shows three of the five tools this product advertises is a weak first impression,
	// and the three skips that produce it were three separate lines nobody reads. Said once, as a
	// warning, naming what a visitor will not see and how to fix it.
	if len(missing) > 0 {
		it, them := "it", "it"
		if len(missing) > 1 {
			it, them = "them", "them"
		}
		log.Warn("demo: seeded without "+strings.Join(missing, " and ")+
			", so a visitor sees no run for "+util.JoinWords(missing, "or")+
			" even though this product advertises "+it+": install "+them+" on this host and reseed",
			zap.Strings("missing", missing))
	}
	return nil
}

// infraStep returns the mixed pipeline's first step, choosing the best available infrastructure tool.
// Terraform is preferred, then Python, then Bash, so the pipeline mixes tools and runs to completion
// on any host: a Terraform machine gets a genuine plan, a machine without it still shows a distinct
// provisioning tool ahead of the Ansible and Bash steps.
// infraStep is the pipeline's provisioning step. It prefers Terraform and falls back, so a demo on a
// host without it still shows a pipeline rather than failing to seed. The substitution is reported
// by the caller, since a visitor is told this product runs Terraform and would be looking at Bash.
func infraStep(tfDir string) run.PipelineStep {
	switch {
	case have("terraform"):
		return run.PipelineStep{Name: "provision", Tool: run.ToolTerraform, Command: tfDir, DryRun: true}
	case have("python3"):
		return run.PipelineStep{Name: "provision", Tool: run.ToolPython, Command: scriptProvisionPy}
	default:
		return run.PipelineStep{Name: "provision", Tool: run.ToolBash, Command: scriptProvisionSh}
	}
}

// have reports whether the named executable resolves on PATH, so the seeder can skip a tool run when
// its binary is absent instead of leaving a broken-looking failed run in the demo.
func have(tool string) bool {
	_, err := exec.LookPath(tool)
	return err == nil
}

// failVars returns the submit options that make the run fail on one host, or none for a clean run.
func failVars(host string) []run.SubmitOption {
	if host == "" {
		return nil
	}
	return []run.SubmitOption{run.WithExtraVars(map[string]any{"fail_host": host})}
}

// seedOpts adds the provenance and labels a real deployment records, so the demo shows the origin
// column, the actor, and label filtering with believable data rather than blanks.
func seedOpts(ctx context.Context, d Deps, source, sourceID, actor string, labels map[string]string,
	extra ...run.SubmitOption) []run.SubmitOption {
	opts := []run.SubmitOption{
		run.WithSource(source, sourceID),
		run.WithActor(actor),
		run.WithLabels(labels),
	}
	// Every seeded run gets the creation entry an API-created run gets, and carries its receipt, so
	// the receipt button works on the demo. Without it every run answered "no creation receipt, so
	// its start cannot be placed on the chain", which is the flagship feature failing on the one
	// install strangers try first.
	if d.Audit != nil {
		entry := &audit.Entry{
			ID: audit.NewID(), At: seedTime(d), Actor: actor, Method: "POST", Path: "/v1/runs",
		}
		if err := d.Audit.Append(ctx, entry); err == nil {
			opts = append(opts, run.WithAuditReceiptOf(audit.Receipt(entry)))
		}
	}
	return append(opts, extra...)
}

// seedTime reads the seed clock when one is set, so a creation entry lands just before the run it
// creates, and the wall clock otherwise.
func seedTime(d Deps) time.Time {
	if d.Clock != nil {
		return d.Clock.Now()
	}
	return time.Now()
}

// settle waits for a seeded run to finish, then for its outcome to reach the chain, and only then
// steps the demo clock forward for the next run. Waiting for the outcome entry before stepping is what
// keeps the entry's time in the same window as the run's record: the outcome is committed just after
// the terminal save, so a clock stepped the instant the run went terminal would stamp the entry in the
// next run's window and break the reconciliation the historical seeding exists to show. It is a no-op
// step when no clock or chain is configured, so the seed still runs against a bare Deps.
func settle(ctx context.Context, d Deps, id string) {
	waitTerminal(ctx, d.Runs, id)
	if d.Audit != nil {
		waitOutcomeCommitted(ctx, d.Audit, id)
	}
	if d.Clock != nil {
		d.Clock.advance(seedRunGap)
	}
}

// waitTerminal polls until the run reaches a terminal state or a timeout elapses.
func waitTerminal(ctx context.Context, store run.Store, id string) {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		r, err := store.Get(ctx, id)
		if err == nil && r.Status.Terminal() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// waitOutcomeCommitted polls the newest chain entries until the run's outcome lands or a short deadline
// passes. The outcome is committed just after the terminal save, so it is among the newest entries. A
// child of a split or pipeline rolls its outcome into its parent and commits none, so the bounded wait
// keeps a run that never commits its own entry from stalling the seed.
func waitOutcomeCommitted(ctx context.Context, audits audit.Store, id string) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		recent, err := audits.List(ctx, 64)
		if err == nil {
			for _, e := range recent {
				if e.Method == audit.MethodRun && strings.Contains(e.Path, id) {
					return
				}
			}
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// AssetsDir returns the directory this process writes the demo's assets to.
func AssetsDir() string {
	return filepath.Join(os.TempDir(), "switchtender-demo-assets-"+strconv.Itoa(os.Getpid()))
}

// materialize writes the embedded assets to a temp directory, recreating their tree, and returns its
// path. The tree carries the Ansible playbook and inventory plus the Terraform working directory.
// The path is the same on every call within a process and different in any other process.
func materialize() (string, error) {
	// A named directory rather than a random one: the path lands in run records, where
	// switchtender-demo-assets reads as intentional and a scratch dir reads as debris. The process
	// id keeps that name and still gives each process its own tree.
	//
	// One shared name was a collision. Every materialization starts by removing the directory whole,
	// so a second seeder, or a second test binary, deleted and rewrote the tree the first was reading
	// from mid-walk. It surfaced as a missing file, a half-written git object, or a directory that
	// would not unlink, never as anything naming the real cause.
	//
	// The cost is one small tree per process rather than one per machine. The demo command removes
	// its own tree when it stops, and a tree whose process was killed outright stays where the
	// operating system cleans its temp directory. Pruning the others is not worth the risk: the
	// process that owns a tree keeps using it for as long as it serves the demo, so anything old
	// enough to look abandoned may still be in use.
	dir := AssetsDir()
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	err := fs.WalkDir(assets, "assets", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel("assets", path)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, err := assets.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		return "", err
	}
	// The host state is written before the repositories are committed, so the drift check, which
	// runs from a checkout of the web project, finds it beside the desired configuration.
	if err := writeFleetState(dir); err != nil {
		return "", err
	}
	if err := initDemoRepos(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// fleetConfigAssets is where the embedded desired and previous configuration live, inside the web
// project the drift check runs from.
const fleetConfigAssets = "assets/repos/" + webProject + "/config/"

// fleetDir returns the materialized web project, which holds the drift check, the desired
// configuration under config/desired, and each host's current configuration under state/.
func fleetDir(dir string) string {
	return filepath.Join(dir, "repos", webProject)
}

// fleetHost is one demo host's configuration state on disk.
type fleetHost struct {
	// Name is the hostname the demo inventory declares.
	Name string
	// Stale names the configuration files the host is still running from the previous release.
	// Empty means the host matches the desired configuration in every file the check compares.
	Stale []string
}

// fleetHosts is the demo estate, host for host with assets/inv.ini, and which of each host's
// configuration files have fallen behind the release the platform is meant to be running.
//
// The drift check compares what is written here against config/desired, so what the drift
// page reports is a real difference between two files. Giving every host the same answer, which is
// what a check that touches a file on every host does, makes the feature look like it does nothing:
// the reader cannot tell drift from noise when no host is ever in sync. The spread here is the one
// the run history tells elsewhere. The database primary and the edge host are the ones that fall
// behind, and edge01, which is also the host the last seeded run fails on, is a whole release back.
var fleetHosts = []fleetHost{
	{Name: "web01"},
	{Name: "web02", Stale: []string{"app.conf"}},
	{Name: "web03"},
	{Name: "db01", Stale: []string{"app.conf", "packages.pin"}},
	{Name: "db02", Stale: []string{"packages.pin"}},
	{Name: "edge01", Stale: []string{"app.conf", "worker.service", "packages.pin"}},
}

// fleetConfigFiles are the configuration files the drift check compares on every host, in the order
// the check reads them.
var fleetConfigFiles = []string{"app.conf", "worker.service", "packages.pin"}

// writeFleetState writes each demo host's current configuration under state/ in the web project,
// taking the desired file for a host that is in sync and the previous release's file for one that
// has drifted. The drift check runs against this tree, so it finds a difference on the hosts that
// carry one and none on the hosts that do not.
func writeFleetState(dir string) error {
	for _, h := range fleetHosts {
		hostDir := filepath.Join(fleetDir(dir), "state", h.Name)
		if err := os.MkdirAll(hostDir, 0o750); err != nil {
			return fmt.Errorf("demo state for %s: %w", h.Name, err)
		}
		for _, name := range fleetConfigFiles {
			source := fleetConfigAssets + "desired/" + name
			if slices.Contains(h.Stale, name) {
				source = fleetConfigAssets + "previous/" + name
			}
			body, err := assets.ReadFile(source)
			if err != nil {
				return fmt.Errorf("demo state for %s: %w", h.Name, err)
			}
			if err := os.WriteFile(filepath.Join(hostDir, name), body, 0o600); err != nil {
				return fmt.Errorf("demo state for %s: %w", h.Name, err)
			}
		}
	}
	return nil
}

// initDemoRepos turns each materialized repos/ subtree into a real git repository with one commit
// on main. The seeded projects name these working copies as their remotes, and every run the demo
// holds is drawn from one of them and pinned to that commit, since a held run must come from a
// project. They sync in process, so the demo needs no git binary.
func initDemoRepos(dir string) error {
	entries, err := os.ReadDir(filepath.Join(dir, "repos"))
	if err != nil {
		return fmt.Errorf("read demo repos: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, "repos", entry.Name())
		repo, err := git.PlainInitWithOptions(path, &git.PlainInitOptions{
			InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
		})
		if err != nil {
			return fmt.Errorf("init demo repo %s: %w", entry.Name(), err)
		}
		wt, err := repo.Worktree()
		if err != nil {
			return fmt.Errorf("init demo repo %s: %w", entry.Name(), err)
		}
		if err := wt.AddGlob("."); err != nil {
			return fmt.Errorf("init demo repo %s: %w", entry.Name(), err)
		}
		if _, err := wt.Commit("Seed the demo repository", &git.CommitOptions{
			Author: &object.Signature{
				Name: "SwitchTender Demo", Email: "demo@switchtender.invalid", When: time.Now(),
			},
		}); err != nil {
			return fmt.Errorf("init demo repo %s: %w", entry.Name(), err)
		}
	}
	return nil
}

// seededIDs carries the identifiers seedConfig minted, keyed by the object's name, so the runs
// seeded afterward can record the template or schedule that really fired them.
//
// Runs used to record hand-written strings like "tpl_deploy_web" while the template beside them
// held a generated id. Nothing compared the two until the Templates page grew a History button,
// which searches runs by the template's real id and so found nothing, on every row, while its
// tooltip promised "See every run this template has produced".
type seededIDs struct {
	// Templates maps a template's name to the id it was stored under.
	Templates map[string]string
	// Schedules maps a schedule's name to the id it was stored under.
	Schedules map[string]string
	// Projects maps a project's name to the id it was stored under.
	Projects map[string]string
}

// id returns the stored identifier for name, or the fallback when nothing by that name was seeded,
// so a store that refused one object does not leave a run with an empty origin.
func (s seededIDs) id(m map[string]string, name, fallback string) string {
	if got, ok := m[name]; ok && got != "" {
		return got
	}
	return fallback
}

// linkScheduleLastRuns points each schedule at the newest run it fired.
//
// Schedules are stored before the runs exist, so nothing could set the link at seeding time and the
// Last run column was an empty cell on every row, on a page whose whole subject is cadence. It read
// as a field the product does not keep, while the runs list a click away showed three runs naming
// the Nightly audit cadence that fired them.
func linkScheduleLastRuns(ctx context.Context, d Deps, log *zap.Logger) {
	if d.Schedules == nil || d.Runs == nil {
		return
	}
	schedules, err := d.Schedules.List(ctx)
	if err != nil {
		log.Warn("demo: link schedule last runs: " + err.Error())
		return
	}
	for _, sc := range schedules {
		runs, err := d.Runs.ListPage(ctx, run.ListFilter{Source: "schedule", SourceID: sc.ID}, 1, 0)
		if err != nil {
			log.Warn("demo: link schedule last run: " + err.Error())
			continue
		}
		if len(runs) == 0 {
			continue
		}
		newest := runs[0]
		at := newest.CreatedAt
		sc.LastRunID = newest.ID
		sc.LastRunAt = &at
		if err := d.Schedules.Save(ctx, sc); err != nil {
			log.Warn("demo: save schedule last run: " + err.Error())
		}
	}
}

// seedConfig stores browsable sample projects, inventories, credentials, and templates. The templates
// cover the main tools the engine drives, so the Templates list shows Ansible, Bash, Terraform, Python,
// and Go presets even on a host that lacks a given tool's binary. It is best effort: a store error is
// logged and skipped so the runs still seed.
func seedConfig(ctx context.Context, d Deps, log *zap.Logger) seededIDs {
	ids := seededIDs{Templates: map[string]string{}, Schedules: map[string]string{},
		Projects: map[string]string{}}
	now := time.Now()
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	// made dates a configuration object before the nightly history and the run window, so nothing
	// seeded predates the record it names: a schedule created three days ago does not fire two
	// weeks of audits, and a template does not have a history older than itself.
	made := func(h int) time.Time { return ago(h + seedHistoryBackshiftHours) }

	// The remotes are the working copies materialize commits on this server, and the projects page
	// shows them as they are. They used to name a git host on example.com that nothing served, which
	// was harmless while nothing seeded cloned a project. Every run the demo holds now comes from one
	// of these and is pinned to the commit its sync read, so a remote that never served that commit
	// would put a source in the evidence that the code never came from. A git folder on the server is
	// a project like any other, which is how a migrating team's playbooks on disk become one.
	projects := []*project.Project{
		{ID: project.NewID(), Name: webProject, RepoURL: demoRepoURL(d, webProject),
			Branch: "main", CreatedAt: made(72)},
		{ID: project.NewID(), Name: dbProject, RepoURL: demoRepoURL(d, dbProject),
			Branch: "main", CreatedAt: made(48)},
	}
	for _, p := range projects {
		if err := d.Projects.Save(ctx, p); err != nil {
			log.Warn("demo: seed project: " + err.Error())
			continue
		}
		ids.Projects[p.Name] = p.ID
	}

	// One static inventory, and it is the estate every seeded run, fact, drift row, and fleet entry
	// belongs to. A second inventory named staging used to sit beside it holding one host, stage01,
	// that no seeded run targeted and no declared fact described. It listed on the inventories page
	// and appeared nowhere else, so a visitor who followed it reached a host with no facts, no drift
	// row, no fleet health, and no history. Backing it properly means seeding a second estate that
	// shows nothing this one does not, and splitting the fleet memory the demo is built around across
	// two of them, so the row was removed rather than filled out.
	invContent, _ := assets.ReadFile("assets/inv.ini")
	inventories := []*inventory.Inventory{
		{ID: inventory.NewID(), Name: "production", Content: string(invContent), CreatedAt: made(72)},
	}
	for _, inv := range inventories {
		if err := d.Inventories.Save(ctx, inv); err != nil {
			log.Warn("demo: seed inventory: " + err.Error())
		}
	}

	// A dynamic source paired with the inventory it maintains, so the Sources page shows a real
	// relationship rather than an empty list. The script is never executed by seeding; it stands
	// as the configuration a refresh would run.
	if d.InvSources != nil {
		// The content is what a refresh would have written. An empty group read as a source that
		// syncs and finds nothing, which on the one page selling dynamic inventory is the feature
		// looking broken rather than seeded thin.
		//
		// It names hosts the demo already fills, so every row clicks through to a host page with
		// facts and a drift row behind it. Inventing cloud-shaped names instead would have put
		// four hosts on the page whose own pages open empty, which is the dead end this seed is
		// supposed to avoid, and the fleet test refuses it for that reason.
		dynamic := &inventory.Inventory{
			ID: inventory.NewID(), Name: "cloud-discovered",
			Content: "# Refreshed from the cloud-hosts source.\n" +
				"[web]\nweb01\nweb02\nweb03\n\n[edge]\nedge01\n",
			CreatedAt: made(20),
		}
		if err := d.Inventories.Save(ctx, dynamic); err != nil {
			log.Warn("demo: seed dynamic inventory: " + err.Error())
		} else {
			synced := ago(1)
			src := &invsource.Source{
				ID: invsource.NewID(), Name: "cloud-hosts",
				Source: "inventory/aws_ec2.yml", InventoryID: dynamic.ID,
				UpdateOnLaunch: true, SyncIntervalSeconds: 3600,
				SyncedAt: &synced, CreatedAt: made(20),
			}
			if err := d.InvSources.Save(ctx, src); err != nil {
				log.Warn("demo: seed inventory source: " + err.Error())
			}
		}
	}

	// A change history, so the audit page shows a real hash chain the Verify button can check.
	// Each append links to the one before it exactly as a live mutation would.
	if d.Audit != nil {
		history := []struct {
			actor, method, path string
			hoursAgo            int
		}{
			{"admin", "POST", "/v1/projects", 72},
			{"admin", "POST", "/v1/inventories", 72},
			{"admin", "POST", "/v1/credentials", 72},
			{"admin", "POST", "/v1/templates", 72},
			{"deploy-bot", "PUT", "/v1/templates/tpl_deploy_web", 50},
			{"admin", "POST", "/v1/inventory-sources", 20},
			{"deploy-bot", "POST", "/v1/pipelines", 6},
			{"deploy-bot", "POST", "/v1/policies", 5},
			{"deploy-bot", "POST", "/v1/schedules", 4},
			{"deploy-bot", "POST", "/v1/runs", 3},
			{"admin", "POST", "/v1/runs/run_split_demo/approve", 3},
			{"admin", "DELETE", "/v1/templates/tpl_retired", 2},
			{"deploy-bot", "POST", "/v1/runs", 1},
		}
		for _, h := range history {
			entry := &audit.Entry{
				ID: audit.NewID(), At: ago(h.hoursAgo + seedHistoryBackshiftHours),
				Actor: h.actor, Method: h.method, Path: h.path,
			}
			if err := d.Audit.Append(ctx, entry); err != nil {
				log.Warn("demo: seed audit entry: " + err.Error())
				break
			}
		}
	}

	// Each carries placeholder sealed material: the doctor flags a credential with no secret, and
	// a demo full of warnings reads as misconfigured. The instance is read-only and nothing here
	// ever launches, so a placeholder is never decrypted or injected.
	//
	// Two are referenced by templates below. Referencing none left the credentials page showing an
	// em dash under Used by on every row, which reads as a column that does not work rather than
	// as the delete guard it feeds: the server computes that field with the same reading that
	// refuses to delete a credential something still depends on.
	//
	// No two share a creation time. The list is ordered oldest first and ties break on the
	// identifier, which every seed mints afresh, so a shared timestamp would make the page reorder
	// between reseeds on a product whose pitch is that its records reproduce.
	creds := []*credential.Credential{
		{ID: credential.NewID(), Name: "prod-ssh", Kind: credential.KindSSHKey, Secret: "demo-placeholder", CreatedAt: made(72)},
		{ID: credential.NewID(), Name: "ansible-vault", Kind: credential.KindVaultPassword, VaultID: "prod", Secret: "demo-placeholder", CreatedAt: made(60)},
		{ID: credential.NewID(), Name: "dockerhub", Kind: credential.KindRegistry,
			Settings: map[string]string{credential.SettingRegistryHost: "docker.io"},
			Secret:   "demo-placeholder", CreatedAt: made(48)},
		{ID: credential.NewID(), Name: "openstack-prod", Kind: credential.KindOpenStack, Secret: "demo-placeholder", CreatedAt: made(36)},
	}
	for _, c := range creds {
		if err := d.Credentials.Save(ctx, c); err != nil {
			log.Warn("demo: seed credential: " + err.Error())
		}
	}

	templates := []*template.Template{
		{ID: template.NewID(), Name: "Deploy web", ProjectID: projects[0].ID, Playbook: "site.yml", InventoryID: inventories[0].ID, Shards: 3, CredentialIDs: []string{creds[0].ID}, CreatedAt: made(72)},
		{ID: template.NewID(), Name: "Migrate database", ProjectID: projects[1].ID, Playbook: "migrate.yml", InventoryID: inventories[0].ID, CredentialIDs: []string{creds[1].ID}, CreatedAt: made(48)},
		{ID: template.NewID(), Name: "Nightly audit", ProjectID: projects[0].ID, Playbook: "audit.yml", InventoryID: inventories[0].ID, CreatedAt: made(24)},
		{ID: template.NewID(), Name: "Rotate logs", ProjectID: projects[0].ID, Tool: run.ToolBash, Command: scriptLogRotate, CreatedAt: made(36)},
		{ID: template.NewID(), Name: "Provision network", ProjectID: projects[1].ID, Tool: run.ToolTerraform, Command: "infra/network", DryRun: true, CreatedAt: made(30)},
		{ID: template.NewID(), Name: "Reconcile inventory", ProjectID: projects[0].ID, Tool: run.ToolPython, Command: scriptReconcile, CreatedAt: made(18)},
		{ID: template.NewID(), Name: "Fleet capacity report", ProjectID: projects[0].ID, Tool: run.ToolGo, Command: scriptFleetGo, CreatedAt: made(12)},
		{ID: template.NewID(), Name: "Post-deploy smoke checks", ProjectID: projects[0].ID, Tool: run.ToolBash, Command: scriptSmoke, CreatedAt: made(6)},
	}
	for _, t := range templates {
		if err := d.Templates.Save(ctx, t); err != nil {
			log.Warn("demo: seed template: " + err.Error())
			continue
		}
		ids.Templates[t.Name] = t.ID
	}

	// Cron entries against the seeded templates, so the schedules page shows real cadences and
	// the plain-language reading of each expression. The schedule store is its own optional
	// dependency: an install wired with schedules but no policy store still fills this page,
	// because an empty schedules page for a reason that has nothing to do with schedules reads as
	// the scheduler being broken.
	if d.Schedules != nil && len(templates) >= 3 {
		schedules := []*schedule.Schedule{
			{
				ID: schedule.NewID(), Name: "Nightly audit", Cron: "0 2 * * *",
				Timezone: seedScheduleZone, TemplateID: templates[2].ID, Enabled: true,
				CreatedAt: made(70),
			},
			{
				ID: schedule.NewID(), Name: "Weekday deploy window", Cron: "30 9 * * 1-5",
				Timezone: seedScheduleZone, TemplateID: templates[0].ID, Enabled: true,
				CreatedAt: made(46),
			},
			{
				ID: schedule.NewID(), Name: "Hourly drift check", Cron: "0 * * * *",
				Timezone: seedScheduleZone, TemplateID: templates[1].ID, Enabled: false,
				CreatedAt: made(20),
			},
		}
		for _, sc := range schedules {
			// The next run is the actual next fire of the schedule from now, read in the schedule's
			// own zone, so the time on the page matches the cadence beside it. Seeding it as a fixed
			// offset showed "daily at 2am" firing next at 3:18, which on an audit-and-scheduling
			// product reads as the schedule being wrong; computing it without the zone reintroduces
			// the same mismatch wherever the demo server does not sit in the zone on the page.
			if sc.Enabled {
				if at, err := sc.NextFire(now); err == nil {
					sc.NextRunAt = &at
				}
			}
			if err := d.Schedules.Save(ctx, sc); err != nil {
				log.Warn("demo: seed schedule: " + err.Error())
				continue
			}
			ids.Schedules[sc.Name] = sc.ID
		}
	}

	if d.Policies != nil {
		// Every seeded rule is one a Community build evaluates, because the demo runs the public
		// release. A distinct-approver rule is Team, and the Community gate held the destroy under
		// it with "this build cannot evaluate it" on the flagship page, which read as a broken
		// product. The destroy limit is free, so the rule still holds what the plan destroys.
		// It holds on what the plan destroys rather than on the word "destroy" in a command line,
		// which misses the spelling a destroy usually reaches production as, an apply replaying a
		// plan file, and teaches that governing this product means keeping a list of dangerous
		// words current.
		//
		// It carries no reversibility floor. A terraform apply is graded before its plan exists,
		// and it grades costly, so a floor of irreversible would fail every apply before the
		// destroy limit was weighed and the rule could never hold one.
		tfDestroy := policy.NewPolicy("terraform destroys need approval")
		tfDestroy.Tool, tfDestroy.ExcludeDryRun, tfDestroy.CreatedAt = run.ToolTerraform, true, made(40)
		// Zero holds a plan that would destroy anything at all. The default disables the check,
		// which is safe for availability and not for change control, and leaving it disabled on
		// the one policy demonstrating change control said the opposite of what was intended.
		tfDestroy.MaxDestroy = 0
		anyProd := policy.NewPolicy("any production run")
		anyProd.InventoryID, anyProd.CreatedAt = inventories[0].ID, made(22)

		policies := []*policy.Policy{tfDestroy, anyProd}
		for _, p := range policies {
			if err := d.Policies.Save(ctx, p); err != nil {
				log.Warn("demo: seed policy: " + err.Error())
			}
		}
	}

	if d.Users != nil {
		// Each account carries the name and address a real one does. Seeding only usernames left
		// the Name and Contact columns showing an em dash on every row, so two columns of the
		// access page read as fields the product does not keep. The service account has no
		// person's name on purpose: that is what an operator token looks like, and the contrast
		// with the two humans is the point of the column.
		accounts := []struct {
			Name     string
			FullName string
			Email    string
			Title    string
			Role     user.Role
		}{
			{"admin", "Dana Okonkwo", "dana@example.com", "Platform lead", user.RoleAdmin},
			{"deploy-bot", "", "platform@example.com", "Deployment service account", user.RoleOperator},
			{"auditor", "Priya Raman", "priya@example.com", "Compliance", user.RoleViewer},
			// The account the remediation agent's token is bound to and acts for. An agent token is
			// capped at operator whatever its account holds, so the account is an operator too.
			{agentAccount, "", "ops-lead@example.com", "Operations lead", user.RoleOperator},
		}
		// Backdated like every other seeded object. Left at the wall clock all three accounts read
		// the same "15m ago", tracking container uptime, on an install whose runs, templates,
		// schedules, credentials and chain are staggered across three days. A column identical on
		// every row and contradicting the rest of the timeline reads as a field nothing keeps.
		for i, a := range accounts {
			u, err := user.New(a.Name, "demo-password", a.Role)
			if err != nil {
				log.Warn("demo: build user: " + err.Error())
				continue
			}
			u.FullName = a.FullName
			u.Email = a.Email
			u.Title = a.Title
			u.CreatedAt = made(80 - i*6)
			if err := d.Users.Save(ctx, u); err != nil {
				log.Warn("demo: seed user: " + err.Error())
			}
		}
	}
	return ids
}

// demoRepoURL returns the remote of the seeded project name: a file URL naming its working copy in
// d.Repos, or in the folder materialize writes when d names none.
func demoRepoURL(d Deps, name string) string {
	repos := d.Repos
	if repos == "" {
		repos = filepath.Join(AssetsDir(), "repos")
	}
	return "file://" + filepath.ToSlash(filepath.Join(repos, name))
}

// scriptLogRotate is the Bash job for the standalone bash run and the Rotate logs template. It runs
// cleanly under set -e on any host, printing lifelike operations output.
const scriptLogRotate = `# Rotate and archive application logs on every web host
set -euo pipefail
echo "Rotating application logs on $(hostname)"
for svc in web api worker scheduler; do
  echo "  archived and truncated ${svc}.log"
done
echo "Disk after rotation:"
df -h / | tail -1
echo "Log rotation complete"
`

// scriptSmoke is the Bash step that verifies the mixed pipeline after the Ansible configure step.
const scriptSmoke = `# Smoke test the deployed release before traffic is shifted
set -euo pipefail
echo "Running post-deploy smoke checks"
for ep in / /healthz /metrics; do
  echo "  GET ${ep} -> 200 OK"
done
echo "All endpoints healthy"
`

// scriptReconcile is the Python job for the standalone python run and the Reconcile inventory
// template. It reports inventory drift as JSON and exits zero.
const scriptReconcile = `# Reconcile the inventory against the hosts that actually answered
import json

want = {"web01", "web02", "web03", "db01", "db02", "edge01"}
present = {"web01", "web02", "web03", "db01", "edge01"}
missing = sorted(want - present)
report = {"expected": len(want), "present": len(present), "missing": missing}
print("Inventory reconciliation")
print(json.dumps(report, indent=2))
if missing:
    print(f"Drift detected: {', '.join(missing)} not reporting")
`

// scriptFleetGo is the Go job for the standalone go run and the Fleet capacity report template. It
// summarizes host capacity as JSON and exits zero, using only the standard library so it runs offline.
const scriptFleetGo = `// Report spare capacity per host from the fleet summary
package main

import (
	"encoding/json"
	"fmt"
)

type host struct {
	Name string ` + "`json:\"name\"`" + `
	CPU  int    ` + "`json:\"cpu_pct\"`" + `
	Mem  int    ` + "`json:\"mem_pct\"`" + `
}

func main() {
	hosts := []host{{"web01", 34, 51}, {"web02", 41, 48}, {"db01", 72, 80}}
	fmt.Println("Fleet capacity report")
	hot := 0
	for _, h := range hosts {
		status := "ok"
		if h.CPU > 70 || h.Mem > 75 {
			status = "hot"
			hot++
		}
		fmt.Printf("  %-6s cpu %3d%%  mem %3d%%  %s\n", h.Name, h.CPU, h.Mem, status)
	}
	summary, _ := json.Marshal(map[string]int{"hosts": len(hosts), "hot": hot})
	fmt.Println(string(summary))
	noun := "hosts"
	if hot == 1 {
		noun = "host"
	}
	fmt.Printf("%d %s above threshold\n", hot, noun)
}
`

// scriptProvisionPy is the mixed pipeline's provisioning step when Terraform is absent but Python is
// present, so the pipeline still leads with a distinct infrastructure tool.
const scriptProvisionPy = `# Provision the network plan and write it out for the next step
import json

plan = {
    "network": "10.0.0.0/16",
    "subnets": ["10.0.1.0/24", "10.0.2.0/24"],
    "web_hosts": ["web01", "web02", "web03"],
}
print("Planning infrastructure")
print(json.dumps(plan, indent=2))
print(f"Would create {len(plan['subnets'])} subnets for {len(plan['web_hosts'])} hosts")
`

// scriptProvisionSh is the mixed pipeline's provisioning step when neither Terraform nor Python is
// present, keeping the pipeline runnable on a bare host.
const scriptProvisionSh = `# Provision the host and hand its address to the next step
set -euo pipefail
echo "Planning infrastructure"
echo "  network: 10.0.0.0/16"
echo "  subnets: 10.0.1.0/24, 10.0.2.0/24"
echo "Provision plan ready"
`

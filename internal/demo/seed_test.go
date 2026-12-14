package demo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/credential"
	"github.com/kordloom/switchtender/internal/dispatch"
	"github.com/kordloom/switchtender/internal/inventory"
	"github.com/kordloom/switchtender/internal/invsource"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/plantest"
	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/schedule"
	"github.com/kordloom/switchtender/internal/template"
	"github.com/kordloom/switchtender/internal/user"
)

// seedStores holds one memory store per dependency the seeder writes through, so a test can build a
// full Deps and then read back everything that was seeded.
type seedStores struct {
	// Runs holds the seeded runs.
	Runs run.Store
	// Projects holds the seeded git projects.
	Projects project.Store
	// Inventories holds the seeded inventories.
	Inventories inventory.Store
	// Templates holds the seeded job templates.
	Templates template.Store
	// Credentials holds the seeded credentials.
	Credentials credential.Store
	// Policies holds the seeded approval rules.
	Policies policy.Store
	// Users holds the seeded accounts.
	Users user.Store
	// InvSources holds the seeded dynamic inventory sources.
	InvSources invsource.Store
	// Schedules holds the seeded cron entries.
	Schedules schedule.Store
	// Audit holds the seeded change history.
	Audit audit.Store
}

// newSeedStores returns a full set of empty memory stores.
func newSeedStores() *seedStores {
	return &seedStores{
		Runs:        run.NewMemStore(),
		Projects:    project.NewMemStore(),
		Inventories: inventory.NewMemStore(),
		Templates:   template.NewMemStore(),
		Credentials: credential.NewMemStore(),
		Policies:    policy.NewMemStore(),
		Users:       user.NewMemStore(),
		InvSources:  invsource.NewMemStore(),
		Schedules:   schedule.NewMemStore(),
		Audit:       audit.NewMemStore(),
	}
}

// deps builds a Deps from the stores, with no submitter or clock attached.
func (s *seedStores) deps() Deps {
	return Deps{
		Runs: s.Runs, Projects: s.Projects, Inventories: s.Inventories,
		Templates: s.Templates, Credentials: s.Credentials, Policies: s.Policies,
		Users: s.Users, InvSources: s.InvSources, Schedules: s.Schedules, Audit: s.Audit,
	}
}

// terminalSubmitter accepts every run shape the seeder produces, stores the run in a terminal state,
// and commits the outcome entry the seeder waits for. It stands in for the dispatcher so a whole
// seed runs without ansible, terraform, or any process execution.
type terminalSubmitter struct {
	// runs holds every run the seeder submitted.
	runs run.Store
	// audits receives the outcome entry each finished run commits.
	audits audit.Store
	// clock stamps the run the way the dispatcher's clock would.
	clock *SeedClock
}

// submit records one run in a terminal state and commits its outcome to the chain.
func (f *terminalSubmitter) submit(ctx context.Context, r *run.Run, opts ...run.SubmitOption) (*run.Run, error) {
	for _, o := range opts {
		o(r)
	}
	now := time.Now()
	if f.clock != nil {
		now = f.clock.Now()
	}
	r.CreatedAt = now
	// A held run never executes, so it keeps the status the policy options gave it and records no
	// start or end, exactly as the dispatcher would leave it.
	if r.Status != run.StatusPendingApproval {
		started := now
		ended := now
		r.StartedAt = &started
		r.EndedAt = &ended
		r.Status = run.StatusSucceeded
	}
	if err := f.runs.Save(ctx, r); err != nil {
		return nil, err
	}
	if f.audits != nil && r.Status.Terminal() {
		_ = f.audits.Append(ctx, &audit.Entry{
			ID: audit.NewID(), At: now, Actor: r.Actor,
			Method: audit.MethodRun, Path: "/v1/runs/" + r.ID,
		})
	}
	return r, nil
}

// Submit records a single run.
func (f *terminalSubmitter) Submit(ctx context.Context, playbook, inv string,
	opts ...run.SubmitOption) (*run.Run, error) {
	return f.submit(ctx, &run.Run{
		ID: run.NewID(), Playbook: playbook, Inventory: inv, Status: run.StatusPending,
	}, opts...)
}

// SubmitSplit records a sharded run as one parent.
func (f *terminalSubmitter) SubmitSplit(ctx context.Context, playbook, inv string, shards int,
	opts ...run.SubmitOption) (*run.Run, error) {
	return f.submit(ctx, &run.Run{
		ID: run.NewID(), Playbook: playbook, Inventory: inv,
		Kind: run.KindSplit, Status: run.StatusPending,
	}, opts...)
}

// SubmitPipeline records an ordered set of steps as one parent.
func (f *terminalSubmitter) SubmitPipeline(ctx context.Context, name, inv string,
	steps []run.PipelineStep, opts ...run.SubmitOption) (*run.Run, error) {
	return f.submit(ctx, &run.Run{
		ID: run.NewID(), Playbook: name, Inventory: inv, Steps: steps,
		Kind: run.KindPipeline, Status: run.StatusPending,
	}, opts...)
}

// releasingApprover releases a held run the way the dispatcher does, refusing a decision by the
// account that asked for the run.
type releasingApprover struct {
	// runs holds the run being decided on.
	runs run.Store
}

// Approve releases a held run and records that it then executed.
func (a *releasingApprover) Approve(ctx context.Context, id string, by outcome.Decider) (*run.Run, error) {
	r, err := a.runs.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.RequireDistinctApprover && by.Name == r.Actor {
		return nil, fmt.Errorf("%q asked for this run and cannot release it", by.Name)
	}
	r.Status = run.StatusSucceeded
	return r, a.runs.Save(ctx, r)
}

// treeDigest returns a stable fingerprint of every file under dir, skipping git metadata, so two
// materializations can be compared byte for byte.
func treeDigest(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		out[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

// TestMaterializeIsDeterministicAndSelfCleaning pins that writing the demo assets out twice produces
// exactly the same tree.
//
// The seeder writes to one fixed path rather than a random one, because the path lands in the run
// records a visitor reads. That makes leftovers from an earlier seed a real hazard: a file removed
// from the embedded assets, or edited, would otherwise survive on disk and the demo would run
// something no longer in the binary. Reseeding has to reproduce the tree exactly and drop anything
// that is not part of it.
func TestMaterializeIsDeterministicAndSelfCleaning(t *testing.T) {
	// Not parallel: materialize writes to one fixed path under the system temp directory.
	first, err := materialize()
	if err != nil {
		t.Fatalf("materialize() error = %v", err)
	}
	before := treeDigest(t, first)
	if len(before) == 0 {
		t.Fatal("materialize() wrote no files")
	}

	// The assets a seed actually runs must all be there.
	for _, want := range []string{
		"inv.ini", "terraform/main.tf",
		"repos/web-platform/site.yml", "repos/web-platform/audit.yml",
		"repos/web-platform/facts.yml", "repos/web-platform/drift.yml",
		"repos/web-platform/inv.ini", "repos/database-ops/migrate.yml",
		"repos/database-ops/inv.ini", "repos/database-ops/infra/network/main.tf",
		"repos/database-ops/infra/legacy-network/main.tf",
		// The drift check compares these two trees, so a materialization missing either reports
		// every host as drifted or fails outright.
		"repos/web-platform/config/desired/app.conf", "repos/web-platform/config/previous/app.conf",
		"repos/web-platform/state/web01/app.conf", "repos/web-platform/state/edge01/packages.pin",
	} {
		if _, ok := before[want]; !ok {
			t.Errorf("materialize() did not write %s", want)
		}
	}

	// Debris from a previous seed, which the next materialization must remove.
	stale := filepath.Join(first, "left-behind.yml")
	if err := os.WriteFile(stale, []byte("stale\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	second, err := materialize()
	if err != nil {
		t.Fatalf("materialize() second call error = %v", err)
	}
	if second != first {
		t.Errorf("materialize() returned %q then %q, want the same fixed path", first, second)
	}
	after := treeDigest(t, second)
	if diff := cmp.Diff(before, after, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("the second materialization differs from the first (-first +second):\n%s", diff)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("debris from the previous seed survived, err = %v", err)
	}
}

// TestMaterializeBuildsRunnableDemoRepositories pins that each materialized project subtree is a
// real git repository with a commit on main. The seeded projects clone from these paths, so a
// subtree that is not a repository turns a launched template into a git failure on the public demo.
func TestMaterializeBuildsRunnableDemoRepositories(t *testing.T) {
	// Not parallel: materialize writes to one fixed path under the system temp directory.
	dir, err := materialize()
	if err != nil {
		t.Fatalf("materialize() error = %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "repos"))
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no demo repositories were materialized")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		head := filepath.Join(dir, "repos", entry.Name(), ".git", "HEAD")
		body, err := os.ReadFile(head)
		if err != nil {
			t.Errorf("%s is not a git repository: %v", entry.Name(), err)
			continue
		}
		if !strings.Contains(string(body), "refs/heads/main") {
			t.Errorf("%s HEAD = %q, want main, which is the branch the seeded project pins",
				entry.Name(), strings.TrimSpace(string(body)))
		}
	}
}

// TestInitDemoReposRefusesAMissingReposTree pins that the repository step reports a missing assets
// tree rather than seeding projects that point at nothing. A project whose remote does not exist
// fails on every launch, and the failure would be attributed to git rather than to the seed.
func TestInitDemoReposRefusesAMissingReposTree(t *testing.T) {
	t.Parallel()
	if err := initDemoRepos(t.TempDir()); err == nil {
		t.Error("initDemoRepos() with no repos tree = nil error, want a refusal")
	} else if !strings.Contains(err.Error(), "read demo repos") {
		t.Errorf("initDemoRepos() error = %v, want the missing repos tree named", err)
	}
}

// TestSeedConfigProducesTheSameShapeEveryTime pins that seeding twice into fresh stores yields the
// same catalog.
//
// The demo is reseeded on a schedule against a public instance, so a visitor comparing two days
// apart must see the same projects, inventories, templates, policies, schedules, and accounts.
// Identifiers and timestamps are generated per seed and are deliberately not compared; everything a
// visitor actually reads is. The collected lines are sorted before comparison because one seeded
// pair does not hold a stable order, which TestSeedConfigOrdersCredentialsStably covers on its own.
func TestSeedConfigProducesTheSameShapeEveryTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	shape := func() []string {
		stores := newSeedStores()
		seedConfig(ctx, stores.deps(), zap.NewNop())
		var out []string

		projects, err := stores.Projects.List(ctx)
		if err != nil {
			t.Fatalf("Projects.List() error = %v", err)
		}
		for _, p := range projects {
			out = append(out, fmt.Sprintf("project %s %s %s", p.Name, p.Branch, p.RepoURL))
		}
		inventories, err := stores.Inventories.List(ctx)
		if err != nil {
			t.Fatalf("Inventories.List() error = %v", err)
		}
		for _, inv := range inventories {
			out = append(out, "inventory "+inv.Name)
		}
		templates, err := stores.Templates.List(ctx)
		if err != nil {
			t.Fatalf("Templates.List() error = %v", err)
		}
		for _, tpl := range templates {
			out = append(out, fmt.Sprintf("template %s %s %d", tpl.Name, tpl.Tool, tpl.Shards))
		}
		creds, err := stores.Credentials.List(ctx)
		if err != nil {
			t.Fatalf("Credentials.List() error = %v", err)
		}
		for _, c := range creds {
			out = append(out, fmt.Sprintf("credential %s %s", c.Name, c.Kind))
		}
		policies, err := stores.Policies.List(ctx)
		if err != nil {
			t.Fatalf("Policies.List() error = %v", err)
		}
		for _, p := range policies {
			out = append(out, fmt.Sprintf("policy %s %s %s", p.Name, p.Tool, p.CommandContains))
		}
		schedules, err := stores.Schedules.List(ctx)
		if err != nil {
			t.Fatalf("Schedules.List() error = %v", err)
		}
		for _, sc := range schedules {
			out = append(out, fmt.Sprintf("schedule %s %s %s %v", sc.Name, sc.Cron, sc.Timezone, sc.Enabled))
		}
		users, err := stores.Users.List(ctx)
		if err != nil {
			t.Fatalf("Users.List() error = %v", err)
		}
		for _, u := range users {
			out = append(out, fmt.Sprintf("user %s %s", u.Username, u.Role))
		}
		sources, err := stores.InvSources.List(ctx)
		if err != nil {
			t.Fatalf("InvSources.List() error = %v", err)
		}
		for _, src := range sources {
			out = append(out, fmt.Sprintf("source %s %s %d", src.Name, src.Source, src.SyncIntervalSeconds))
		}
		sort.Strings(out)
		return out
	}

	first := shape()
	if len(first) == 0 {
		t.Fatal("seedConfig() stored nothing")
	}
	if diff := cmp.Diff(first, shape(), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("a second seed produced a different catalog (-first +second):\n%s", diff)
	}
}

// TestSeedConfigStoresRepositoriesTheSyncerWillAccept pins the seam between the two packages. Every
// run the demo holds comes from a seeded project, so a project the syncer will not clone strands the
// showcase that names it. Each seeded project names the working copy the seed committed on the demo
// server, which is what the projects page shows, and the syncer clones it in process and finds what
// the held runs name inside it.
func TestSeedConfigStoresRepositoriesTheSyncerWillAccept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Repos = demoRepos(t)
	seedConfig(ctx, deps, zap.NewNop())

	projects, err := stores.Projects.List(ctx)
	if err != nil {
		t.Fatalf("Projects.List() error = %v", err)
	}
	want := map[string][]string{
		webProject: {projectPlaybook, projectRestart, projectInventory},
		dbProject:  {projectNetwork + "/main.tf"},
	}
	syncer, err := project.NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	for _, p := range projects {
		if err := project.ValidateRepoURL(p.RepoURL); err != nil {
			t.Errorf("project %q has a repository the syncer refuses: %v", p.Name, err)
		}
		if p.Branch != "main" {
			t.Errorf("project %q pins branch %q, want the branch the demo repository is on", p.Name, p.Branch)
		}
		if p.RepoURL != "file://"+filepath.ToSlash(filepath.Join(deps.Repos, p.Name)) {
			t.Errorf("project %q publishes %q, want the working copy the seed committed",
				p.Name, p.RepoURL)
		}
		wt, err := syncer.Sync(p, "")
		if err != nil {
			t.Errorf("project %q does not sync: %v", p.Name, err)
			continue
		}
		for _, name := range want[p.Name] {
			if _, err := os.Stat(filepath.Join(wt.Dir, filepath.FromSlash(name))); err != nil {
				t.Errorf("project %q holds no %s, which a held run names: %v", p.Name, name, err)
			}
		}
		wt.Cleanup()
		delete(want, p.Name)
	}
	for name := range want {
		t.Errorf("no project %q was seeded", name)
	}
}

// TestSeedConfigKeepsTheChangeHistoryOlderThanTheRunWindow pins the one ordering invariant that
// makes the seeded chain read like a live one.
//
// The runs commit their outcomes to the same chain after this history is appended, so the history
// has to be older than the oldest run or a config change from hours ago lands beneath a newer run
// outcome. The margin comes from the backshift being larger than the run window, and a change to
// either constant that closed that margin would invert the chain's times against its sequence.
func TestSeedConfigKeepsTheChangeHistoryOlderThanTheRunWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	before := time.Now()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	chain, err := stores.Audit.Chain(ctx)
	if err != nil {
		t.Fatalf("Chain() error = %v", err)
	}
	if len(chain) == 0 {
		t.Fatal("no change history was seeded, so the audit page has nothing to verify")
	}
	// The oldest runs are the nightly history, which the clock opens on before the run window.
	windowOpens := before.Add(-seedRunWindow - seedHistorySpan)
	for i, e := range chain {
		if !e.At.Before(windowOpens) {
			t.Errorf("history entry %d is stamped %v, which is inside the run window opening at %v",
				i, e.At, windowOpens)
		}
		if int64(i+1) != e.Seq {
			t.Errorf("entry %d carries sequence %d, want a contiguous chain", i, e.Seq)
		}
		if e.Hash == "" {
			t.Errorf("entry %d carries no link hash, so nothing can be verified", i)
		}
		if i > 0 && e.PrevHash != chain[i-1].Hash {
			t.Errorf("entry %d does not link to the one before it", i)
		}
	}
	// The entries are appended oldest first, so their times must not go backward either.
	for i := 1; i < len(chain); i++ {
		if chain[i].At.Before(chain[i-1].At) {
			t.Errorf("history entry %d is stamped before entry %d, so the chain reads out of order",
				i, i-1)
		}
	}
}

// TestSeedConfigStoresHashedDemoPasswords pins that the demo accounts carry a hash rather than the
// password they were built from. The demo instance is public, its store is browsable through the
// API, and a seeded password sitting in a user row would be a credential handed to every visitor.
func TestSeedConfigStoresHashedDemoPasswords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	users, err := stores.Users.List(ctx)
	if err != nil {
		t.Fatalf("Users.List() error = %v", err)
	}
	if len(users) != 4 {
		t.Fatalf("seeded %d accounts, want the four the demo shows, the agent's account among them",
			len(users))
	}
	roles := make(map[user.Role]string, len(users))
	for _, u := range users {
		if u.PasswordHash == "" {
			t.Errorf("account %q carries no password hash", u.Username)
		}
		if strings.Contains(u.PasswordHash, "demo-password") {
			t.Errorf("account %q stores its password rather than a hash", u.Username)
		}
		roles[u.Role] = u.Username
	}
	for _, want := range []user.Role{user.RoleAdmin, user.RoleOperator, user.RoleViewer} {
		if roles[want] == "" {
			t.Errorf("no seeded account holds the %s role, so that page shows an incomplete fleet", want)
		}
	}
}

// TestSeedConfigPairsADynamicSourceWithItsInventory pins the relationship the sources page exists to
// show. A source whose inventory id names nothing renders as a dangling reference, which is the
// empty page this seed was written to replace.
func TestSeedConfigPairsADynamicSourceWithItsInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	sources, err := stores.InvSources.List(ctx)
	if err != nil {
		t.Fatalf("InvSources.List() error = %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("seeded %d inventory sources, want one", len(sources))
	}
	src := sources[0]
	if _, err := stores.Inventories.Get(ctx, src.InventoryID); err != nil {
		t.Errorf("source %q points at inventory %q, which was not seeded: %v",
			src.Name, src.InventoryID, err)
	}
	if !src.UpdateOnLaunch || src.SyncIntervalSeconds == 0 || src.SyncedAt == nil {
		t.Errorf("source %+v does not read as a source that has ever refreshed", src)
	}
}

// TestSeedConfigSchedulesFireOnTheirOwnCadence pins that each seeded schedule's next fire really is
// the next fire of the expression beside it.
//
// Seeding the next run as a fixed offset showed "daily at 2am" firing next at 3:18, which on an
// audit and scheduling product reads as the schedule itself being wrong. A disabled schedule carries
// no next fire at all, because a cadence that is switched off is not going to happen.
//
// Every schedule also names the zone its expression is read in, and the next fire is that
// expression's next fire in that zone. Seeded without one, the page showed "0 2 * * *" and nothing
// else, which tells a visitor that something fires at two o'clock in a zone they cannot see, and
// the next fire was computed against whatever zone the demo server happened to sit in.
func TestSeedConfigSchedulesFireOnTheirOwnCadence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	schedules, err := stores.Schedules.List(ctx)
	if err != nil {
		t.Fatalf("Schedules.List() error = %v", err)
	}
	if len(schedules) != 3 {
		t.Fatalf("seeded %d schedules, want three", len(schedules))
	}
	for _, sc := range schedules {
		if sc.Cron == "" {
			t.Errorf("schedule %q carries no cron expression", sc.Name)
		}
		if sc.Timezone == "" {
			t.Errorf("schedule %q names no timezone, so %q on the page means nothing on its own",
				sc.Name, sc.Cron)
			continue
		}
		zone, err := time.LoadLocation(sc.Timezone)
		if err != nil {
			t.Errorf("schedule %q names timezone %q, which will not resolve: %v",
				sc.Name, sc.Timezone, err)
			continue
		}
		if _, err := stores.Templates.Get(ctx, sc.TemplateID); err != nil {
			t.Errorf("schedule %q names template %q, which was not seeded: %v", sc.Name, sc.TemplateID, err)
		}
		if !sc.Enabled {
			if sc.NextRunAt != nil {
				t.Errorf("disabled schedule %q claims a next fire at %v", sc.Name, *sc.NextRunAt)
			}
			continue
		}
		if sc.NextRunAt == nil {
			t.Errorf("enabled schedule %q has no next fire, so the page shows a blank cadence", sc.Name)
			continue
		}
		if !sc.NextRunAt.After(time.Now()) {
			t.Errorf("schedule %q fires next at %v, which is in the past", sc.Name, *sc.NextRunAt)
		}
		// Read in the schedule's own zone, which is the reading the page shows beside the cadence.
		if sc.Cron == "0 2 * * *" {
			at := sc.NextRunAt.In(zone)
			if h, m := at.Hour(), at.Minute(); h != 2 || m != 0 {
				t.Errorf("schedule %q reads as daily at 2am %s but fires next at %02d:%02d there",
					sc.Name, sc.Timezone, h, m)
			}
		}
	}
}

// TestSeedConfigStoresPoliciesTheGovernanceSeedNames pins that the two seeded rules are the two the
// held and released runs cite. A rule named on a run but absent from the policy list leaves the
// demo showing a change that was stopped by something a visitor cannot look up.
func TestSeedConfigStoresPoliciesTheGovernanceSeedNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	policies, err := stores.Policies.List(ctx)
	if err != nil {
		t.Fatalf("Policies.List() error = %v", err)
	}
	byName := make(map[string]*policy.Policy, len(policies))
	for _, p := range policies {
		byName[p.Name] = p
	}
	tfDestroy, ok := byName["terraform destroys need approval"]
	if !ok {
		t.Fatal("the rule the held apply cites was not seeded")
	}
	// It holds on what the plan destroys rather than on a command string. A rule keyed on the word
	// "destroy" misses the spelling a destroy usually reaches production as, an apply replaying a
	// plan file, and it teaches a visitor that governing this means maintaining a list of words.
	if tfDestroy.Tool != run.ToolTerraform {
		t.Errorf("the terraform rule = %+v, want it scoped to terraform", tfDestroy)
	}
	if tfDestroy.CommandContains != "" {
		t.Errorf("the terraform rule still matches on a command string (%q), which is the brittle "+
			"form this demo should not be teaching", tfDestroy.CommandContains)
	}
	// The demo runs the public release, so a paid rule there holds under "this build cannot
	// evaluate it" instead of under its own name.
	for _, p := range policies {
		if p.Advanced() {
			t.Errorf("the demo seeds %q, a paid rule the Community build it runs cannot evaluate", p.Name)
		}
	}
	// The rule has to be able to hold what the demo shows it holding. An apply grades costly before
	// its plan exists, so an irreversible floor failed every terraform apply before the destroy limit
	// was weighed, and a rule that reads as holding destroys could never hold one.
	apply := &run.Run{Tool: run.ToolTerraform, Command: "infra/legacy-network"}
	if !policy.PlanGated([]*policy.Policy{tfDestroy}, apply) {
		t.Error("the terraform rule does not send a terraform apply through the plan gate, so it " +
			"can never hold one")
	}
	if policy.Exceeding([]*policy.Policy{tfDestroy}, apply, 3) == nil {
		t.Error("a plan destroying three resources does not exceed the terraform rule's limit")
	}
	// Zero holds a plan that would destroy anything. The default disables the check, and leaving
	// it disabled on the one rule demonstrating change control said the opposite of the point.
	if tfDestroy.MaxDestroy != 0 {
		t.Errorf("the terraform rule has max_destroy %d, so the plan-content gate is off on the "+
			"policy that exists to show it on", tfDestroy.MaxDestroy)
	}
	if !tfDestroy.ExcludeDryRun {
		t.Error("the terraform rule holds plans as well as destroys, so every seeded plan would be gated")
	}
	anyProd, ok := byName["any production run"]
	if !ok {
		t.Fatal("the rule the released run cites was not seeded")
	}
	if _, err := stores.Inventories.Get(ctx, anyProd.InventoryID); err != nil {
		t.Errorf("the production rule matches inventory %q, which was not seeded: %v",
			anyProd.InventoryID, err)
	}
}

// TestSeedConfigCredentialsCarryPlaceholderMaterial pins that each seeded credential holds sealed
// material. The doctor flags a credential with no secret, and a demo full of warnings reads as a
// misconfigured install rather than a working one.
func TestSeedConfigCredentialsCarryPlaceholderMaterial(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	creds, err := stores.Credentials.List(ctx)
	if err != nil {
		t.Fatalf("Credentials.List() error = %v", err)
	}
	if len(creds) != 4 {
		t.Fatalf("seeded %d credentials, want four", len(creds))
	}
	kinds := make(map[string]bool, len(creds))
	for _, c := range creds {
		if c.Secret == "" {
			t.Errorf("credential %q carries no secret, which the doctor flags", c.Name)
		}
		if c.Kind == "" {
			t.Errorf("credential %q carries no kind", c.Name)
		}
		if kinds[string(c.Kind)] {
			t.Errorf("credential kind %q was seeded twice", c.Kind)
		}
		kinds[string(c.Kind)] = true
	}
}

// TestSeedConfigTemplatesCoverTheAdvertisedTools pins that the templates list shows a preset for
// each tool the engine drives, even on a host that lacks the binary. The list is configuration
// rather than execution, so a missing tool is no reason for the page to show three entries when the
// product advertises five.
func TestSeedConfigTemplatesCoverTheAdvertisedTools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	templates, err := stores.Templates.List(ctx)
	if err != nil {
		t.Fatalf("Templates.List() error = %v", err)
	}
	tools := make(map[string]bool, len(templates))
	for _, tpl := range templates {
		tools[run.NormalizeTool(tpl.Tool)] = true
		if tpl.ProjectID == "" {
			t.Errorf("template %q names no project", tpl.Name)
			continue
		}
		if _, err := stores.Projects.Get(ctx, tpl.ProjectID); err != nil {
			t.Errorf("template %q names project %q, which was not seeded: %v", tpl.Name, tpl.ProjectID, err)
		}
	}
	var want []string
	for _, tool := range []string{run.ToolAnsible, run.ToolBash, run.ToolTerraform,
		run.ToolPython, run.ToolGo} {
		if !tools[tool] {
			want = append(want, tool)
		}
	}
	sort.Strings(want)
	if len(want) > 0 {
		t.Errorf("no template covers %v, so the templates page understates what the engine drives", want)
	}
}

// TestNormalizeClaimStampsReseatsTheClaimBetweenCreationAndStart pins the pass that keeps a seeded
// run's timeline readable.
//
// The store stamps claimed_at from the real wall clock, not the seed clock, so a run whose record
// sits hours in the past was otherwise marked claimed moments before now. That left created and
// ended hours ago beside a claim from just now, a contradiction against the audit trail that a
// careful reader would catch on the one install strangers try first.
func TestNormalizeClaimStampsReseatsTheClaimBetweenCreationAndStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	created := time.Now().Add(-6 * time.Hour)
	started := created.Add(2 * time.Minute)
	ended := started.Add(3 * time.Minute)
	realNow := time.Now()

	tests := []struct {
		// Name labels the run's stamp shape.
		Name string
		// Run is the seeded run before normalization.
		Run *run.Run
		// WantMoved is whether the claim must be pulled back.
		WantMoved bool
	}{{ // Test 0: A claim stamped at the seed instant is pulled back into the run's own window.
		Name: "claim from the wall clock",
		Run: &run.Run{
			ID: "run_late", Status: run.StatusSucceeded, CreatedAt: created,
			StartedAt: &started, EndedAt: &ended, ClaimedAt: &realNow,
		},
		WantMoved: true,
	}, { // Test 1: A run that was never claimed is left exactly as it is.
		Name: "never claimed",
		Run: &run.Run{
			ID: "run_unclaimed", Status: run.StatusSucceeded, CreatedAt: created,
			StartedAt: &started, EndedAt: &ended,
		},
	}, { // Test 2: A claim already sitting in order is left alone.
		Name: "already in order",
		Run: &run.Run{
			ID: "run_ordered", Status: run.StatusSucceeded, CreatedAt: created,
			StartedAt: &started, EndedAt: &ended, ClaimedAt: ptrTime(created.Add(30 * time.Second)),
		},
	}, { // Test 3: A run that never started falls back to its creation time.
		Name: "never started",
		Run: &run.Run{
			ID: "run_nostart", Status: run.StatusFailed, CreatedAt: created, ClaimedAt: &realNow,
		},
		WantMoved: true,
	}}

	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			runs := run.NewMemStore()
			r := test.Run.Clone()
			if err := runs.Save(ctx, r); err != nil {
				t.Fatalf("Save() error = %v", err)
			}
			deps := Deps{Runs: runs, Clock: NewSeedClock()}
			normalizeClaimStamps(ctx, deps, zap.NewNop())

			got, err := runs.Get(ctx, test.Run.ID)
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			if test.Run.ClaimedAt == nil {
				if got.ClaimedAt != nil {
					t.Errorf("%s: an unclaimed run was given a claim at %v", test.Name, *got.ClaimedAt)
				}
				return
			}
			if got.ClaimedAt == nil {
				t.Fatalf("%s: the claim stamp was removed", test.Name)
			}
			if got.ClaimedAt.Before(got.CreatedAt) {
				t.Errorf("%s: claimed %v is before created %v", test.Name, *got.ClaimedAt, got.CreatedAt)
			}
			if got.StartedAt != nil && got.ClaimedAt.After(*got.StartedAt) {
				t.Errorf("%s: claimed %v is after started %v", test.Name, *got.ClaimedAt, *got.StartedAt)
			}
			moved := !got.ClaimedAt.Equal(*test.Run.ClaimedAt)
			if moved != test.WantMoved {
				t.Errorf("%s: claim moved = %v, want %v (claim is now %v)",
					test.Name, moved, test.WantMoved, *got.ClaimedAt)
			}
		})
	}
}

// ptrTime returns a pointer to t, for building run stamps inline.
func ptrTime(t time.Time) *time.Time { return &t }

// TestNormalizeClaimStampsIsAHistoricalSeedOnlyPass pins that the correction runs only when the
// demo clock is in play. Without the seed clock the store's claim stamp already matches the rest of
// the run, so touching it would move a stamp that was correct.
func TestNormalizeClaimStampsIsAHistoricalSeedOnlyPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runs := run.NewMemStore()
	created := time.Now().Add(-time.Hour)
	claimed := time.Now()
	if err := runs.Save(ctx, &run.Run{
		ID: "run_live", Status: run.StatusSucceeded, CreatedAt: created, ClaimedAt: &claimed,
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// Test 0: no clock configured leaves every stamp exactly where it was.
	normalizeClaimStamps(ctx, Deps{Runs: runs}, zap.NewNop())
	got, err := runs.Get(ctx, "run_live")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !got.ClaimedAt.Equal(claimed) {
		t.Errorf("claim moved to %v without a seed clock, want it left at %v", *got.ClaimedAt, claimed)
	}

	// Test 1: no run store configured is a no-op rather than a panic.
	normalizeClaimStamps(ctx, Deps{Clock: NewSeedClock()}, zap.NewNop())
}

// TestSeedMultiToolSkipsMissingToolsAndWarnsOnce covers the seeder's handling of a host that lacks
// the binaries the product advertises.
//
// A missing tool has to be skipped rather than left as an exec-not-found failure, because a broken
// looking run is worse than an absent one. The warning has to be said once, naming what a visitor
// will not see: three separate skip lines in a log is a thing nobody reads, and a demo showing three
// of five tools with no explanation is a weak first impression.
func TestSeedMultiToolSkipsMissingToolsAndWarnsOnce(t *testing.T) {
	// Not parallel: it replaces PATH for the process so no optional tool resolves.
	ctx := context.Background()
	t.Setenv("PATH", t.TempDir())

	stores := newSeedStores()
	deps := stores.deps()
	deps.Submitter = &terminalSubmitter{runs: stores.Runs, audits: stores.Audit}

	core, logs := observer.New(zapcore.WarnLevel)
	if err := seedMultiTool(ctx, deps, seededIDs{}, zap.New(core)); err != nil {
		t.Fatalf("seedMultiTool() error = %v", err)
	}

	runs, err := stores.Runs.List(ctx)
	if err != nil {
		t.Fatalf("Runs.List() error = %v", err)
	}
	// Bash always runs, and the mixed pipeline always runs, whatever the host is missing.
	if len(runs) != 2 {
		t.Errorf("seeded %d runs on a host with no optional tools, want the bash run and the pipeline",
			len(runs))
	}
	for _, r := range runs {
		if !r.Status.Terminal() {
			t.Errorf("run %s is %s, so the demo shows a run that never finished", r.ID, r.Status)
		}
	}

	warnings := logs.FilterMessageSnippet("seeded without").All()
	if len(warnings) != 1 {
		t.Fatalf("the missing tools were reported in %d warnings, want exactly one", len(warnings))
	}
	msg := warnings[0].Message
	for _, tool := range []string{"terraform", "go"} {
		if !strings.Contains(msg, tool) {
			t.Errorf("the warning does not name %s: %q", tool, msg)
		}
	}
}

// TestSeedMultiToolReportsASubmitFailure pins that a submitter refusing the very first run stops the
// seed with that error rather than pressing on. A demo seeded on top of a broken dispatcher would
// show a partial history with no indication that anything went wrong.
func TestSeedMultiToolReportsASubmitFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Submitter = &refusingSubmitter{}

	err := seedMultiTool(ctx, deps, seededIDs{}, zap.NewNop())
	if err == nil {
		t.Fatal("seedMultiTool() with a refusing submitter = nil error, want the failure returned")
	}
	if !strings.Contains(err.Error(), "seed bash run") {
		t.Errorf("seedMultiTool() error = %v, want the bash run named", err)
	}
}

// TestSeedMultiToolDrawsTerraformFromTheProject pins that the seeded Terraform plan and the mixed
// pipeline run from the database project and name their root project-relative. The plan check keys
// the Fleet and Drift rows on a Terraform run's command, and these named the materialized temporary
// directory instead, so the public demo's Fleet page listed a host called
// /tmp/switchtender-demo-assets-NNN/repos/database-ops/infra/network.
func TestSeedMultiToolDrawsTerraformFromTheProject(t *testing.T) {
	// Not parallel: it replaces PATH for the process so terraform resolves to a stand-in.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "terraform"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatalf("write terraform stand-in: %v", err)
	}
	t.Setenv("PATH", bin)
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Submitter = &terminalSubmitter{runs: stores.Runs, audits: stores.Audit}
	ids := seededIDs{Projects: map[string]string{dbProject: "prj_db"}}

	if err := seedMultiTool(ctx, deps, ids, zap.NewNop()); err != nil {
		t.Fatalf("seedMultiTool() error = %v", err)
	}
	runs, err := stores.Runs.List(ctx)
	if err != nil {
		t.Fatalf("Runs.List() error = %v", err)
	}
	var plans, pipelines int
	for _, r := range runs {
		switch {
		case r.Tool == run.ToolTerraform:
			plans++
			if diff := cmp.Diff([]string{"prj_db", projectNetwork},
				[]string{r.ProjectID, r.Command}); diff != "" {
				t.Errorf("terraform run project and command mismatch (-want +got):\n%s", diff)
			}
		case r.Kind == run.KindPipeline:
			pipelines++
			if diff := cmp.Diff([]string{"prj_db", projectInventory},
				[]string{r.ProjectID, r.Inventory}); diff != "" {
				t.Errorf("pipeline project and inventory mismatch (-want +got):\n%s", diff)
			}
			for _, s := range r.Steps {
				for _, p := range []string{s.Command, s.Playbook} {
					if filepath.IsAbs(p) {
						t.Errorf("pipeline step %q names %q, a path on this server", s.Name, p)
					}
				}
			}
			if r.Steps[0].Tool != run.ToolTerraform || r.Steps[0].Command != projectNetwork {
				t.Errorf("pipeline provisions with %s %q, want terraform %q", r.Steps[0].Tool,
					r.Steps[0].Command, projectNetwork)
			}
		}
	}
	if plans != 1 || pipelines != 1 {
		t.Errorf("seeded %d terraform plans and %d pipelines, want one of each", plans, pipelines)
	}
}

// refusingSubmitter refuses every run, standing in for a dispatcher that cannot accept work.
type refusingSubmitter struct{}

// Submit refuses.
func (refusingSubmitter) Submit(context.Context, string, string, ...run.SubmitOption) (*run.Run, error) {
	return nil, errAppendRefused
}

// SubmitSplit refuses.
func (refusingSubmitter) SubmitSplit(context.Context, string, string, int,
	...run.SubmitOption) (*run.Run, error) {
	return nil, errAppendRefused
}

// SubmitPipeline refuses.
func (refusingSubmitter) SubmitPipeline(context.Context, string, string, []run.PipelineStep,
	...run.SubmitOption) (*run.Run, error) {
	return nil, errAppendRefused
}

// TestSeedRunsEndToEnd drives the whole seeder against stores and a stand-in dispatcher, so every
// step from materializing the assets to normalizing the claim stamps is exercised without ansible or
// any other tool executing.
//
// It is the test that would catch a seed which returns an error, leaves a run stuck short of a
// terminal state, or stamps a seeded run at the present instant. Each of those turns the public
// demo into an install that contradicts the product's own claims about its records.
func TestSeedRunsEndToEnd(t *testing.T) {
	// Not parallel: it materializes the real assets to their fixed path.
	ctx := context.Background()
	stores := newSeedStores()
	clock := NewSeedClock()
	deps := stores.deps()
	deps.Clock = clock
	deps.Submitter = &terminalSubmitter{runs: stores.Runs, audits: stores.Audit, clock: clock}
	deps.Approver = &releasingApprover{runs: stores.Runs}

	if err := Seed(ctx, deps, zap.NewNop()); err != nil {
		t.Fatalf("Seed() error = %v", err)
	}

	runs, err := stores.Runs.List(ctx)
	if err != nil {
		t.Fatalf("Runs.List() error = %v", err)
	}
	if len(runs) < 12 {
		t.Errorf("Seed() produced %d runs, want the full sample history", len(runs))
	}

	for _, r := range runs {
		if r.Status == run.StatusPendingApproval {
			if r.HeldByPolicy == "" {
				t.Errorf("run %s is held but names no rule", r.ID)
			}
			continue
		}
		if !r.Status.Terminal() {
			t.Errorf("run %s is %s, so the demo shows a run that never finished", r.ID, r.Status)
		}
		if r.CreatedAt.After(time.Now().Add(-seedRunMargin)) {
			t.Errorf("run %s was created at %v, which is not safely in the past", r.ID, r.CreatedAt)
		}
		if r.Actor == "" || r.Source == "" {
			t.Errorf("run %s carries no provenance, so the runs list shows blanks: %+v", r.ID, r)
		}
		if r.AuditReceipt == "" {
			t.Errorf("run %s carries no creation receipt, so its receipt button fails", r.ID)
		}
	}
	// A terminal submitter executes nothing, so no gate runs here and nothing has to be left held.
	// The held destroy comes from the plan gate, and TestSeedHeldDestroyHoldsTheApplyItsPlanProposed
	// covers it through the real dispatcher.

	// The seeded history spreads across the window rather than piling into one instant.
	oldest, newest := runs[0].CreatedAt, runs[0].CreatedAt
	for _, r := range runs {
		if r.CreatedAt.Before(oldest) {
			oldest = r.CreatedAt
		}
		if r.CreatedAt.After(newest) {
			newest = r.CreatedAt
		}
	}
	if newest.Sub(oldest) < time.Hour {
		t.Errorf("the seeded runs span %v, want a history spread across hours", newest.Sub(oldest))
	}

	// The whole chain still reads in order: configuration history first, run outcomes after.
	chain, err := stores.Audit.Chain(ctx)
	if err != nil {
		t.Fatalf("Chain() error = %v", err)
	}
	if len(chain) == 0 {
		t.Fatal("Seed() left an empty chain, so the verify endpoint has nothing to check")
	}
	for i := 1; i < len(chain); i++ {
		if chain[i].PrevHash != chain[i-1].Hash {
			t.Fatalf("chain entry %d does not link to the one before it", i)
		}
	}
}

// TestSeedConfigOrdersCredentialsStably demonstrates an ordering instability in the seeded catalog.
//
// The credential store lists oldest first and breaks a tie on the identifier. Two seeded
// credentials, prod-ssh and ansible-vault, are stamped with the same creation time, and every seed
// mints fresh random identifiers, so the tie is broken by a different value each time and the two
// swap places on the credentials page between reseeds. The public demo is reseeded on a schedule,
// so the list a visitor reads today is not the list they read yesterday, on a product whose pitch
// is that its records reproduce.
func TestSeedConfigOrdersCredentialsStably(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	names := func() []string {
		stores := newSeedStores()
		seedConfig(ctx, stores.deps(), zap.NewNop())
		creds, err := stores.Credentials.List(ctx)
		if err != nil {
			t.Fatalf("Credentials.List() error = %v", err)
		}
		var out []string
		for _, c := range creds {
			out = append(out, c.Name)
		}
		return out
	}

	first := names()
	for range 8 {
		if diff := cmp.Diff(first, names(), cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("the credentials list reordered between seeds (-first +later):\n%s", diff)
		}
	}
}

// TestSeedSeedsSchedulesWithoutAPolicyStore demonstrates a wiring defect in the configuration seed.
//
// Deps documents the schedule store and the policy store as separate optional dependencies, one
// holding sample cron entries so that page shows real cadences and the other holding sample
// governance rules. The schedule seeding is nested inside the policy store's own branch, so an
// install wired with schedules but no policies seeds none of them and the schedules page is empty
// for a reason that has nothing to do with schedules.
func TestSeedSeedsSchedulesWithoutAPolicyStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Policies = nil

	seedConfig(ctx, deps, zap.NewNop())

	schedules, err := stores.Schedules.List(ctx)
	if err != nil {
		t.Fatalf("Schedules.List() error = %v", err)
	}
	if len(schedules) != 3 {
		t.Errorf("seeded %d schedules without a policy store, want the three cadences the page shows",
			len(schedules))
	}
}

// sameActorApprover refuses every decision, standing in for a dispatcher enforcing the
// separation-of-duties rule against a seed that asked the requester to release its own run.
type sameActorApprover struct{}

// Approve refuses.
func (sameActorApprover) Approve(context.Context, string, outcome.Decider) (*run.Run, error) {
	return nil, errAppendRefused
}

// TestSeedGovernanceDegradesWithoutFailingTheSeed pins that the governance seed's failure paths are
// warnings rather than errors.
//
// The gate demonstration is the most valuable thing on the demo and the most fragile: it needs a
// submitter, an approver, and a run that reaches a terminal state. If any of that is unavailable the
// rest of the demo still has to seed, because a demo missing one panel beats a demo that would not
// come up at all.
func TestSeedGovernanceDegradesWithoutFailingTheSeed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Test 0: a submitter that refuses is logged and seeding continues.
	stores := newSeedStores()
	deps := stores.deps()
	deps.Submitter = &refusingSubmitter{}
	deps.Approver = &releasingApprover{runs: stores.Runs}
	core, logs := observer.New(zapcore.WarnLevel)
	seedGovernance(ctx, deps, "site.yml", "inv.ini", seededIDs{}, zap.New(core))
	if logs.FilterMessageSnippet("seed approved run").Len() == 0 {
		t.Error("a refused submission was not reported")
	}

	// Test 1: an approver that refuses the decision is logged, and nothing is left half released.
	stores = newSeedStores()
	deps = stores.deps()
	deps.Submitter = &terminalSubmitter{runs: stores.Runs, audits: stores.Audit}
	deps.Approver = sameActorApprover{}
	core, logs = observer.New(zapcore.WarnLevel)
	seedGovernance(ctx, deps, "site.yml", "inv.ini", seededIDs{}, zap.New(core))
	if logs.FilterMessageSnippet("approve seeded run").Len() == 0 {
		t.Error("a refused approval was not reported")
	}

	// Test 2: with no approver there is no decision to show, so nothing is submitted at all.
	stores = newSeedStores()
	deps = stores.deps()
	deps.Submitter = &terminalSubmitter{runs: stores.Runs, audits: stores.Audit}
	seedGovernance(ctx, deps, "site.yml", "inv.ini", seededIDs{}, zap.NewNop())
	runs, err := stores.Runs.List(ctx)
	if err != nil {
		t.Fatalf("Runs.List() error = %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("seeded %d runs with no approver, want none: a run held for a decision nobody on "+
			"this install can make is not a demonstration of one", len(runs))
	}
}

// legacyNetworkPlan is what terraform 1.9.8 printed planning the demo's legacy network, cut to one
// subnet's detail and the summary the plan gate reads.
const legacyNetworkPlan = `Terraform will perform the following actions:

  # terraform_data.legacy_subnet[0] will be destroyed
  # (because terraform_data.legacy_subnet is not in configuration)
  - resource "terraform_data" "legacy_subnet" {
      - id     = "bca31dd6-5bd5-4658-30f3-b25f0c74649c" -> null
      - input  = "10.30.0.0/24" -> null
      - output = "10.30.0.0/24" -> null
    }

Plan: 0 to add, 0 to change, 3 to destroy.
`

// TestSeedHeldDestroyHoldsTheApplyItsPlanProposed pins that the change the demo shows the gate
// refusing is one the gate refused. The held run was submitted already held and labeled with the
// terraform rule's name, while that rule could not have held it. Here the real dispatcher runs the
// seeded rule against the seeded submission, so the held apply exists only because the product
// held it.
func TestSeedHeldDestroyHoldsTheApplyItsPlanProposed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Repos = demoRepos(t)
	ids := seedConfig(ctx, deps, zap.NewNop())

	var applies atomic.Int64
	runner := roundhouse.RunnerFunc(func(_ context.Context, spec roundhouse.Spec,
		out io.Writer) (roundhouse.Result, error) {
		if spec.DryRun {
			// The plan returns what terraform returns, the saved plan file and its JSON rendering,
			// since the gate weighs the saved plan rather than the text the tool printed.
			_, _ = io.WriteString(out, legacyNetworkPlan)
			return plantest.Result(legacyNetworkPlan), nil
		}
		applies.Add(1)
		return roundhouse.Result{ExitCode: 0}, nil
	})
	syncer, err := project.NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	disp := dispatch.New(stores.Runs, runner, zap.NewNop(), dispatch.WithPolicies(stores.Policies),
		dispatch.WithAudits(stores.Audit), dispatch.WithNoJanitor(),
		dispatch.WithProjects(stores.Projects, syncer))
	defer disp.Close()
	deps.Submitter = disp
	dbID := ids.id(ids.Projects, dbProject, "")

	seedHeldDestroy(ctx, deps, dbID, zap.NewNop())

	runs, err := stores.Runs.List(ctx)
	if err != nil {
		t.Fatalf("Runs.List() error = %v", err)
	}
	var plan, apply *run.Run
	for _, r := range runs {
		switch {
		case r.ProposedFrom != "":
			apply = r
		case r.Tool == run.ToolTerraform:
			plan = r
		}
	}

	// Test 0: the plan ran to completion in the project root the seed named, read from the database
	// project rather than from a path on this server.
	if plan == nil {
		t.Fatalf("no plan run was seeded among %d runs", len(runs))
	}
	if plan.Status != run.StatusSucceeded || plan.Command != projectLegacyNetwork ||
		plan.ProjectID != dbID {
		t.Errorf("plan run = %s in %q of project %q, want succeeded in %q of %q", plan.Status,
			plan.Command, plan.ProjectID, projectLegacyNetwork, dbID)
	}
	if apply != nil && (apply.ProjectID != dbID || apply.Command != projectLegacyNetwork) {
		t.Errorf("apply = %q of project %q, want %q of %q", apply.Command, apply.ProjectID,
			projectLegacyNetwork, dbID)
	}

	// Test 1: the gate proposed the apply and holds it under the seeded rule, naming the count.
	if apply == nil {
		t.Fatal("the plan proposed no apply, so the demo shows no change the gate is holding")
	}
	wantHeld := "terraform destroys need approval (plan destroys 3, limit 0)"
	if apply.Status != run.StatusPendingApproval || apply.HeldByPolicy != wantHeld {
		t.Errorf("apply = %s held by %q, want pending_approval held by %q", apply.Status,
			apply.HeldByPolicy, wantHeld)
	}
	if apply.ProposedFrom != plan.ID {
		t.Errorf("apply proposed from %q, want the plan run %q", apply.ProposedFrom, plan.ID)
	}
	// The grade beside the hold says what the hold says. It read costly beside a rule citing three
	// destroys, because the grade never saw the plan; the apply now carries the plan's count, read
	// back from the store here, and grades from it.
	if undo := run.AssessReversibility(apply); undo.Class != run.Irreversible {
		t.Errorf("the held apply grades %q (%v), want irreversible beside a hold citing three "+
			"destroys", undo.Class, undo.Reasons)
	}
	if apply.Actor != "deploy-bot" || apply.Source != "api" || apply.Labels["ticket"] != "OPS-511" {
		t.Errorf("apply provenance = %q/%q/%v, want deploy-bot, api, and the plan's ticket",
			apply.Actor, apply.Source, apply.Labels)
	}
	if apply.EndedAt != nil || applies.Load() != 0 {
		t.Error("the held apply executed, so the demo shows a gated destroy that ran anyway")
	}

	// Test 2: the plan run's log is what an approver reads, the plan and the gate's decision on it.
	logText, err := stores.Runs.Log(ctx, plan.ID)
	if err != nil {
		t.Fatalf("Log(plan) error = %v", err)
	}
	for _, want := range []string{"3 to destroy", "held for approval"} {
		if !strings.Contains(string(logText), want) {
			t.Errorf("the plan run's log does not say %q:\n%s", want, logText)
		}
	}
}

// TestTheLegacyNetworkPlansThreeDestroys proves the held destroy against terraform itself. The
// test above feeds the gate what terraform printed. This checks that the embedded configuration and
// state still make terraform print it, offline, so a change to either cannot leave the live demo
// with a plan that destroys nothing and a gate with nothing to hold.
func TestTheLegacyNetworkPlansThreeDestroys(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("terraform"); err != nil {
		if os.Getenv("SWITCHTENDER_REQUIRE_FULL_SUITE") == "1" {
			t.Fatal("SWITCHTENDER_REQUIRE_FULL_SUITE is set and terraform is not installed, so the " +
				"demo's held destroy went unchecked against the tool that plans it")
		}
		t.Skip("terraform is not installed")
	}
	tree, err := fs.Sub(assets, "assets/repos/database-ops/infra/legacy-network")
	if err != nil {
		t.Fatalf("fs.Sub() error = %v", err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, tree); err != nil {
		t.Fatalf("CopyFS() error = %v", err)
	}
	var plan []byte
	for _, args := range [][]string{
		{"init", "-input=false", "-no-color"},
		{"plan", "-input=false", "-no-color", "-detailed-exitcode"},
	} {
		cmd := exec.Command("terraform", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CHECKPOINT_DISABLE=1")
		out, err := cmd.CombinedOutput()
		// A plan with changes exits 2 under -detailed-exitcode, which is the answer wanted here.
		var exit *exec.ExitError
		changes := args[0] == "plan" && errors.As(err, &exit) && exit.ExitCode() == 2
		if err != nil && !changes {
			t.Fatalf("terraform %s: %v\n%s", args[0], err, out)
		}
		plan = out
	}
	if !regexp.MustCompile(`(?m)^Plan: 0 to add, 0 to change, 3 to destroy\.$`).Match(plan) {
		t.Errorf("the legacy network's plan is not the three destroys the demo shows held:\n%s", plan)
	}
}

// TestSeedReportsASubmitFailure pins that a seed against a dispatcher that will not accept work
// stops with that error rather than leaving a half populated demo behind and reporting success.
func TestSeedReportsASubmitFailure(t *testing.T) {
	// Not parallel: it materializes the real assets to their fixed path.
	ctx := context.Background()
	stores := newSeedStores()
	deps := stores.deps()
	deps.Submitter = &refusingSubmitter{}

	err := Seed(ctx, deps, zap.NewNop())
	if err == nil {
		t.Fatal("Seed() with a refusing submitter = nil error, want the failure returned")
	}
	if !strings.Contains(err.Error(), "seed run") {
		t.Errorf("Seed() error = %v, want the failing seed step named", err)
	}
}

// TestSeededRunsNameTheTemplatesThatFiredThem pins the Templates page's History button.
//
// Runs used to record a hand-written origin like "tpl_deploy_web" while the template beside them
// held a generated id. Nothing compared the two, so History, which searches runs by the template's
// real id, found nothing on every row while its tooltip promised "See every run this template has
// produced". A button that is wrong every time is worse than one that is absent.
func TestSeededRunsNameTheTemplatesThatFiredThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	ids := seedConfig(ctx, stores.deps(), zap.NewNop())

	templates, err := stores.Templates.List(ctx)
	if err != nil {
		t.Fatalf("Templates.List() error = %v", err)
	}
	if len(templates) == 0 {
		t.Fatal("seedConfig() stored no templates")
	}
	real := make(map[string]bool, len(templates))
	for _, tpl := range templates {
		real[tpl.ID] = true
	}

	// Every name the run seeding asks for must resolve to a template that was actually stored.
	// Asking by a name nothing was seeded under silently falls back to the old placeholder, which
	// is the defect: the fallback keeps the demo running and leaves History empty.
	for _, name := range []string{"Deploy web", "Reconcile inventory", "Fleet capacity report",
		"Provision network", "Rotate logs", "Migrate database", "Nightly audit"} {
		got := ids.id(ids.Templates, name, "tpl_placeholder")
		if got == "tpl_placeholder" {
			t.Errorf("no template was seeded under %q, so runs claiming it fall back to a "+
				"placeholder id and its History button opens empty", name)
			continue
		}
		if !real[got] {
			t.Errorf("template %q resolved to %s, which no stored template holds", name, got)
		}
	}
}

// TestSeededOriginsNameRecordsThatExist widens the previous test to every origin, not just
// templates.
//
// The rule is simple and the History button is what taught it: a run may name the record that
// fired it, or name nothing, but it may never name a record the store does not hold. A fabricated
// id is invisible until some feature joins on it, and then that feature is wrong every time.
func TestSeededOriginsNameRecordsThatExist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	ids := seedConfig(ctx, stores.deps(), zap.NewNop())

	templates, err := stores.Templates.List(ctx)
	if err != nil {
		t.Fatalf("Templates.List() error = %v", err)
	}
	schedules, err := stores.Schedules.List(ctx)
	if err != nil {
		t.Fatalf("Schedules.List() error = %v", err)
	}
	if len(templates) == 0 || len(schedules) == 0 {
		t.Fatal("seedConfig() stored no templates or no schedules")
	}

	// Every name the run seeding resolves must be one seedConfig actually minted. A name that is
	// not there falls back to a literal, which is exactly the defect.
	for _, c := range []struct {
		Kind string
		Have map[string]string
		Name string
	}{
		{"template", ids.Templates, "Deploy web"},
		{"template", ids.Templates, "Reconcile inventory"},
		{"template", ids.Templates, "Fleet capacity report"},
		{"template", ids.Templates, "Provision network"},
		{"schedule", ids.Schedules, "Nightly audit"},
		{"schedule", ids.Schedules, "Hourly drift check"},
	} {
		got := ids.id(c.Have, c.Name, "")
		if got == "" {
			t.Errorf("no %s named %q was seeded, so a run claiming it names a record nothing "+
				"holds", c.Kind, c.Name)
		}
	}
}

// TestEverySeededTemplateHasARunBehindIt pins the other half of the History button.
//
// Attributing runs correctly is not enough. A template no seeded run names at all still lands its
// History on "no runs match your search", and on a read-only demo the visitor cannot launch one to
// fix it, so the row is a dead end. Three of seven templates were in that state while a run of one
// of their exact scripts sat in the runs list one page away.
//
// The check reads the seeder's source rather than executing it, because seeding runs real playbooks
// and takes about a minute. That is the right granularity anyway: it proves the seeder intends a run
// for every template, which is what a reviewer adding the eighth template needs told.
func TestEverySeededTemplateHasARunBehindIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := newSeedStores()
	seedConfig(ctx, stores.deps(), zap.NewNop())

	templates, err := stores.Templates.List(ctx)
	if err != nil {
		t.Fatalf("Templates.List() error = %v", err)
	}
	if len(templates) == 0 {
		t.Fatal("seedConfig() stored no templates")
	}

	var source []byte
	for _, name := range []string{"demo.go", "agent.go"} {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		source = append(source, body...)
	}
	attributed := make(map[string]bool)
	for _, m := range regexp.MustCompile(`ids\.id\(ids\.Templates, "([^"]+)"`).
		FindAllStringSubmatch(string(source), -1) {
		attributed[m[1]] = true
	}

	for _, tpl := range templates {
		if !attributed[tpl.Name] {
			t.Errorf("template %q is seeded but no seeded run names it, so its History button "+
				"opens on an empty list with nothing a demo visitor can do about it", tpl.Name)
		}
	}
}

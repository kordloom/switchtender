package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/kordloom/switchtender/identity"
	"github.com/kordloom/switchtender/internal/audit"
)

// testBoundAudits is an audit store that reports the install its chain is bound to.
type testBoundAudits struct {
	// Store is left nil, since initAuditKey only reads the bound install.
	audit.Store
	// Bound is the install the chain reports.
	Bound string
}

// BoundInstall returns the configured install.
func (s testBoundAudits) BoundInstall(context.Context) (string, error) { return s.Bound, nil }

// TestInitAuditKey pins where init's audit signing seed comes from: a stored one is kept, one in the
// environment is carried over, and one is minted only for a shared database no install has claimed.
// A SQLite install keeps its key in a file beside the database, out of the environment.
func TestInitAuditKey(t *testing.T) {
	// Not parallel: the cases set the environment.
	const seed = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const pg = "postgres://st@localhost/st"
	tests := []struct {
		// Want is the error initAuditKey returns.
		Want error
		// WantKey is the seed returned, or "minted" for a new valid one.
		WantKey string
		// Stored is the seed the config already holds.
		Stored string
		// Env is SWITCHTENDER_AUDIT_KEY.
		Env string
		// DB is the --db value.
		DB string
		// Bound is the install the chain is bound to.
		Bound string
	}{{ // Test 0: A stored seed is kept over one in the environment.
		Stored: seed, Env: strings.Repeat("ab", 32), DB: pg, WantKey: seed,
	}, { // Test 1: A seed in the environment is carried into the file.
		Env: seed, DB: "st.db", WantKey: seed,
	}, { // Test 2: A seed in the environment that cannot sign is refused.
		Env: "not-hex", DB: pg, Want: errBadAuditKey,
	}, { // Test 3: A SQLite install gets none, and serve keeps its key in a file.
		DB: "st.db", WantKey: "",
	}, { // Test 4: A shared database no install has claimed gets a new seed.
		DB: pg, WantKey: "minted",
	}, { // Test 5: A shared database already bound to an install keeps the key it has.
		DB: pg, Bound: "install-1", WantKey: "",
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Setenv(identity.KeyEnv, test.Env)
			got, err := initAuditKey(context.Background(), testBoundAudits{Bound: test.Bound},
				test.Stored, test.DB)
			if !errors.Is(err, test.Want) {
				t.Fatalf("initAuditKey() error = %v, want %v", err, test.Want)
			}
			if test.WantKey == "minted" {
				if err := identity.CheckSeed(got); err != nil {
					t.Errorf("initAuditKey() minted a seed that cannot sign: %v", err)
				}
				return
			}
			if diff := cmp.Diff(test.WantKey, got); diff != "" {
				t.Errorf("initAuditKey() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestInitBindsTheChainToTheAuditKeyItWrites pins that the admin entry init records is bound to the
// install its audit key names, that a --force rerun keeps the key, and that the key does not stay
// set in the process. Bound to a key file init created instead, the first server started with the
// config's key would find the chain belonging to another install.
func TestInitBindsTheChainToTheAuditKeyItWrites(t *testing.T) {
	// Not parallel: init reads package-level flag variables and the environment.
	const seed = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	cfg := filepath.Join(dir, "switchtender.env")
	db := filepath.Join(dir, "st.db")
	if err := os.WriteFile(cfg, []byte(identity.KeyEnv+"="+seed+"\n"), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	setString(t, &initConfig, cfg)
	setString(t, &initDB, db)
	setString(t, &initAdmin, "admin")
	setString(t, &initSystemd, "")
	setBool(t, &initForce, true)
	t.Setenv("SWITCHTENDER_ADMIN_PASSWORD", "a-known-password")
	t.Setenv(identity.KeyEnv, "")
	if err := os.Unsetenv(identity.KeyEnv); err != nil {
		t.Fatalf("unset %s: %v", identity.KeyEnv, err)
	}

	if err := runInit(testCommand(), nil); err != nil {
		t.Fatalf("runInit() error = %v", err)
	}
	if _, set := os.LookupEnv(identity.KeyEnv); set {
		t.Errorf("runInit() left %s set in the process", identity.KeyEnv)
	}
	after, _ := readInitConfig(cfg)
	if after.auditKey != seed {
		t.Error("the config's audit key changed across --force, which rotates the install's " +
			"signing identity")
	}
	if after.key == "" || after.salt == "" {
		t.Error("the config holds no encryption key or salt")
	}

	bundle, err := openBundle(db)
	if err != nil {
		t.Fatalf("openBundle() error = %v", err)
	}
	defer func() { _ = bundle.Close() }()
	bound, err := chainInstall(context.Background(), bundle.Audits())
	if err != nil {
		t.Fatalf("chainInstall() error = %v", err)
	}
	t.Setenv(identity.KeyEnv, seed)
	want, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatalf("identity.Load() error = %v", err)
	}
	if diff := cmp.Diff(want.InstallID, bound); diff != "" {
		t.Errorf("chain bound to the wrong install (-want +got):\n%s", diff)
	}
	if _, err := os.Stat(filepath.Join(dir, identity.File)); err == nil {
		t.Errorf("init created %s beside the database while the config holds an audit key",
			identity.File)
	}
}

// pointInitAt points init at a config file and a SQLite database, with an audit seed in the
// environment, which init carries into the config and binds the chain with.
func pointInitAt(t *testing.T, cfg, db, seed string, force bool) {
	t.Helper()
	setString(t, &initConfig, cfg)
	setString(t, &initDB, db)
	setString(t, &initAdmin, "admin")
	setString(t, &initSystemd, "")
	setBool(t, &initForce, force)
	t.Setenv("SWITCHTENDER_ADMIN_PASSWORD", "a-known-password")
	t.Setenv(identity.KeyEnv, seed)
}

// boundInstallOf returns the install the chain in the database at db is bound to.
func boundInstallOf(t *testing.T, db string) string {
	t.Helper()
	bundle, err := openBundle(db)
	if err != nil {
		t.Fatalf("openBundle() error = %v", err)
	}
	defer func() { _ = bundle.Close() }()
	bound, err := chainInstall(context.Background(), bundle.Audits())
	if err != nil {
		t.Fatalf("chainInstall() error = %v", err)
	}
	return bound
}

// TestInitLeavesTheChainUnclaimedWhenTheConfigCannotBeWritten pins that nothing binds the audit
// chain until the key that signs it is on disk. The admin entry was written first, so a config
// folder init could not write to left the chain bound to a key nobody held.
func TestInitLeavesTheChainUnclaimedWhenTheConfigCannotBeWritten(t *testing.T) {
	// Not parallel: init reads package-level flag variables and the environment.
	seed := strings.Repeat("ab", 32)
	tests := []struct {
		// Dir makes the folder the config is to be written in, and returns it.
		Dir func(t *testing.T) string
	}{{ // Test 0: The folder does not exist.
		Dir: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") },
	}, { // Test 1: The folder refuses new files.
		Dir: func(t *testing.T) string { return readOnlyDir(t, t.TempDir()) },
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "st.db")
			pointInitAt(t, filepath.Join(test.Dir(t), "switchtender.env"), db, seed, false)
			if err := runInit(testCommand(), nil); err == nil {
				t.Fatal("runInit() error = nil, want the failed write")
			}
			if bound := boundInstallOf(t, db); bound != "" {
				t.Errorf("the chain is bound to install %s, and its key was never saved", bound)
			}
		})
	}
}

// readOnlyDir makes dir refuse new files until the test ends, and returns it. It skips the test for
// an account the mode does not stop.
func readOnlyDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if f, err := os.CreateTemp(dir, "probe-*"); err == nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		t.Skip("this account writes to a read-only folder")
	}
	return dir
}

// TestInitKeepsTheKeysWhenSavingTheAdminFails pins that a failure after the chain is bound leaves
// the key on disk, says where, and is finished by a --force rerun.
func TestInitKeepsTheKeysWhenSavingTheAdminFails(t *testing.T) {
	// Not parallel: init reads package-level flag variables and the environment.
	seed := strings.Repeat("cd", 32)
	dir := t.TempDir()
	cfg, db := filepath.Join(dir, "switchtender.env"), filepath.Join(dir, "st.db")
	pointInitAt(t, cfg, db, seed, false)
	if bound := boundInstallOf(t, db); bound != "" {
		t.Fatalf("a new chain is bound to %s", bound)
	}
	raw, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`CREATE TRIGGER refuse_users BEFORE INSERT ON users
BEGIN SELECT RAISE(ABORT, 'no room'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	err = runInit(testCommand(), nil)
	if err == nil {
		t.Fatal("runInit() error = nil, want the failed save")
	}
	for _, want := range []string{"save admin", cfg, "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	saved, _ := readInitConfig(cfg)
	if saved.auditKey != seed {
		t.Fatal("the config does not hold the seed the chain is bound to")
	}
	t.Setenv(identity.KeyEnv, saved.auditKey)
	want, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatalf("identity.Load() error = %v", err)
	}
	if diff := cmp.Diff(want.InstallID, boundInstallOf(t, db)); diff != "" {
		t.Errorf("chain bound to an install the config's key does not name (-want +got):\n%s", diff)
	}

	if _, err := raw.Exec(`DROP TRIGGER refuse_users`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	pointInitAt(t, cfg, db, "", true)
	if err := runInit(testCommand(), nil); err != nil {
		t.Fatalf("runInit(--force) error = %v", err)
	}
	after, _ := readInitConfig(cfg)
	if diff := cmp.Diff(saved, after, cmp.AllowUnexported(initConfigValues{})); diff != "" {
		t.Errorf("--force changed the keys (-saved +after):\n%s", diff)
	}
}

// TestAFailedConfigRewriteLeavesTheOldFile pins that the config is replaced whole or not at all,
// and that a failed attempt leaves nothing beside it.
func TestAFailedConfigRewriteLeavesTheOldFile(t *testing.T) {
	// Not parallel: init reads package-level flag variables and the environment.
	dir := t.TempDir()
	cfg := filepath.Join(dir, "switchtender.env")
	body := "SWITCHTENDER_ENCRYPTION_KEY=" + strings.Repeat("12", 32) +
		"\nSWITCHTENDER_ENCRYPTION_SALT=" + strings.Repeat("34", 16) + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	readOnlyDir(t, dir)
	pointInitAt(t, cfg, filepath.Join(t.TempDir(), "st.db"), strings.Repeat("ef", 32), true)
	if err := runInit(testCommand(), nil); err == nil {
		t.Fatal("runInit(--force) error = nil, want the failed write")
	}
	got, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if diff := cmp.Diff(body, string(got)); diff != "" {
		t.Errorf("a failed rewrite changed the config (-want +got):\n%s", diff)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read folder: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("a failed rewrite left %d files, want the config alone", len(entries))
	}
}

// TestInitConfigIsWrittenThroughALink pins that a config path that is a symbolic link stays one,
// and that the file it names is replaced by one only its owner can read.
func TestInitConfigIsWrittenThroughALink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real.env"), filepath.Join(dir, "link.env")
	if err := os.WriteFile(real, []byte("old"), 0o644); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := writeInitConfig(link, []byte("new")); err != nil {
		t.Fatalf("writeInitConfig() error = %v", err)
	}
	got, err := os.ReadFile(real)
	if err != nil || string(got) != "new" {
		t.Errorf("the linked file holds %q, %v, want the new config", got, err)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v, %v", info, err)
	}
	if info, err := os.Stat(real); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the config's mode is %v, %v, want 0600", info.Mode(), err)
	}
}

// TestInitMakesNoAdminWhenTheUnitCannotBeWritten pins that init never leaves an admin account whose
// generated password it did not show. The account was saved before the unit was written, so a failed
// unit ended init without printing the password, and the rerun found the account and left it.
func TestInitMakesNoAdminWhenTheUnitCannotBeWritten(t *testing.T) {
	// Not parallel: init reads package-level flag variables and the environment.
	dir := t.TempDir()
	cfg, db := filepath.Join(dir, "switchtender.env"), filepath.Join(dir, "st.db")
	pointInitAt(t, cfg, db, "", false)
	t.Setenv("SWITCHTENDER_ADMIN_PASSWORD", "")
	setString(t, &initSystemd, filepath.Join(dir, "missing", "switchtender.service"))
	err := runInit(testCommand(), nil)
	if err == nil || !strings.Contains(err.Error(), "write systemd unit") {
		t.Fatalf("runInit() error = %v, want the failed unit", err)
	}
	accounts := func() int {
		t.Helper()
		bundle, err := openBundle(db)
		if err != nil {
			t.Fatalf("openBundle() error = %v", err)
		}
		defer func() { _ = bundle.Close() }()
		list, err := bundle.Users().List(context.Background())
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		return len(list)
	}
	if n := accounts(); n != 0 {
		t.Fatalf("init failed and left %d accounts whose password it never showed", n)
	}
	setString(t, &initSystemd, filepath.Join(dir, "switchtender.service"))
	setBool(t, &initForce, true)
	if err := runInit(testCommand(), nil); err != nil {
		t.Fatalf("runInit(--force) error = %v", err)
	}
	if n := accounts(); n != 1 {
		t.Errorf("accounts after the rerun = %d, want 1", n)
	}
}

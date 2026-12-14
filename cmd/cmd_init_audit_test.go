package cmd

import (
	"context"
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

package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osuser "os/user"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kordloom/switchtender/identity"
	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/user"
	"github.com/kordloom/switchtender/internal/util"
)

// init flag values.
var (
	// initDB is the SQLite database the server will use.
	initDB string
	// initConfig is the environment file init writes, holding the encryption key and salt.
	initConfig string
	// initAddr is the address the generated systemd unit starts the server on.
	initAddr string
	// initAdmin is the username of the first admin account.
	initAdmin string
	// initSystemd, when set, is the path to write a systemd unit to.
	initSystemd string
	// initForce overwrites an existing config file.
	initForce bool
)

// initCmd sets up a fresh SwitchTender server: an encryption key and salt, a first admin account, and a
// config file, so a new install is one command away from serving.
var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Set up a new server: encryption keys, an admin account, and a config file.",
	Long: "Init generates the encryption key and salt that seal credentials, creates the first admin " +
		"account, and writes an environment file the server reads. Given a PostgreSQL --db, the file " +
		"also holds the audit signing key every server and worker on that database shares. It can " +
		"also write a systemd unit. " +
		"Run it once on a fresh install, then start the server.",
	Args: cobra.NoArgs,
	RunE: runInit,
}

// init binds the init command's flags.
func init() {
	initCmd.Flags().StringVar(&initDB, "db", defaultDBPath, "SQLite database path.")
	initCmd.Flags().StringVar(&initConfig, "config", "switchtender.env", "Environment file to write.")
	initCmd.Flags().StringVar(&initAddr, "addr", defaultServeAddr,
		"Address the generated systemd unit starts the server on. Loopback by default, matching "+
			"serve. Set 0.0.0.0:8080 to expose it on the network, behind a proxy that terminates TLS.")
	initCmd.Flags().StringVar(&initAdmin, "admin", "admin", "Username for the first admin account.")
	initCmd.Flags().StringVar(&initSystemd, "systemd", "", "Path to write a systemd unit to, empty to skip.")
	initCmd.Flags().BoolVar(&initForce, "force", false,
		"Rewrite an existing config file, keeping the encryption key and salt it already holds so "+
			"the credentials sealed under them still open. Delete the file instead to start over "+
			"with new keys, which orphans every stored secret and every earlier backup.")
}

// runInit performs the one-time setup.
func runInit(cmd *cobra.Command, _ []string) error {
	existing, haveConfig := readInitConfig(initConfig)
	if haveConfig && !initForce {
		return fmt.Errorf("%s already exists, use --force to overwrite", initConfig)
	}
	if err := refuseUnreadableSystemKey(haveConfig); err != nil {
		return err
	}

	// A --force rerun keeps the key and salt the install is already using.
	//
	// Minting new ones looked like regenerating a config file and was not: every credential, content
	// source secret, and trigger secret in the database is sealed under the old key, and so is every
	// backup taken before now. Nothing can open them again, there is no rotation path, and the only
	// warning was a flag help line reading "Overwrite an existing config file". An operator who reran
	// init to regenerate a systemd unit, which is the ordinary reason to pass --force, destroyed
	// access to every secret in a live install. Deleting the file is still the way to ask for new
	// keys, and it is a deliberate act rather than a side effect of a flag.
	key, salt := existing.key, existing.salt
	kept := key != "" && salt != ""
	if !kept {
		var err error
		if key, err = randomHex(32); err != nil {
			return fmt.Errorf("generate key: %w", err)
		}
		if salt, err = randomHex(16); err != nil {
			return fmt.Errorf("generate salt: %w", err)
		}
	}
	bundle, err := openBundle(initDB)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = bundle.Close() }()
	auditKey, err := initAuditKey(cmd.Context(), bundle.Audits(), existing.auditKey, initDB)
	if err != nil {
		return err
	}
	// The keys go to disk before anything is written that depends on them. Init records the admin it
	// creates in the audit chain, which binds the chain to the install the audit key names, and the
	// config used to be written after that. When saving the admin or writing the file then failed, the
	// only copy of the key was gone and the chain stayed bound to it, so the server refused to start.
	env := "SWITCHTENDER_ENCRYPTION_KEY=" + key + "\nSWITCHTENDER_ENCRYPTION_SALT=" + salt + "\n"
	if auditKey != "" {
		env += identity.KeyEnv + "=" + auditKey + "\n"
	}
	if err := writeInitConfig(initConfig, []byte(env)); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := finishInit(cmd.Context(), bundle, kept, auditKey); err != nil {
		return fmt.Errorf("init stopped after saving the keys to %s: fix the cause and rerun it with "+
			"--force, which keeps them: %w", initConfig, err)
	}
	return nil
}

// finishInit writes the systemd unit and creates the first admin account, once the config file
// holds the keys. The account comes last, so nothing can fail between saving it and showing the
// password init made for it: a rerun finds the account and leaves it, and nobody would ever learn
// the password. kept reports that the encryption key and salt were already in that file, and
// auditKey is the audit signing seed it holds, empty for none.
func finishInit(ctx context.Context, bundle storeBundle, kept bool, auditKey string) error {
	// With a key in hand the chain has to be bound to the install the key names, or the first server
	// to start with it would find the chain bound to a different one.
	if auditKey != "" {
		restore := setEnv(identity.KeyEnv, auditKey)
		defer restore()
	}
	if err := writeSystemdUnit(); err != nil {
		return err
	}

	// A rerun finds the admin account the first run made. Creating it again failed on the unique
	// username, so init could not be rerun at all: not with --force to regenerate a systemd unit,
	// which is what the flag is for, and not after deleting the config to start over with new keys,
	// which is what its help says to do. The account is left as it is, password included.
	adminExists, err := accountExists(ctx, bundle.Users(), initAdmin)
	if err != nil {
		return err
	}
	password := os.Getenv("SWITCHTENDER_ADMIN_PASSWORD")
	generated := password == "" && !adminExists
	if generated {
		if password, err = randomHex(12); err != nil {
			return fmt.Errorf("generate password: %w", err)
		}
	}
	if !adminExists {
		admin, err := user.New(initAdmin, password, user.RoleAdmin)
		if err != nil {
			return fmt.Errorf("build admin: %w", err)
		}
		// The first administrator is local, and is exactly the account a misconfigured username claim would otherwise be handed.
		admin.Source = "local"
		if err := recordCLI(ctx, bundle.Audits(), initDB, "/cli/init/admin"); err != nil {
			return err
		}
		if err := bundle.Users().Save(ctx, admin); err != nil {
			return fmt.Errorf("save admin: %w", err)
		}
	}

	if kept {
		fmt.Fprintf(os.Stderr, "Kept the encryption key and salt already in %s, so the credentials "+
			"sealed under them still open. Delete that file first if you meant to start over.\n",
			initConfig)
	}
	if adminExists {
		fmt.Fprintf(os.Stderr, "The admin account %q already exists, so it was left as it is, password "+
			"included.\n", initAdmin)
	}
	printInitSummary(os.Stderr, generated, password, auditKey != "")
	return nil
}

// writeSystemdUnit writes the unit --systemd names, and does nothing without the flag.
func writeSystemdUnit() error {
	if initSystemd == "" {
		return nil
	}
	dbPath, err := filepath.Abs(initDB)
	if err != nil {
		return fmt.Errorf("resolve database path: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve this binary's path for the unit: %w", err)
	}
	account, group, err := unitAccount()
	if err != nil {
		return err
	}
	unit := systemdUnit(unitSpec{DB: dbPath, Addr: initAddr, Exe: exe, WorkDir: filepath.Dir(dbPath),
		User: account, Group: group})
	if err := os.WriteFile(initSystemd, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("write systemd unit: %w", err)
	}
	if account == "root" {
		fmt.Fprintln(os.Stderr, rootUnitNote)
	}
	return nil
}

// systemEnvFile is where a unit init writes loads the encryption key and salt from. It belongs to
// root at mode 0600, since systemd reads it as root before it starts the service, and a run with no
// execution image runs as the service's account and so can read any file that account can. Tests
// point it elsewhere.
var systemEnvFile = "/etc/switchtender/switchtender.env"

// refuseUnreadableSystemKey stops init writing a unit when the config it was pointed at is gone
// and the root-owned file a unit loads may already hold the install's key. Init tells the person
// to remove their own copy once the root one is in place, and a rerun to regenerate the unit would
// then find no key to keep, mint new ones, and orphan every sealed secret and every backup.
func refuseUnreadableSystemKey(haveConfig bool) error {
	if haveConfig || initSystemd == "" {
		return nil
	}
	if _, err := os.Stat(systemEnvFile); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("%w: %s is missing and %s may hold this install's encryption key, which only "+
		"root can read; init would mint new keys and orphan every sealed secret. Copy it back first "+
		"with sudo install -m 0600 -o $(id -un) %s %s, or remove %s to start over", ErrUsage,
		initConfig, systemEnvFile, systemEnvFile, util.ShellQuote(initConfig), systemEnvFile)
}

// accountExists reports whether the store already holds an account with the given username.
func accountExists(ctx context.Context, users user.Store, username string) (bool, error) {
	_, err := users.FindByUsername(ctx, username)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, user.ErrNotFound):
		return false, nil
	default:
		return false, fmt.Errorf("look up the admin account: %w", err)
	}
}

// initConfigValues are the secrets an existing config file already holds.
type initConfigValues struct {
	// key is the stored encryption key, empty when the file has none.
	key string
	// salt is the stored encryption salt, empty when the file has none.
	salt string
	// auditKey is the stored audit signing seed, empty when the file has none.
	auditKey string
}

// readInitConfig reads the key and salt out of an existing environment file, reporting whether the
// file was there at all. A file that cannot be read is treated as present but empty, so a rerun
// refuses rather than quietly minting keys over one it could not inspect.
func readInitConfig(path string) (initConfigValues, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return initConfigValues{}, !os.IsNotExist(err)
	}
	var out initConfigValues
	for _, line := range strings.Split(string(raw), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch name {
		case "SWITCHTENDER_ENCRYPTION_KEY":
			out.key = value
		case "SWITCHTENDER_ENCRYPTION_SALT":
			out.salt = value
		case identity.KeyEnv:
			out.auditKey = value
		}
	}
	return out, true
}

// initAuditKey returns the audit signing seed init writes to the config file, empty for none.
//
// A seed the config already holds is kept, and one set in the environment is carried into the file,
// since a new seed would sign as a different install. Otherwise one is minted only for a shared
// database that no install has claimed yet. Every server and worker writing that chain must sign as
// one install, so none of them may mint a key of its own, and init is where the seed they share
// comes from. A chain already bound to an install keeps the key it has, which init does not hold.
// A SQLite install keeps its key in a file beside the database instead, out of the environment, the
// process listing, and the unit, which is what serve already does when the seed is unset.
func initAuditKey(ctx context.Context, audits audit.Store, stored, db string) (string, error) {
	if stored != "" {
		return stored, nil
	}
	if seed := os.Getenv(identity.KeyEnv); seed != "" {
		if err := identity.CheckSeed(seed); err != nil {
			return "", fmt.Errorf("%w: %w", errBadAuditKey, err)
		}
		return seed, nil
	}
	if !isPostgresDSN(db) {
		return "", nil
	}
	bound, err := chainInstall(ctx, audits)
	if err != nil {
		return "", fmt.Errorf("read the install the audit chain belongs to: %w", err)
	}
	if bound != "" {
		fmt.Fprintf(os.Stderr, "The audit chain already belongs to install %s, so no audit key was "+
			"generated. Add %s with that install's seed to %s.\n", bound, identity.KeyEnv, initConfig)
		return "", nil
	}
	seed, err := randomHex(ed25519.SeedSize)
	if err != nil {
		return "", fmt.Errorf("generate audit key: %w", err)
	}
	return seed, nil
}

// writeInitConfig puts data in the environment file at path, whole or not at all.
//
// The file can hold the only copy of the install's keys, and writing over it in place empties it
// first, so a disk that filled up during a --force rerun destroyed them. The data goes to a new
// file beside it, readable only by its owner, and takes the name once it is on disk. A path that is
// a symbolic link keeps the link and replaces the file it points to.
func writeInitConfig(path string, data []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	dir := filepath.Dir(path)
	// CreateTemp makes the file mode 0600.
	tmp, err := os.CreateTemp(dir, ".switchtender-init-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// The new name is on disk once its directory is. Not every platform can sync one, and the data
	// itself is already safe, so a refusal here is not a failed write.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// setEnv sets name to value for this process and returns the function that puts back what was
// there before.
func setEnv(name, value string) func() {
	prev, had := os.LookupEnv(name)
	_ = os.Setenv(name, value)
	return func() {
		if had {
			_ = os.Setenv(name, prev)
			return
		}
		_ = os.Unsetenv(name)
	}
}

// randomHex returns n random bytes as a hex string, so a key, salt, or password is unpredictable.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// rootUnitNote is what init says when it writes a unit as root, since that unit then runs the
// server, and every run it executes, as root.
const rootUnitNote = `Note: init ran as root, so the unit runs the server as root, and every run it
executes runs as root too. To keep runs off root, create an account for it and run init as that
account instead:
  sudo useradd --system --create-home --home-dir /var/lib/switchtender switchtender
  sudo -u switchtender -H switchtender init --db /var/lib/switchtender/switchtender.db \
    --config /var/lib/switchtender/switchtender.env \
    --systemd /var/lib/switchtender/switchtender.service`

// unitSpec is what a generated systemd unit starts, and as which account.
type unitSpec struct {
	// DB is the database the server opens, as an absolute path.
	DB string
	// Addr is the address the server listens on.
	Addr string
	// Exe is the binary the unit runs, as an absolute path.
	Exe string
	// WorkDir is the directory the service runs in.
	WorkDir string
	// User is the account the service runs as.
	User string
	// Group is the group the service runs as.
	Group string
}

// systemdUnit renders a systemd service that starts the server with the config file's secrets and
// the given database and address, as the account that owns them.
//
// Every path here is absolute and every one of them was a defect. ExecStart hardcoded
// /usr/local/bin/switchtender, which the published install script does not use when that directory
// is not writable, so the unit failed 203/EXEC for any non-root install. The database was passed
// through as written, and systemd runs a service with a working directory of /, so a relative --db
// resolved somewhere the operator never chose. Both together produced the worst version: a service
// that started against a database that did not exist, created it, and stood up a new empty chain
// with no admin account and authentication off, in place of the one the operator had just set up.
//
// The account is named for the same reason. A system unit without User= runs as root, and a run with
// no execution image runs as the server's own account, so every Bash, Python, and local Ansible run
// the server executed ran as root, and the server wrote root-owned files into the directory init had
// just set up as somebody else.
//
// The key is loaded from systemEnvFile and from no file the service's own account can read. A run
// with no execution image runs as that account, so a key file it owned was one cat away from any
// such run.
//
// The runtime directory is where runs stage their keys and tokens: memory-backed, private, and
// removed by systemd when the service stops for any reason, a crash included. LimitCORE=0 keeps a
// crash from writing process memory, credentials included, to disk, and KillMode=mixed lets the
// server end its runs' tools itself on a stop rather than having them killed under it.
func systemdUnit(u unitSpec) string {
	return fmt.Sprintf(`[Unit]
Description=SwitchTender
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
EnvironmentFile=%s
WorkingDirectory=%s
ExecStart=%s serve --db %s --addr %s
Restart=on-failure
NoNewPrivileges=true
PrivateTmp=true
RuntimeDirectory=switchtender
RuntimeDirectoryMode=0700
RuntimeDirectoryPreserve=no
LimitCORE=0
KillMode=mixed
TimeoutStopSec=90

[Install]
WantedBy=multi-user.target
`, u.User, u.Group, systemEnvFile, u.WorkDir, u.Exe, u.DB, u.Addr)
}

// unitAccount returns the account and group running init, which own every file init writes and so
// are the ones the generated unit runs as.
func unitAccount() (name, group string, err error) {
	u, err := osuser.Current()
	if err != nil {
		return "", "", fmt.Errorf("resolve the account running init: %w", err)
	}
	g, err := osuser.LookupGroupId(u.Gid)
	if err != nil {
		return "", "", fmt.Errorf("resolve the group of %s: %w", u.Username, err)
	}
	return u.Username, g.Name, nil
}

// printInitSummary writes the setup result and the next steps to w, which is stderr so stdout
// stays clean. The admin password is shown once, since it is not stored in the clear. With a unit,
// the steps move the key into the root-owned file the unit loads and remove the copy init wrote,
// since a run with no execution image runs as this account and could read it. auditKey reports
// that the config file also holds the audit signing key.
func printInitSummary(w io.Writer, generated bool, password string, auditKey bool) {
	fmt.Fprintln(w, "SwitchTender is set up.")
	fmt.Fprintln(w, "  admin account: "+initAdmin)
	if generated {
		fmt.Fprintln(w, "  admin password: "+password+"  (shown once, save it now)")
	}
	holds := "the encryption key"
	if auditKey {
		holds = "the encryption key and the audit signing key"
	}
	fmt.Fprintln(w, "  config file:   "+initConfig+"  (holds "+holds+", keep it safe)")
	fmt.Fprintln(w, "  database:      "+initDB)
	if initSystemd != "" {
		cfg := util.ShellQuote(initConfig)
		fmt.Fprintln(w, "  systemd unit:  "+initSystemd)
		fmt.Fprintln(w, "\nStart with systemd. The unit loads the key from a file only root reads,")
		fmt.Fprintln(w, "so a run under this account cannot read it:")
		fmt.Fprintln(w, "  sudo install -d -m 0755 -o root -g root "+filepath.Dir(systemEnvFile))
		fmt.Fprintln(w, "  sudo install -m 0600 -o root -g root "+cfg+" "+systemEnvFile)
		fmt.Fprintln(w, "  sudo cp "+util.ShellQuote(initSystemd)+
			" /etc/systemd/system/switchtender.service")
		fmt.Fprintln(w, "  sudo systemctl enable --now switchtender")
		fmt.Fprintln(w, "Then remove the copy this account can read, and keep a backup of the key")
		fmt.Fprintln(w, "off this host:")
		fmt.Fprintln(w, "  rm "+cfg)
		return
	}
	fmt.Fprintln(w, "\nStart the server:")
	fmt.Fprintln(w, "  set -a; . "+util.ShellQuote(sourceablePath(initConfig))+"; set +a")
	fmt.Fprintln(w, "  switchtender serve --db "+util.ShellQuote(initDB)+" --addr "+initAddr)
}

// sourceablePath returns a path the shell's dot command reads as a file rather than searching PATH
// for. A bare name needs ./ in front of it. A path that already holds a slash does not, and an
// absolute one given ./ became .//etc/switchtender.env, which exists nowhere, so the printed start
// command failed and the server it started had no encryption key.
func sourceablePath(p string) string {
	if strings.Contains(p, "/") {
		return p
	}
	return "./" + p
}

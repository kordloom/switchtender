// Package backup writes and reads a portable snapshot of a SwitchTender control plane: its
// credentials, projects, templates, inventories, inventory sources, schedules, triggers,
// notification targets, API tokens, and the identity and access objects. The snapshot is a logical
// export, so it restores into either the SQLite or the PostgreSQL backend, which makes it a
// migration tool as well as a disaster-recovery one.
//
// The whole payload is sealed with the deployment's AES-256-GCM key before it touches disk, so the
// file is confidential and tamper-evident: it never exposes configuration, password hashes, or
// sealed secrets in the clear, and a restore into a deployment with a different key, or of an altered
// file, fails the GCM authentication check instead of importing bad data. Run history and the audit
// chain are out of scope: the audit chain has its own signed, self-verifying export.
package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kordloom/switchtender/internal/auth"
	"github.com/kordloom/switchtender/internal/credential"
	"github.com/kordloom/switchtender/internal/grant"
	"github.com/kordloom/switchtender/internal/inventory"
	"github.com/kordloom/switchtender/internal/invsource"
	"github.com/kordloom/switchtender/internal/notification"
	"github.com/kordloom/switchtender/internal/org"
	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/schedule"
	"github.com/kordloom/switchtender/internal/team"
	"github.com/kordloom/switchtender/internal/template"
	"github.com/kordloom/switchtender/internal/trigger"
	"github.com/kordloom/switchtender/internal/user"
)

const (
	// Format identifies a SwitchTender backup file and guards against reading an unrelated file.
	Format = "switchtender-backup"
	// Version is the payload schema version this build writes. A file at a version this build does
	// not read is refused rather than misread.
	//
	// Version 2 moved the snapshot time inside the seal. A version 1 file is refused rather than
	// read, because its header was unauthenticated.
	//
	// Version 3 carries what a release reading version 2 does not know exists: notification targets
	// and their attachments, a template's sealed provisioning callback key, and a secret survey
	// question's sealed default. Such a release decoded a file stamped 2 that carried them, dropped
	// every one, and reported a complete restore. A new kind of object in the payload takes a new
	// version, so the release before it refuses the file instead of restoring part of it.
	Version = 3
	// oldestReadable is the oldest payload version this build reads. A version 2 file carries none
	// of what version 3 added, so it restores whole.
	oldestReadable = 2
)

// maxPayloadBytes bounds how much a backup may expand to. A sealed file is compressed, so a small one
// can decompress to an unbounded amount of memory. A variable so tests can lower it.
var maxPayloadBytes int64 = 1 << 30

var (
	// ErrDisabled is returned when backup or restore runs without an encryption key configured, since
	// the snapshot is sealed with it.
	ErrDisabled = errors.New("backup requires an encryption key: set SWITCHTENDER_ENCRYPTION_KEY and SWITCHTENDER_ENCRYPTION_SALT")
	// ErrFormat is returned when a file is not a SwitchTender backup or is a version this build cannot
	// read.
	ErrFormat = errors.New("not a readable switchtender backup")
	// ErrOpen is returned when the sealed payload fails to decrypt, meaning the file was produced with
	// a different encryption key or has been altered.
	ErrOpen = errors.New("could not decrypt backup: wrong encryption key or the file was altered")
	// ErrTooLarge is returned when a backup's contents exceed what a restore reads. A restore used to
	// stop reading at the bound and fail on the cut-off contents, so a backup that could never be
	// restored was written without a word.
	ErrTooLarge = errors.New("backup contents exceed what a restore reads")
)

// Sealer is the subset of the credential sealer backup needs: authenticated encryption of the whole
// payload.
type Sealer interface {
	// Enabled reports whether an encryption key is configured.
	Enabled() bool
	// Seal encrypts plaintext and returns an opaque string.
	Seal(plaintext string) (string, error)
	// Open decrypts a value produced by Seal.
	Open(sealed string) (string, error)
}

// Stores is the set of control-plane stores a backup reads from and a restore writes to. A caller
// wires these from whichever database backend is open.
// SnapshotBeginner is a store bundle that can pin every read that follows inside one consistent
// snapshot of the database, until the returned release is called. The release's error is real: it
// reports that the snapshot did not hold for the whole read, and the caller must treat what it read
// as suspect rather than ship it.
type SnapshotBeginner interface {
	// BeginReadSnapshot opens the snapshot and returns the release that ends it.
	BeginReadSnapshot(ctx context.Context) (func() error, error)
}

type Stores struct {
	// Credentials holds execution secrets, sealed.
	Credentials credential.Store
	// Projects holds git projects.
	Projects project.Store
	// Templates holds launch presets.
	Templates template.Store
	// Inventories holds stored inventories.
	Inventories inventory.Store
	// InventorySources holds dynamic inventory sources.
	InventorySources invsource.Store
	// Schedules holds recurring launches.
	Schedules schedule.Store
	// Triggers holds webhook triggers.
	Triggers trigger.Store
	// Notifications holds named notification targets and their attachments. Nil leaves them out,
	// for a caller that has none.
	Notifications notification.Store
	// Users holds accounts.
	Users user.Store
	// Tokens holds API bearer tokens, restored by their hash.
	Tokens auth.Store
	// Teams holds teams.
	Teams team.Store
	// Orgs holds organizations.
	Orgs org.Store
	// Grants holds per-object access grants.
	Grants grant.Store
	// CredentialTypes holds operator-defined credential types. A typed credential names its type and
	// injects through it, so a credential restored without its type cannot be used at all.
	CredentialTypes credential.TypeStore
	// Policies holds the approval policies that decide which runs wait for a person. Nil when the
	// install pins them from a file, which is its own source of truth and is backed up with the file.
	Policies policy.Store
	// Snapshot pins every read below inside one consistent view of the database, when the backend
	// can provide one. Nil means the reads run unpinned, which is what the in-memory stores do and
	// is safe there because nothing else holds them. For a database another process is writing, a
	// backup gathered table by table without this can hold a state the database never was in: an
	// object read from one table referring to an object created after its own table was read.
	Snapshot SnapshotBeginner
}

// Summary reports how many objects of each kind a backup or restore moved, so the operator sees what
// the snapshot held.
type Summary struct {
	// CreatedAt is when the snapshot was written.
	CreatedAt time.Time `json:"created_at"`
	// Credentials is the credential count.
	Credentials int `json:"credentials"`
	// Projects is the project count.
	Projects int `json:"projects"`
	// Templates is the template count.
	Templates int `json:"templates"`
	// Inventories is the inventory count.
	Inventories int `json:"inventories"`
	// InventorySources is the inventory source count.
	InventorySources int `json:"inventory_sources"`
	// Schedules is the schedule count.
	Schedules int `json:"schedules"`
	// Triggers is the trigger count.
	Triggers int `json:"triggers"`
	// Notifications is the notification target count.
	Notifications int `json:"notifications"`
	// NotificationAttachments is the number of attachments the targets carry.
	NotificationAttachments int `json:"notification_attachments"`
	// Users is the account count.
	Users int `json:"users"`
	// Tokens is the API token count.
	Tokens int `json:"tokens"`
	// Teams is the team count.
	Teams int `json:"teams"`
	// Orgs is the organization count.
	Orgs int `json:"orgs"`
	// Policies is the approval policy count.
	Policies int `json:"policies"`
	// CredentialTypes is the custom credential type count.
	CredentialTypes int `json:"credential_types"`
	// AWXBindings is how many AWX callback bindings the templates carry, those of deleted
	// templates included.
	AWXBindings int `json:"awx_bindings"`
	// Memberships is the number of team and organization memberships.
	Memberships int `json:"memberships"`
	// Grants is the access grant count.
	Grants int `json:"grants"`
}

// envelope is the on-disk wrapper. Only Format, Version, and CreatedAt are in the clear so a file is
// self-describing and its version is checked before any decryption is attempted. Everything sensitive
// lives inside the sealed payload.
type envelope struct {
	// Format identifies the file as a SwitchTender backup.
	Format string `json:"format"`
	// Version is the payload schema version.
	Version int `json:"version"`
	// CreatedAt is when the snapshot was written.
	CreatedAt time.Time `json:"created_at"`
	// Sealed is the AES-256-GCM sealed, gzip-compressed JSON payload.
	Sealed string `json:"sealed"`
}

// payload is the decrypted content of a backup: every exported object. Types with fields hidden from
// JSON, such as sealed secrets and password hashes, use a wrapper that carries those fields so the
// snapshot is faithful.
type payload struct {
	// CreatedAt is the snapshot time, carried inside the seal so it cannot be edited.
	//
	// The envelope states it too, and that copy is not authenticated: the seal covers content but
	// binds nothing to the header around it. Somebody with write access to wherever backups are
	// kept, and no key at all, could put an old file back with a fresh-looking date. The restore
	// would succeed, offboarded accounts and their password hashes would come back, and the one
	// thing the operator checks would read correct. The two copies are compared on restore.
	CreatedAt        time.Time            `json:"created_at"`
	Credentials      []credentialDTO      `json:"credentials,omitempty"`
	Projects         []*project.Project   `json:"projects,omitempty"`
	Templates        []templateDTO        `json:"templates,omitempty"`
	Inventories      []inventoryDTO       `json:"inventories,omitempty"`
	InventorySources []*invsource.Source  `json:"inventory_sources,omitempty"`
	Schedules        []*schedule.Schedule `json:"schedules,omitempty"`
	Triggers         []triggerDTO         `json:"triggers,omitempty"`
	// Notifications are the named notification targets, each with its sealed secrets and the
	// attachments that say where it reports. A target restored without them reports nowhere.
	Notifications []notificationDTO `json:"notifications,omitempty"`
	Users         []userDTO         `json:"users,omitempty"`
	Tokens        []tokenDTO        `json:"tokens,omitempty"`
	Teams         []*team.Team      `json:"teams,omitempty"`
	Orgs          []*org.Org        `json:"orgs,omitempty"`
	Grants        []*grant.Grant    `json:"grants,omitempty"`
	// CredentialTypes are the operator-defined credential types every typed credential resolves
	// through. Restoring the credentials without them leaves each one naming a type that is not
	// there, so it injects nothing and every run that needs it fails.
	CredentialTypes []*credential.CredentialType `json:"credential_types,omitempty"`
	// Policies are the approval policies. Without them a restored control plane runs every change
	// unapproved while still reporting a healthy restore, which is the failure that looks like
	// success: the gates are simply gone.
	Policies []*policy.Policy `json:"policies,omitempty"`
	// TeamMembers and OrgMembers carry who belongs to what. A team or an organization restores as an
	// empty shell without them, so every grant written to one reaches nobody and access silently
	// narrows to whoever holds a direct grant.
	TeamMembers []teamMemberDTO `json:"team_members,omitempty"`
	OrgMembers  []orgMemberDTO  `json:"org_members,omitempty"`
	// AWXBindings tie AWX job template ids to the templates imported from them, so each template's
	// AWX-compatible callback address survives a restore, and a deleted one's stays gone.
	AWXBindings []template.AWXBinding `json:"awx_bindings,omitempty"`
}

// teamMemberDTO is one user's membership of one team.
type teamMemberDTO struct {
	// TeamID is the team joined.
	TeamID string `json:"team_id"`
	// UserID is the member.
	UserID string `json:"user_id"`
}

// orgMemberDTO is one user's membership of one organization, with the role it carries there.
type orgMemberDTO struct {
	// OrgID is the organization joined.
	OrgID string `json:"org_id"`
	// UserID is the member.
	UserID string `json:"user_id"`
	// Role is the member's organization role.
	Role org.Role `json:"role"`
}

// credentialDTO carries a credential with its sealed Secret, which the entity hides from JSON.
type credentialDTO struct {
	credential.Credential
	// Secret is the sealed secret material, restored onto the entity's hidden field.
	Secret string `json:"secret"`
}

// inventoryDTO carries an inventory with its sealed ContentConfig, which the entity hides from JSON.
type inventoryDTO struct {
	inventory.Inventory
	// ContentConfig is the sealed dynamic-source config, restored onto the entity's hidden field.
	ContentConfig string `json:"content_config"`
}

// triggerDTO carries a trigger with its hidden token hash and sealed signing secret.
type triggerDTO struct {
	trigger.Trigger
	// TokenHash is the hashed webhook token, restored onto the entity's hidden field.
	TokenHash string `json:"token_hash"`
	// SigningSecret is the sealed body-signing secret, restored onto the entity's hidden field.
	SigningSecret string `json:"signing_secret"`
}

// notificationDTO carries a notification target with its sealed address and key, which the entity
// hides from JSON, and its attachments.
type notificationDTO struct {
	notification.Notification
	// SealedURL is the sealed address, restored onto the entity's hidden field.
	SealedURL string `json:"sealed_url"`
	// SealedKey is the sealed routing key or token, restored onto the entity's hidden field.
	SealedKey string `json:"sealed_key"`
	// Attachments are the objects the target is attached to, and for which events.
	Attachments []*notification.Attachment `json:"attachments,omitempty"`
}

// templateDTO carries a template with its sealed provisioning callback key, which the entity hides
// from JSON. Without it a restore brought every template back with callbacks on and no key, so
// every host's boot script was refused until somebody minted and redistributed a new one. The field
// is omitted when empty, so a backup of a template with no key reads exactly as it did before.
type templateDTO struct {
	template.Template
	// HostConfigKey is the sealed callback key, restored onto the entity's hidden field.
	HostConfigKey string `json:"host_config_key,omitempty"`
}

// userDTO carries a user with its password hash and sign-in identity, which the entity hides from
// JSON.
type userDTO struct {
	user.User
	// PasswordHash is the hashed password, restored onto the entity's hidden field.
	PasswordHash string `json:"password_hash"`
	// Issuer is the issuer of the directory identity that created the account, restored onto the
	// entity's hidden field. A backup written before the field has none, and its accounts restore
	// with no stored identity.
	Issuer string `json:"issuer,omitempty"`
	// Subject is the subject of that identity, restored onto the entity's hidden field.
	Subject string `json:"subject,omitempty"`
}

// tokenDTO carries an API token with its hidden hash, restored onto the entity's hidden field. The
// Token entity hides its Hash from JSON, so the backup carries it explicitly, sealed inside the
// payload like every other secret.
type tokenDTO struct {
	auth.Token
	// Hash is the SHA-256 of the plaintext token, restored onto the entity's hidden field.
	Hash string `json:"hash"`
}

// Write gathers every control-plane object, seals it with the deployment key, and writes the backup
// envelope to w. It returns the object counts, or ErrDisabled when no encryption key is configured.
func Write(ctx context.Context, s Stores, sealer Sealer, w io.Writer) (Summary, error) {
	if sealer == nil || !sealer.Enabled() {
		return Summary{}, ErrDisabled
	}
	release := func() error { return nil }
	if s.Snapshot != nil {
		var err error
		if release, err = s.Snapshot.BeginReadSnapshot(ctx); err != nil {
			return Summary{}, fmt.Errorf("backup: begin read snapshot: %w", err)
		}
	}
	p, sum, err := gather(ctx, s)
	// Released before sealing, and its error fails the backup: a snapshot that broke mid-gather
	// means some tables were read outside it, and a backup that might be inconsistent must say so
	// rather than seal itself as though it were whole.
	if rerr := release(); rerr != nil {
		return Summary{}, fmt.Errorf("backup: %w", rerr)
	}
	if err != nil {
		return Summary{}, err
	}
	// Stamped before the payload is sealed, so the time is covered by the seal rather than sitting
	// editable in the header beside it.
	sum.CreatedAt = time.Now().UTC()
	p.CreatedAt = sum.CreatedAt
	raw, err := json.Marshal(p)
	if err != nil {
		return Summary{}, fmt.Errorf("backup: encode payload: %w", err)
	}
	if int64(len(raw)) > maxPayloadBytes {
		return Summary{}, fmt.Errorf("backup: %w: %d bytes against a limit of %d, so this file "+
			"could not be restored and was not written", ErrTooLarge, len(raw), maxPayloadBytes)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		return Summary{}, fmt.Errorf("backup: compress: %w", err)
	}
	if err := zw.Close(); err != nil {
		return Summary{}, fmt.Errorf("backup: compress: %w", err)
	}
	sealed, err := sealer.Seal(gz.String())
	if err != nil {
		return Summary{}, fmt.Errorf("backup: seal: %w", err)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(envelope{
		Format: Format, Version: Version, CreatedAt: sum.CreatedAt, Sealed: sealed,
	}); err != nil {
		return Summary{}, fmt.Errorf("backup: write: %w", err)
	}
	return sum, nil
}

// Read decrypts a backup from r and upserts every object into the stores by id, applying nothing
// until the whole payload has decrypted and decoded so a bad file cannot half-apply. It never deletes
// objects absent from the backup. It returns ErrDisabled without a key, ErrFormat for a foreign or
// unsupported file, and ErrOpen when the file will not decrypt with this deployment's key.
func Read(ctx context.Context, s Stores, sealer Sealer, r io.Reader) (Summary, error) {
	if sealer == nil || !sealer.Enabled() {
		return Summary{}, ErrDisabled
	}
	var env envelope
	if err := json.NewDecoder(r).Decode(&env); err != nil {
		return Summary{}, fmt.Errorf("%w: %v", ErrFormat, err)
	}
	if env.Format != Format {
		return Summary{}, fmt.Errorf("%w: wrong file format", ErrFormat)
	}
	if env.Version < oldestReadable || env.Version > Version {
		return Summary{}, fmt.Errorf("%w: unsupported version %d", ErrFormat, env.Version)
	}
	gzStr, err := sealer.Open(env.Sealed)
	if err != nil {
		return Summary{}, fmt.Errorf("%w: %v", ErrOpen, err)
	}
	zr, err := gzip.NewReader(strings.NewReader(gzStr))
	if err != nil {
		return Summary{}, fmt.Errorf("restore: decompress: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxPayloadBytes+1))
	if err != nil {
		return Summary{}, fmt.Errorf("restore: decompress: %w", err)
	}
	if int64(len(raw)) > maxPayloadBytes {
		return Summary{}, fmt.Errorf("restore: %w: the contents pass the limit of %d bytes",
			ErrTooLarge, maxPayloadBytes)
	}
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Summary{}, fmt.Errorf("restore: decode payload: %w", err)
	}
	// The header is held against the copy inside the seal. Only the inner one is authenticated, so
	// a header that disagrees means the file was edited around its own contents.
	if !p.CreatedAt.Equal(env.CreatedAt) {
		return Summary{}, fmt.Errorf("%w: the file says it was taken at %s and its sealed contents "+
			"say %s, so the header was changed after the backup was made",
			ErrFormat, env.CreatedAt.UTC().Format(time.RFC3339), p.CreatedAt.UTC().Format(time.RFC3339))
	}
	// Everything the file asks for is checked before anything is written. A restore is not atomic
	// across stores, and accounts are written early, so a file that fails partway through used to
	// leave the identity tables rewritten while reporting that nothing had been restored.
	if err := check(ctx, s, &p); err != nil {
		return Summary{}, err
	}
	// The check read the AWX bindings, and an import running beside the restore can bind one of
	// those ids before the restore does, which the restore learned only at its bind, after every
	// other object was written. Claimed here, the id refuses the restore with nothing written.
	release, err := claimAWXBindings(ctx, s.Templates, p.AWXBindings)
	if err != nil {
		return Summary{}, err
	}
	sum, err := apply(ctx, s, &p)
	// The counts come back even when it failed. Returning an empty summary told the operator that
	// nothing had happened at the exact moment something had.
	sum.CreatedAt = p.CreatedAt
	if err != nil {
		if sum.Templates < len(p.Templates) {
			// Stopped before its templates were restored, so the ids it claimed reach nothing.
			err = errors.Join(err, release(ctx))
		}
		return sum, err
	}
	return sum, nil
}

// gather reads every store and builds the payload plus the object counts.
func gather(ctx context.Context, s Stores) (*payload, Summary, error) {
	var p payload
	var sum Summary

	creds, err := s.Credentials.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list credentials: %w", err)
	}
	for _, c := range creds {
		p.Credentials = append(p.Credentials, credentialDTO{Credential: *c, Secret: c.Secret})
	}
	sum.Credentials = len(creds)

	if p.Projects, err = s.Projects.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list projects: %w", err)
	}
	sum.Projects = len(p.Projects)

	tpls, err := s.Templates.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list templates: %w", err)
	}
	for _, t := range tpls {
		dto := templateDTO{Template: *t, HostConfigKey: t.HostConfigKey}
		// Derived on read and never stored, so a backup does not carry it.
		dto.HostConfigKeySet = false
		p.Templates = append(p.Templates, dto)
	}
	sum.Templates = len(tpls)
	if p.AWXBindings, err = gatherAWXBindings(ctx, s.Templates); err != nil {
		return nil, sum, err
	}
	sum.AWXBindings = len(p.AWXBindings)

	invs, err := s.Inventories.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list inventories: %w", err)
	}
	for _, i := range invs {
		p.Inventories = append(p.Inventories, inventoryDTO{Inventory: *i, ContentConfig: i.ContentConfig})
	}
	sum.Inventories = len(invs)

	if p.InventorySources, err = s.InventorySources.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list inventory sources: %w", err)
	}
	sum.InventorySources = len(p.InventorySources)

	if p.Schedules, err = s.Schedules.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list schedules: %w", err)
	}
	sum.Schedules = len(p.Schedules)

	trigs, err := s.Triggers.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list triggers: %w", err)
	}
	for _, t := range trigs {
		p.Triggers = append(p.Triggers, triggerDTO{
			Trigger: *t, TokenHash: t.TokenHash, SigningSecret: t.SigningSecret,
		})
	}
	sum.Triggers = len(trigs)

	if s.Notifications != nil {
		targets, err := s.Notifications.List(ctx)
		if err != nil {
			return nil, sum, fmt.Errorf("backup: list notification targets: %w", err)
		}
		for _, n := range targets {
			attached, err := s.Notifications.Attachments(ctx, n.ID)
			if err != nil {
				return nil, sum, fmt.Errorf("backup: list notification attachments: %w", err)
			}
			p.Notifications = append(p.Notifications, notificationDTO{
				Notification: *n, SealedURL: n.SealedURL, SealedKey: n.SealedKey,
				Attachments: attached,
			})
			sum.NotificationAttachments += len(attached)
		}
		sum.Notifications = len(targets)
	}

	users, err := s.Users.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list users: %w", err)
	}
	for _, u := range users {
		p.Users = append(p.Users, userDTO{User: *u, PasswordHash: u.PasswordHash,
			Issuer: u.Issuer, Subject: u.Subject})
	}
	sum.Users = len(users)

	toks, err := s.Tokens.List(ctx)
	if err != nil {
		return nil, sum, fmt.Errorf("backup: list tokens: %w", err)
	}
	for _, t := range toks {
		p.Tokens = append(p.Tokens, tokenDTO{Token: *t, Hash: t.Hash})
	}
	sum.Tokens = len(toks)

	if p.Teams, err = s.Teams.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list teams: %w", err)
	}
	sum.Teams = len(p.Teams)

	if p.Orgs, err = s.Orgs.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list orgs: %w", err)
	}
	sum.Orgs = len(p.Orgs)

	if p.Grants, err = s.Grants.List(ctx); err != nil {
		return nil, sum, fmt.Errorf("backup: list grants: %w", err)
	}
	sum.Grants = len(p.Grants)

	if s.CredentialTypes != nil {
		if p.CredentialTypes, err = s.CredentialTypes.List(ctx); err != nil {
			return nil, sum, fmt.Errorf("backup: list credential types: %w", err)
		}
		sum.CredentialTypes = len(p.CredentialTypes)
	}

	// Policies are skipped when the install pins them from a file: that file is the source of truth,
	// the API refuses writes to them, and restoring a copy would put a second answer in the database.
	if s.Policies != nil {
		if p.Policies, err = s.Policies.List(ctx); err != nil {
			return nil, sum, fmt.Errorf("backup: list policies: %w", err)
		}
		sum.Policies = len(p.Policies)
	}

	// Membership is stored separately from the team and organization rows, so listing those alone
	// captured empty shells.
	for _, t := range p.Teams {
		members, err := s.Teams.Members(ctx, t.ID)
		if err != nil {
			return nil, sum, fmt.Errorf("backup: list members of team %s: %w", t.ID, err)
		}
		for _, uid := range members {
			p.TeamMembers = append(p.TeamMembers, teamMemberDTO{TeamID: t.ID, UserID: uid})
		}
	}
	for _, o := range p.Orgs {
		members, err := s.Orgs.Members(ctx, o.ID)
		if err != nil {
			return nil, sum, fmt.Errorf("backup: list members of organization %s: %w", o.ID, err)
		}
		for _, m := range members {
			p.OrgMembers = append(p.OrgMembers, orgMemberDTO{OrgID: o.ID, UserID: m.UserID, Role: m.Role})
		}
	}
	sum.Memberships = len(p.TeamMembers) + len(p.OrgMembers)

	return &p, sum, nil
}

// check verifies everything a restore would write before any of it is written.
//
// A restore is an upsert into a live database across several stores with no transaction around it,
// and accounts are written near the front. A file that failed partway left orgs, teams, and users
// rewritten, and the operator saw an error and a summary of zero. The realistic trigger is not
// exotic: usernames are unique but accounts are keyed by id, so a backup holding a username the
// target already uses under a different id aborts the restore after the identity tables are in.
//
// It also applies the validation every API path applies. Restore wrote straight to the stores, so a
// file could set a role no check recognizes, a grant naming nothing, or a profile link carrying a
// script URL. The role and grant cases fail closed, but the profile link is rendered as an anchor in
// the users page on the strength of the server having validated it.
func check(ctx context.Context, s Stores, p *payload) error {
	// Usernames already taken in the file itself. A username belongs to one account and both SQL
	// backends enforce that with a unique index, so a file carrying one twice passed the check
	// against the install and then failed on the second account's insert, which is the partway
	// failure this function exists to prevent: orgs, teams, and the earlier accounts are in by then.
	byUsername := make(map[string]string, len(p.Users))
	for i := range p.Users {
		// Point at the payload element so NormalizeProfile mutates the value that apply then stores.
		// Copying it here normalized a throwaway and let the raw, un-normalized profile reach the
		// store, so the value that passed validation was not the value kept. check runs before apply
		// on the same payload, and Read discards the payload on any check error, so no partly
		// normalized state is ever stored.
		acct := &p.Users[i].User
		if !user.ValidRole(acct.Role) {
			return fmt.Errorf("%w: user %s has role %q, which is not a role", ErrFormat,
				acct.ID, acct.Role)
		}
		if err := acct.NormalizeProfile(); err != nil {
			return fmt.Errorf("%w: user %s: %v", ErrFormat, acct.ID, err)
		}
		// A username belongs to one account. Restoring one that the target already uses under a
		// different id fails at the unique index, and by then the identity tables are written.
		existing, err := s.Users.FindByUsername(ctx, acct.Username)
		switch {
		case errors.Is(err, user.ErrNotFound):
		case err != nil:
			return fmt.Errorf("restore: check user %s: %w", acct.ID, err)
		case existing.ID != acct.ID:
			return fmt.Errorf("%w: this backup holds an account named %q with id %s, and this "+
				"install already has one with that name under id %s, so restoring would collide",
				ErrFormat, acct.Username, acct.ID, existing.ID)
		}
		if first, dup := byUsername[acct.Username]; dup {
			return fmt.Errorf("%w: this backup holds two accounts named %q, under ids %s and %s, "+
				"and a username belongs to one account, so restoring would collide",
				ErrFormat, acct.Username, first, acct.ID)
		}
		byUsername[acct.Username] = acct.ID
	}
	for _, m := range p.OrgMembers {
		// The organization handler checks the role before it adds a member. Restore wrote the
		// membership straight through, so a file could store a role no path would ever accept and
		// have it listed back as that account's role in the organization.
		if !org.ValidRole(m.Role) {
			return fmt.Errorf("%w: %s holds role %q in organization %s, which is not a role",
				ErrFormat, m.UserID, m.Role, m.OrgID)
		}
	}
	// Policies are validated the way every other path that writes one validates them. A rule naming
	// a vocabulary this build does not know matches no run at all, so restoring it puts an inert
	// gate in the database, counts it in the summary as recovered, and lets every change the rule
	// was written to hold run unapproved while the operator reads a healthy recovery.
	for _, pol := range p.Policies {
		// A Rego policy lives in the policy file, never in the database, so a backup carrying one
		// was not written by this product and is refused before anything is restored.
		if pol.Rego != nil {
			return fmt.Errorf("%w: policy %s (%s): %v", ErrFormat, pol.ID, pol.Name,
				policy.ErrRegoNotStored)
		}
		if err := pol.Validate(); err != nil {
			return fmt.Errorf("%w: policy %s (%s): %v", ErrFormat, pol.ID, pol.Name, err)
		}
	}
	for _, pr := range p.Projects {
		if err := project.ValidateApprovalMaxAge(pr.ApprovalMaxAgeHours); err != nil {
			return fmt.Errorf("%w: project %s (%s): %v", ErrFormat, pr.ID, pr.Name, err)
		}
	}
	for _, g := range p.Grants {
		switch {
		case !grant.ValidSubject(g.Subject):
			return fmt.Errorf("%w: grant %s names subject %q, which is not one", ErrFormat,
				g.ID, g.Subject)
		case !grant.ValidObject(g.Object):
			return fmt.Errorf("%w: grant %s names object %q, which is not one", ErrFormat,
				g.ID, g.Object)
		case !grant.ValidAccess(g.Access):
			return fmt.Errorf("%w: grant %s grants %q, which is not an access level", ErrFormat,
				g.ID, g.Access)
		}
	}
	return checkAWXBindings(ctx, s.Templates, p.AWXBindings)
}

// apply upserts every object in the payload and reports the counts. Identity and access objects are
// written first so later objects that reference an org resolve against a present owner. Each counter
// is raised as its object is saved, not after the store's loop finishes, so a failure partway through
// returns the true number written rather than zero for rows already committed.
func apply(ctx context.Context, s Stores, p *payload) (Summary, error) {
	var sum Summary
	// One clock reading for the whole restore, so every schedule recomputes against the same instant.
	now := time.Now()

	for _, o := range p.Orgs {
		if err := s.Orgs.Save(ctx, o); err != nil {
			return sum, fmt.Errorf("restore: save org %s: %w", o.ID, err)
		}
		sum.Orgs++
	}

	for _, t := range p.Teams {
		if err := s.Teams.Save(ctx, t); err != nil {
			return sum, fmt.Errorf("restore: save team %s: %w", t.ID, err)
		}
		sum.Teams++
	}

	for _, u := range p.Users {
		acct := u.User
		acct.PasswordHash = u.PasswordHash
		acct.Issuer = u.Issuer
		acct.Subject = u.Subject
		if err := s.Users.Save(ctx, &acct); err != nil {
			return sum, fmt.Errorf("restore: save user %s: %w", acct.ID, err)
		}
		sum.Users++
	}

	// Tokens reference a user, so they are restored after the users that own them.
	for _, t := range p.Tokens {
		tok := t.Token
		tok.Hash = t.Hash
		if err := s.Tokens.Save(ctx, &tok); err != nil {
			return sum, fmt.Errorf("restore: save token %s: %w", tok.ID, err)
		}
		sum.Tokens++
	}

	// Credential types come before the credentials that name them.
	if s.CredentialTypes != nil {
		for _, ct := range p.CredentialTypes {
			if err := s.CredentialTypes.Save(ctx, ct); err != nil {
				return sum, fmt.Errorf("restore: save credential type %s: %w", ct.ID, err)
			}
			sum.CredentialTypes++
		}
	}

	for _, g := range p.Grants {
		if err := s.Grants.Save(ctx, g); err != nil {
			return sum, fmt.Errorf("restore: save grant %s: %w", g.ID, err)
		}
		sum.Grants++
	}

	// Memberships come after the users, teams, and organizations they join, since they reference all
	// three.
	for _, m := range p.TeamMembers {
		if err := s.Teams.AddMember(ctx, m.TeamID, m.UserID); err != nil {
			return sum, fmt.Errorf("restore: add %s to team %s: %w", m.UserID, m.TeamID, err)
		}
		sum.Memberships++
	}
	for _, m := range p.OrgMembers {
		if err := s.Orgs.AddMember(ctx, m.OrgID, m.UserID, m.Role); err != nil {
			return sum, fmt.Errorf("restore: add %s to organization %s: %w", m.UserID, m.OrgID, err)
		}
		sum.Memberships++
	}

	// Policies last among the access objects, and only when this install manages them in the
	// database. A restore that silently dropped them left every gated change running unapproved.
	//
	// No license check runs here, and that is a decision rather than a gap. A backup is this
	// install's own history, and a lapsed license must take nothing, so a Team install restoring
	// after a lapse keeps the rules it wrote. The license is asked where the rules are evaluated
	// instead: a rule this install's license never covered, restored here or written into the
	// database by hand, holds the runs its free criteria cover and does nothing it did not pay for.
	if s.Policies != nil {
		for _, pol := range p.Policies {
			if err := s.Policies.Save(ctx, pol); err != nil {
				return sum, fmt.Errorf("restore: save policy %s: %w", pol.ID, err)
			}
			sum.Policies++
		}
	}

	for _, pr := range p.Projects {
		if err := s.Projects.Save(ctx, pr); err != nil {
			return sum, fmt.Errorf("restore: save project %s: %w", pr.ID, err)
		}
		sum.Projects++
	}

	for _, c := range p.Credentials {
		cred := c.Credential
		cred.Secret = c.Secret
		if err := s.Credentials.Save(ctx, &cred); err != nil {
			return sum, fmt.Errorf("restore: save credential %s: %w", cred.ID, err)
		}
		sum.Credentials++
	}

	for _, i := range p.Inventories {
		inv := i.Inventory
		inv.ContentConfig = i.ContentConfig
		if err := s.Inventories.Save(ctx, &inv); err != nil {
			return sum, fmt.Errorf("restore: save inventory %s: %w", inv.ID, err)
		}
		sum.Inventories++
	}

	for _, src := range p.InventorySources {
		if err := s.InventorySources.Save(ctx, src); err != nil {
			return sum, fmt.Errorf("restore: save inventory source %s: %w", src.ID, err)
		}
		sum.InventorySources++
	}

	for _, dto := range p.Templates {
		t := dto.Template
		t.HostConfigKey = dto.HostConfigKey
		if err := s.Templates.Save(ctx, &t); err != nil {
			return sum, fmt.Errorf("restore: save template %s: %w", t.ID, err)
		}
		sum.Templates++
	}
	n, err := applyAWXBindings(ctx, s.Templates, p.AWXBindings)
	sum.AWXBindings += n
	if err != nil {
		return sum, err
	}

	for _, sc := range p.Schedules {
		// The next fire time is recomputed from the cron rather than restored as it was written.
		//
		// The scheduler reads any next-run time that is not in the future as due, so a backup taken
		// yesterday restored today made every enabled schedule due at once: the restore finished and
		// the whole estate's nightly work fired together, against an install somebody was still
		// bringing up. Missed occurrences are skipped the way cron skips them, so the schedule
		// resumes on its own cadence instead of catching up.
		restored := *sc
		// A schedule an earlier release backed up may name no zone. This release reads one in
		// schedule.UnnamedZone, which is also what opening the store writes onto such a row, so the
		// restore writes it now, before the next fire is worked out, rather than leaving every
		// server to read the restored row in a zone of its own.
		restored.PinZone(schedule.UnnamedZone)
		if restored.Enabled {
			if next, err := restored.NextFire(now); err == nil {
				restored.NextRunAt = &next
			} else {
				// A cadence that can never come due was already broken before the backup. It is
				// restored without a fire time, which the scheduler skips, rather than with a stale
				// one that would fire it immediately.
				restored.NextRunAt = nil
			}
		}
		if err := s.Schedules.Save(ctx, &restored); err != nil {
			return sum, fmt.Errorf("restore: save schedule %s: %w", sc.ID, err)
		}
		sum.Schedules++
	}

	for _, t := range p.Triggers {
		trig := t.Trigger
		trig.TokenHash = t.TokenHash
		trig.SigningSecret = t.SigningSecret
		if err := s.Triggers.Save(ctx, &trig); err != nil {
			return sum, fmt.Errorf("restore: save trigger %s: %w", trig.ID, err)
		}
		sum.Triggers++
	}

	// Targets come after every object they can be attached to, and each target's attachments right
	// after it. A backup holding targets restored into stores with nowhere to put them is refused
	// rather than reported as a clean restore that dropped them.
	if len(p.Notifications) > 0 && s.Notifications == nil {
		return sum, fmt.Errorf("restore: %d notification targets and nowhere to restore them",
			len(p.Notifications))
	}
	for _, d := range p.Notifications {
		n := d.Notification
		n.SealedURL, n.SealedKey = d.SealedURL, d.SealedKey
		if err := s.Notifications.Save(ctx, &n); err != nil {
			return sum, fmt.Errorf("restore: save notification target %s: %w", n.ID, err)
		}
		sum.Notifications++
		for _, a := range d.Attachments {
			err := s.Notifications.Attach(ctx, a)
			if err != nil && !errors.Is(err, notification.ErrDuplicate) {
				return sum, fmt.Errorf("restore: save notification attachment %s: %w", a.ID, err)
			}
			sum.NotificationAttachments++
		}
	}

	return sum, nil
}

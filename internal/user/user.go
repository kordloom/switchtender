// Package user holds accounts and roles. A user owns API tokens; a token authenticates as its
// user and carries the user's role, which the API gate enforces per route.
package user

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Role names a user's permission level.
type Role string

const (
	// RoleAdmin manages everything, including users, tokens, credentials, and projects.
	RoleAdmin Role = "admin"
	// RoleOperator launches, cancels, and retries work, and reads everything.
	RoleOperator Role = "operator"
	// RoleViewer reads everything and changes nothing.
	RoleViewer Role = "viewer"
)

// AgentRole returns the role an agent token carries when it is bound to an account holding role:
// admin is lowered to operator, and every lower role is unchanged. An agent may launch and propose
// work but must not manage identity, access, or secrets, or approve its own held run, all of which
// are admin.
func AgentRole(role Role) Role {
	if role == RoleAdmin {
		return RoleOperator
	}
	return role
}

var (
	// ErrNotFound is returned when a user does not exist in the store.
	ErrNotFound = errors.New("user not found")
	// ErrBadRole is returned when a role is not recognized.
	ErrBadRole = errors.New("unknown role")
	// ErrBadCredentials is returned when a username and password pair does not authenticate.
	ErrBadCredentials = errors.New("bad credentials")
	// ErrBadProfile is returned when a profile field is unusable: too long, or a link that is not an
	// ordinary web address.
	ErrBadProfile = errors.New("invalid profile field")
	// ErrUsernameTooLong is returned when a username is longer than MaxUsernameBytes.
	ErrUsernameTooLong = errors.New("username too long")
	// ErrPasswordTooLong is returned when a password is longer than MaxPasswordBytes, which bcrypt
	// refuses rather than hashing.
	ErrPasswordTooLong = fmt.Errorf("password is longer than %d bytes, the most a password hash "+
		"takes; use a shorter passphrase", MaxPasswordBytes)
)

// MaxUsernameBytes bounds a username. A username is stored under a unique index and is the actor
// every run and audit entry the account makes is indexed by, and PostgreSQL refuses an index entry
// past about 2.7 kilobytes. A longer name that did not compress, from an administrator or from a
// directory's claim, created an account that could not be saved or one whose every action the audit
// trail then refused. An email address, the longest name a directory sends, is at most 254 bytes.
const MaxUsernameBytes = 255

// CheckUsername returns ErrUsernameTooLong, stating the limit, for a username longer than
// MaxUsernameBytes.
func CheckUsername(username string) error {
	if len(username) > MaxUsernameBytes {
		return fmt.Errorf("%w: a username may be at most %d bytes, and this one is %d",
			ErrUsernameTooLong, MaxUsernameBytes, len(username))
	}
	return nil
}

// Profile field bounds. They are generous for real names, addresses, and notes, and exist so an
// account cannot be used to store unbounded text in a column an admin page renders.
const (
	// maxProfileField bounds a single-line profile value such as a name, address, or link.
	maxProfileField = 320
	// maxNotes bounds the free-text note on an account.
	maxNotes = 2000
	// maxLinks bounds how many addresses one account may carry.
	maxLinks = 8
)

// NormalizeProfile trims the profile fields, drops blank links, and checks what is left. It rejects a
// link that is not http or https: profile links are rendered as anchors in the admin UI, so allowing
// another scheme would let an account with edit rights plant a javascript: or data: URL for the next
// admin to click. Personal fields are never logged, so a rejection names the field and not its value.
func (u *User) NormalizeProfile() error {
	u.FullName = strings.TrimSpace(u.FullName)
	u.Email = strings.TrimSpace(u.Email)
	u.Phone = strings.TrimSpace(u.Phone)
	u.Title = strings.TrimSpace(u.Title)
	u.Notes = strings.TrimSpace(u.Notes)
	for name, value := range map[string]string{
		"full_name": u.FullName, "email": u.Email, "phone": u.Phone, "title": u.Title,
	} {
		if len(value) > maxProfileField {
			return fmt.Errorf("%w: %s is longer than %d characters", ErrBadProfile, name, maxProfileField)
		}
	}
	if u.Email != "" && !strings.Contains(u.Email, "@") {
		return fmt.Errorf("%w: email needs an @", ErrBadProfile)
	}
	if len(u.Notes) > maxNotes {
		return fmt.Errorf("%w: notes is longer than %d characters", ErrBadProfile, maxNotes)
	}
	links := make([]string, 0, len(u.Links))
	for _, link := range u.Links {
		link = strings.TrimSpace(link)
		if link == "" {
			continue
		}
		if len(link) > maxProfileField {
			return fmt.Errorf("%w: a link is longer than %d characters", ErrBadProfile, maxProfileField)
		}
		parsed, err := url.Parse(link)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("%w: a link must be an http or https address", ErrBadProfile)
		}
		links = append(links, link)
	}
	if len(links) > maxLinks {
		return fmt.Errorf("%w: more than %d links", ErrBadProfile, maxLinks)
	}
	if len(links) == 0 {
		links = nil
	}
	u.Links = links
	return nil
}

// ValidRole reports whether r names a supported role.
func ValidRole(r Role) bool {
	return r == RoleAdmin || r == RoleOperator || r == RoleViewer
}

// User is one account. The password hash never serializes to JSON. The profile fields carry who the
// account belongs to and how to reach them, which is what an on-call rotation and an access review
// both need and a username alone cannot answer. All of them are optional, so an account created by
// the CLI or provisioned over single sign-on stays valid with none of them set.
type User struct {
	// ID is the unique user identifier.
	ID string `json:"id"`
	// Username is the unique sign in name.
	Username string `json:"username"`
	// PasswordHash is the bcrypt hash of the password.
	PasswordHash string `json:"-"`
	// Role is the user's permission level.
	Role Role `json:"role"`
	// FullName is the person's name as they write it, for display beside the username.
	FullName string `json:"full_name,omitempty"`
	// Email is the address to reach the account, and the target a notification routed to a person
	// resolves to.
	Email string `json:"email,omitempty"`
	// Phone is a contact number for the account, for an escalation that cannot wait on email.
	Phone string `json:"phone,omitempty"`
	// Title is what the person does, for example Platform Engineer. It is descriptive only and
	// carries no permission of its own; Role decides what the account may do.
	Title string `json:"title,omitempty"`
	// Links are addresses that say more about the account: a directory entry, an on-call schedule,
	// a chat handle.
	Links []string `json:"links,omitempty"`
	// Notes is free text about the account, such as why it exists or when it should be reviewed.
	Notes string `json:"notes,omitempty"`
	// Source names what created the account: empty or "local" for one an administrator made, or the
	// directory that provisioned it, such as "ldap", "jwt", or "saml".
	//
	// It exists so a directory identity cannot quietly take over an account it did not create. The
	// provisioning path matched on username alone, so an identity provider asserting the username of
	// a local administrator was handed that administrator's account and role. That is safe on the
	// defaults, where the username comes from a subject or a directory search, and it is account
	// takeover the moment an operator points the username claim at an email attribute against an
	// issuer that lets a user assert their own address.
	Source string `json:"source,omitempty"`
	// Issuer is the issuer of the directory identity that created the account, empty for an account
	// an administrator made or one made before the field existed.
	//
	// It and Subject exist because an address can be reassigned to another person and the pair
	// cannot: an identity provider guarantees an issuer and subject name one identity for good. A
	// returning sign-in is matched on the pair, so a provider that never vouches for an address still
	// signs the same person in, and a different identity asserting the same name does not. Neither
	// field serializes to JSON, so no response shows them and no request body sets them.
	Issuer string `json:"-"`
	// Subject is the subject of the directory identity that created the account, empty for an
	// account an administrator made or one made before the field existed. See Issuer.
	Subject string `json:"-"`
	// CreatedAt is when the user was created.
	CreatedAt time.Time `json:"created_at"`
}

// Store persists users. Implementations must be safe for concurrent use.
type Store interface {
	// Save inserts or replaces the user identified by u.ID.
	Save(ctx context.Context, u *User) error
	// Update changes an existing user's username, role, and password hash, preserving the creation
	// time, or returns ErrNotFound.
	Update(ctx context.Context, u *User) error
	// Get returns the user with the given id, or ErrNotFound.
	Get(ctx context.Context, id string) (*User, error)
	// FindByUsername returns the user with the given username, or ErrNotFound.
	FindByUsername(ctx context.Context, username string) (*User, error)
	// List returns all users ordered by creation time, oldest first.
	List(ctx context.Context) ([]*User, error)
	// Delete removes the user with the given id, or returns ErrNotFound.
	Delete(ctx context.Context, id string) error
	// DeleteUnlessLastAdmin removes the user with the given id unless doing so would leave the
	// install with no administrator, reporting whether it removed them.
	//
	// Counting the admins and then deleting is two statements, and between them another request can
	// pass the same count. Two concurrent deletes of the last two admins both saw a survivor and
	// both went through, leaving an install with nobody who can reach an admin-gated route and no
	// way back in except a shell on the host.
	//
	// Folding the count into the statement is necessary and not sufficient. The two deletes target
	// different rows, so they never contend for a row lock, and on a backend where readers do not
	// block writers each predicate reads its own snapshot and still sees the other administrator.
	// Measured on Postgres, that let 291 of 300 concurrent pairs empty the install. An implementation
	// has to serialize these against each other by whatever means its engine provides; the shared
	// contract tests it concurrently rather than taking the claim on trust.
	DeleteUnlessLastAdmin(ctx context.Context, id string) (bool, error)
	// UpdateUnlessLastAdmin applies Update unless it would demote the only administrator, reporting
	// whether it applied. It exists for the same reason as DeleteUnlessLastAdmin: demoting is the
	// other way to reach zero admins.
	UpdateUnlessLastAdmin(ctx context.Context, u *User) (bool, error)
}

// MaxPasswordBytes is the longest password bcrypt hashes. A longer one was refused deep in the hash
// and surfaced as a server error, so it is checked first and named.
const MaxPasswordBytes = 72

// hashPassword checks password's length and hashes it.
func hashPassword(password string) ([]byte, error) {
	if len(password) > MaxPasswordBytes {
		return nil, ErrPasswordTooLong
	}
	return bcrypt.GenerateFromPassword([]byte(password), passwordCost())
}

// New builds a user with a freshly hashed password.
func New(username, password string, role Role) (*User, error) {
	if !ValidRole(role) {
		return nil, ErrBadRole
	}
	if err := CheckUsername(username); err != nil {
		return nil, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	return &User{
		ID:           "user_" + hex.EncodeToString(b[:]),
		Username:     username,
		PasswordHash: string(hash),
		Role:         role,
		CreatedAt:    time.Now(),
	}, nil
}

// SetPassword replaces the user's password with a freshly hashed one.
func (u *User) SetPassword(password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	u.PasswordHash = string(hash)
	return nil
}

// Guard checks sign-ins against a store. An unknown username costs the same comparison a known one
// does, so response time does not reveal which usernames exist.
type Guard struct {
	// dummy is the hash an unknown username is compared against, made at the guard's cost.
	dummy []byte
}

// NewGuard returns a Guard whose stand-in comparison runs at the given bcrypt cost. The cost must
// match the cost the install hashes passwords at, or the stand-in is distinguishable from the real
// comparison.
func NewGuard(cost int) (*Guard, error) {
	dummy, err := bcrypt.GenerateFromPassword([]byte("unused"), cost)
	if err != nil {
		return nil, err
	}
	return &Guard{dummy: dummy}, nil
}

// Cost returns the bcrypt cost the guard's stand-in comparison runs at.
func (g *Guard) Cost() int {
	cost, err := bcrypt.Cost(g.dummy)
	if err != nil {
		return 0
	}
	return cost
}

var (
	// costMu guards hashCost and guardBuilt.
	costMu sync.Mutex
	// hashCost is the bcrypt cost New and SetPassword hash at and DefaultGuard compares at.
	hashCost = bcrypt.DefaultCost
	// guardBuilt records that DefaultGuard has read hashCost, after which it never changes.
	guardBuilt bool
)

// passwordCost returns the bcrypt cost New and SetPassword hash at.
func passwordCost() int {
	costMu.Lock()
	defer costMu.Unlock()
	return hashCost
}

// UseMinCostForTests lowers the cost New and SetPassword hash at, and DefaultGuard compares at, to
// bcrypt.MinCost. At the default cost one hash takes most of a second under the race detector, and a
// test package that builds accounts by the hundred spends most of its time there. Such a package
// calls it from TestMain before m.Run.
//
// It panics outside a test binary, so no production binary can lower the cost. It also panics once
// DefaultGuard is built, because a stand-in comparison at the default cost over accounts hashed at
// the minimum would tell a missing username from a real one by time. Both checks run before
// anything is written.
func UseMinCostForTests() {
	if !testing.Testing() {
		panic("user: UseMinCostForTests called outside a test binary")
	}
	costMu.Lock()
	defer costMu.Unlock()
	if guardBuilt {
		panic("user: UseMinCostForTests called after DefaultGuard was built")
	}
	hashCost = bcrypt.MinCost
}

// DefaultGuard returns the Guard for passwords hashed at the cost New and SetPassword use.
var DefaultGuard = sync.OnceValue(func() *Guard {
	costMu.Lock()
	guardBuilt = true
	cost := hashCost
	costMu.Unlock()
	g, err := NewGuard(cost)
	if err != nil {
		panic("user: default sign-in guard: " + err.Error())
	}
	return g
})

// Authenticate checks a username and password against the store and returns the user.
func (g *Guard) Authenticate(ctx context.Context, store Store, username, password string) (*User, error) {
	u, err := store.FindByUsername(ctx, username)
	if err != nil {
		// Burn comparable time so a missing user is indistinguishable from a wrong password.
		_ = bcrypt.CompareHashAndPassword(g.dummy, []byte(password))
		return nil, ErrBadCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return nil, ErrBadCredentials
	}
	return u, nil
}

// Authenticate checks a username and password against the store with the default Guard.
func Authenticate(ctx context.Context, store Store, username, password string) (*User, error) {
	return DefaultGuard().Authenticate(ctx, store, username, password)
}

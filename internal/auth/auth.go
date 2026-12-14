// Package auth holds API token authentication: opaque bearer tokens whose hashes persist in the
// store. The plaintext token is shown once at creation and never stored or logged.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// tokenPrefix marks SwitchTender API tokens so leaked strings are recognizable in scanners.
const tokenPrefix = "swt_"

// ErrNotFound is returned when a token does not exist in the store.
var ErrNotFound = errors.New("token not found")

// ErrNameTooLong is returned when a token's name is longer than MaxNameBytes.
var ErrNameTooLong = errors.New("token name too long")

// MaxNameBytes bounds a token's name. The name is the actor every run and audit entry the token
// makes is recorded and indexed under, and PostgreSQL refuses an index entry past about 2.7
// kilobytes, so a token minted with a longer name that did not compress had every change it asked
// for refused, because the audit trail could not record it. A label such as ci or deploy-bot is a
// few bytes.
const MaxNameBytes = 255

// Token is one API token's stored form. The secret itself never persists, only its hash.
type Token struct {
	// ID is the unique token identifier.
	ID string `json:"id"`
	// Name labels the token for humans, for example ci or laptop.
	Name string `json:"name"`
	// UserID names the account the token authenticates as. Empty means an unscoped token from
	// the command line, which carries admin rights.
	UserID string `json:"user_id,omitempty"`
	// Kind declares what holds the token. Empty means a person. KindAgent marks a token issued to an
	// AI agent: the chain records its actions under that identity, and the token is capped so it
	// cannot manage identity, access, or secrets no matter what account it is bound to. The kind is
	// set when the token is minted and observed, never guessed from how a request looks.
	Kind string `json:"kind,omitempty"`
	// CreatedBy names who minted the token, recorded when it is minted and never changed: the API
	// caller as the audit chain names it, or the host account behind the command line. It is what
	// tells apart the account an agent is bound to from whoever provisioned the agent, which differ
	// when an organization admin issues agents on behalf of other people. Empty on a token minted
	// before issuers were recorded.
	CreatedBy string `json:"created_by,omitempty"`
	// CreatedByType is how the minting caller authenticated, in the audit chain's vocabulary:
	// session, token, or cli. Empty when CreatedBy is.
	CreatedByType string `json:"created_by_type,omitempty"`
	// Hash is the hex encoded SHA-256 of the plaintext token.
	Hash string `json:"-"`
	// CreatedAt is when the token was created.
	CreatedAt time.Time `json:"created_at"`
	// LastUsedAt is when the token last authenticated a request.
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	// ExpiresAt is when the token stops working. Nil means it never expires.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

const (
	// KindAgent marks a token held by an AI agent rather than a person. An empty kind is a person
	// holding a token they minted, such as one on a laptop or in a scheduled job.
	KindAgent = "agent"
	// KindSession marks a token minted by an interactive sign-in, at the password form or through
	// single sign-on. It is the difference between a person at a keyboard and a scripted call, which
	// the chain has to record rather than infer, and it is what a sign out revokes.
	KindSession = "session"
)

// Expired reports whether the token is past its expiry.
func (t *Token) Expired(now time.Time) bool {
	return t.ExpiresAt != nil && now.After(*t.ExpiresAt)
}

// IsAgent reports whether the token was issued to an agent.
func (t *Token) IsAgent() bool {
	return t.Kind == KindAgent
}

// IsSession reports whether the token came from an interactive sign-in.
func (t *Token) IsSession() bool {
	return t.Kind == KindSession
}

// Store persists API tokens. Implementations must be safe for concurrent use.
type Store interface {
	// Save inserts or replaces the token identified by t.ID.
	Save(ctx context.Context, t *Token) error
	// List returns all tokens ordered by creation time, oldest first.
	List(ctx context.Context) ([]*Token, error)
	// Touch records that a token authenticated a request, at the given time. It updates an existing
	// row and never creates one, so a token revoked while a touch was in flight stays revoked. It
	// reports no error when the token is gone, because a touch is a note about a request that already
	// happened rather than a change anyone is waiting on.
	Touch(ctx context.Context, id string, at time.Time) error
	// Delete removes the token with the given id, or returns ErrNotFound.
	Delete(ctx context.Context, id string) error
	// DeleteSessions removes every session token bound to the account userID except the one with
	// id keepID, which may be empty to keep none, and returns how many it removed. Tokens of any
	// other kind are left alone. An empty userID removes nothing, since no session is unbound.
	DeleteSessions(ctx context.Context, userID, keepID string) (int, error)
	// FindByHash returns the token with the given hash, or ErrNotFound.
	FindByHash(ctx context.Context, hash string) (*Token, error)
	// Count returns how many tokens exist, deciding whether authentication is enforced.
	Count(ctx context.Context) (int, error)
}

// New mints a token: the plaintext to hand to the caller exactly once, and the stored record.
func New(name string) (string, *Token, error) {
	if len(name) > MaxNameBytes {
		return "", nil, fmt.Errorf("%w: a token name may be at most %d bytes, and this one is %d",
			ErrNameTooLong, MaxNameBytes, len(name))
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", nil, err
	}
	plain := tokenPrefix + hex.EncodeToString(b[:])
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", nil, err
	}
	return plain, &Token{
		ID:        "tok_" + hex.EncodeToString(id[:]),
		Name:      name,
		Hash:      HashToken(plain),
		CreatedAt: time.Now(),
	}, nil
}

// HashToken returns the hex encoded SHA-256 of a plaintext token. Comparing hashes of fixed
// length stands in for constant-time comparison of secrets.
func HashToken(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// FromHeader extracts the bearer token from an Authorization header value, empty when absent.
func FromHeader(header string) string {
	const scheme = "Bearer "
	if len(header) > len(scheme) && strings.EqualFold(header[:len(scheme)], scheme) {
		return strings.TrimSpace(header[len(scheme):])
	}
	return ""
}

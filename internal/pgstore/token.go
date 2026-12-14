package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kordloom/switchtender/internal/auth"
	"github.com/kordloom/switchtender/internal/sqlutil"
)

// tokenColumns is the shared select list for token reads.
const tokenColumns = `id, name, hash, user_id, created_at, last_used_at, expires_at, kind,
	created_by, created_by_type`

// tokenStore is an auth.Store backed by the shared SQLite database.
type tokenStore struct {
	// db is the open database handle shared with the run store.
	db *sql.DB
}

// Save inserts or replaces the token.
func (s *tokenStore) Save(ctx context.Context, t *auth.Token) error {
	const q = `
INSERT INTO tokens (id, name, hash, user_id, created_at, last_used_at, expires_at, kind,
	created_by, created_by_type)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT(id) DO UPDATE SET
	name=excluded.name, hash=excluded.hash, user_id=excluded.user_id,
	created_at=excluded.created_at, last_used_at=excluded.last_used_at,
	expires_at=excluded.expires_at, kind=excluded.kind,
	created_by=excluded.created_by, created_by_type=excluded.created_by_type`
	_, err := s.db.ExecContext(ctx, q,
		t.ID, t.Name, t.Hash, t.UserID, sqlutil.FormatTime(t.CreatedAt), sqlutil.NullTime(t.LastUsedAt),
		sqlutil.NullTime(t.ExpiresAt), t.Kind, t.CreatedBy, t.CreatedByType)
	if err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	return nil
}

// List returns all tokens ordered by creation time, oldest first.
func (s *tokenStore) List(ctx context.Context) ([]*auth.Token, error) {
	const q = "SELECT " + tokenColumns + " FROM tokens ORDER BY rtrim(created_at, 'Z') COLLATE \"C\", id COLLATE \"C\""
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*auth.Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, fmt.Errorf("list tokens: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	return out, nil
}

// Delete removes the token with the given id, or returns auth.ErrNotFound.
func (s *tokenStore) Delete(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM tokens WHERE id=$1", id)
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	if n == 0 {
		return auth.ErrNotFound
	}
	return nil
}

// DeleteSessions removes the session tokens of userID other than keepID and returns how many.
func (s *tokenStore) DeleteSessions(ctx context.Context, userID, keepID string) (int, error) {
	if userID == "" {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM tokens WHERE user_id=$1 AND kind=$2 AND id<>$3",
		userID, auth.KindSession, keepID)
	if err != nil {
		return 0, fmt.Errorf("delete sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete sessions: %w", err)
	}
	return int(n), nil
}

// FindByHash returns the token with the given hash, or auth.ErrNotFound.
func (s *tokenStore) FindByHash(ctx context.Context, hash string) (*auth.Token, error) {
	const q = "SELECT " + tokenColumns + " FROM tokens WHERE hash=$1"
	t, err := scanToken(s.db.QueryRowContext(ctx, q, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find token: %w", err)
	}
	return t, nil
}

// Count returns how many tokens exist.
func (s *tokenStore) Count(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tokens").Scan(&n); err != nil {
		return 0, fmt.Errorf("count tokens: %w", err)
	}
	return n, nil
}

// scanToken reads one token row from a scanner.
func scanToken(sc scanner) (*auth.Token, error) {
	var (
		t        auth.Token
		created  string
		lastUsed sql.NullString
		expires  sql.NullString
	)
	if err := sc.Scan(&t.ID, &t.Name, &t.Hash, &t.UserID, &created, &lastUsed, &expires, &t.Kind,
		&t.CreatedBy, &t.CreatedByType); err != nil {
		return nil, err
	}
	at, err := sqlutil.ParseTime(created)
	if err != nil {
		return nil, err
	}
	t.CreatedAt = at
	if t.LastUsedAt, err = sqlutil.ParseNullTime(lastUsed); err != nil {
		return nil, err
	}
	if t.ExpiresAt, err = sqlutil.ParseNullTime(expires); err != nil {
		return nil, err
	}
	return &t, nil
}

// Touch records a token's last use with an update that cannot insert, so a token revoked while a
// touch was in flight is not brought back by it. A missing row is not an error: the note is about a
// request that already happened.
func (s *tokenStore) Touch(ctx context.Context, id string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx,
		"UPDATE tokens SET last_used_at=$1 WHERE id=$2", sqlutil.FormatTime(at), id); err != nil {
		return fmt.Errorf("touch token: %w", err)
	}
	return nil
}

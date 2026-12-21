package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/sqlutil"
)

// projectColumns is the shared select list for project reads.
const projectColumns = `id, name, repo_url, branch, credential_id, install_deps, image, pull_credential_id, org_id, approval_max_age_hours, created_at`

// projectStore is a project.Store backed by the shared SQLite database.
type projectStore struct {
	// db is the open database handle shared with the run store.
	db *sql.DB
}

// Save inserts or replaces the project.
func (s *projectStore) Save(ctx context.Context, p *project.Project) error {
	const q = `
INSERT INTO projects
	(id, name, repo_url, branch, credential_id, install_deps, image, pull_credential_id, org_id, approval_max_age_hours, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT(id) DO UPDATE SET
	name=excluded.name, repo_url=excluded.repo_url, branch=excluded.branch,
	credential_id=excluded.credential_id, install_deps=excluded.install_deps,
	image=excluded.image, pull_credential_id=excluded.pull_credential_id,
	org_id=excluded.org_id, approval_max_age_hours=excluded.approval_max_age_hours,
	created_at=excluded.created_at`
	_, err := s.db.ExecContext(ctx, q,
		p.ID, p.Name, p.RepoURL, p.Branch, p.CredentialID,
		sqlutil.BoolToInt(p.InstallDeps), p.Image, p.PullCredentialID, p.OrgID,
		sqlutil.NullInt(p.ApprovalMaxAgeHours), sqlutil.FormatTime(p.CreatedAt))
	if err != nil {
		return fmt.Errorf("save project: %w", err)
	}
	return nil
}

// Update changes an existing project's mutable fields, or returns project.ErrNotFound.
func (s *projectStore) Update(ctx context.Context, p *project.Project) error {
	const q = `UPDATE projects SET
	name=$1, repo_url=$2, branch=$3, credential_id=$4, install_deps=$5, image=$6, pull_credential_id=$7, org_id=$8,
	approval_max_age_hours=$9 WHERE id=$10`
	res, err := s.db.ExecContext(ctx, q,
		p.Name, p.RepoURL, p.Branch, p.CredentialID,
		sqlutil.BoolToInt(p.InstallDeps), p.Image, p.PullCredentialID, p.OrgID,
		sqlutil.NullInt(p.ApprovalMaxAgeHours), p.ID)
	if err != nil {
		return fmt.Errorf("update project: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update project: %w", err)
	}
	if n == 0 {
		return project.ErrNotFound
	}
	return nil
}

// Get returns the project with the given id, or project.ErrNotFound.
func (s *projectStore) Get(ctx context.Context, id string) (*project.Project, error) {
	const q = "SELECT " + projectColumns + " FROM projects WHERE id=$1"
	p, err := scanProject(s.db.QueryRowContext(ctx, q, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, project.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	return p, nil
}

// List returns all projects ordered by creation time, oldest first.
func (s *projectStore) List(ctx context.Context) ([]*project.Project, error) {
	const q = "SELECT " + projectColumns + " FROM projects ORDER BY rtrim(created_at, 'Z') COLLATE \"C\", id COLLATE \"C\""
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*project.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("list projects: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	return out, nil
}

// Delete removes the project with the given id and its notification attachments in one
// transaction, or returns project.ErrNotFound.
func (s *projectStore) Delete(ctx context.Context, id string) error {
	return deleteAttachable(ctx, s.db, attachableProject, id, nil)
}

// scanProject reads one project row from a scanner.
func scanProject(sc scanner) (*project.Project, error) {
	var (
		p           project.Project
		installDeps int
		maxAge      sql.NullInt64
		created     string
	)
	if err := sc.Scan(&p.ID, &p.Name, &p.RepoURL, &p.Branch, &p.CredentialID,
		&installDeps, &p.Image, &p.PullCredentialID, &p.OrgID, &maxAge, &created); err != nil {
		return nil, err
	}
	p.InstallDeps = installDeps != 0
	if maxAge.Valid {
		hours := int(maxAge.Int64)
		p.ApprovalMaxAgeHours = &hours
	}
	at, err := sqlutil.ParseTime(created)
	if err != nil {
		return nil, err
	}
	p.CreatedAt = at
	return &p, nil
}

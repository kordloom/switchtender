// Package project sources playbooks from git repositories. A project names a repository and
// branch; runs reference the project plus a path inside it, and every run records the exact
// commit it executed, so history answers what version ran, not just what file name.
package project

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kordloom/switchtender/internal/idgen"
)

var (
	// ErrNotFound is returned when a project does not exist in the store.
	ErrNotFound = errors.New("project not found")
	// ErrEscapesRepo is returned when a run path points outside its project's repository.
	ErrEscapesRepo = errors.New("path escapes the repository")
	// ErrBadRepoURL is returned when a repository URL uses a disallowed scheme or points at a
	// blocked host, such as loopback or a cloud metadata address.
	ErrBadRepoURL = errors.New("invalid repository url")
	// ErrBadRef is returned when a git reference a run asks to fetch is not a full, well-formed
	// reference name.
	ErrBadRef = errors.New("invalid git reference")
	// ErrCommitNotOnBranch is returned when a commit a run asks for by hash cannot be reached from the
	// tip of its project's branch, whether or not a copy of it is still on this machine.
	ErrCommitNotOnBranch = errors.New("commit is not on the project's branch")
	// ErrBadApprovalMaxAge is returned when a project's approval age limit is out of range.
	ErrBadApprovalMaxAge = fmt.Errorf("approval_max_age_hours must be 0 through %d, where 0 sets no limit",
		MaxApprovalMaxAgeHours)
)

// Project is one git-sourced playbook repository.
type Project struct {
	// ID is the unique project identifier.
	ID string `json:"id"`
	// Name labels the project for humans.
	Name string `json:"name"`
	// RepoURL is the git remote: ssh, https, or a local path.
	RepoURL string `json:"repo_url"`
	// Branch is the branch to sync. Empty means the remote default.
	Branch string `json:"branch,omitempty"`
	// CredentialID names an ssh_key credential for private remotes. Empty for public or local.
	CredentialID string `json:"credential_id,omitempty"`
	// InstallDeps installs the project's Ansible role and collection requirements on each sync so
	// playbooks that need them run without manual setup. It defaults to true.
	InstallDeps bool `json:"install_deps"`
	// Image, when set, names a container image the project's runs execute inside, pinning its own
	// ansible and system dependencies. Empty runs on the host.
	Image string `json:"image,omitempty"`
	// PullCredentialID names a registry credential for pulling a private Image. Empty for public.
	PullCredentialID string `json:"pull_credential_id,omitempty"`
	// OrgID is the owning organization. Empty means unowned, a global object that follows the role.
	// When set, members of the organization gain access to the project and, under strict grants, it
	// is hidden from non-members who lack an explicit grant.
	OrgID string `json:"org_id,omitempty"`
	// ApprovalMaxAgeHours is how many hours after an approval the first workflow step it releases may
	// still start. Zero sets no limit. Nil, which every project saved before the setting existed
	// reads as, means DefaultApprovalMaxAgeHours.
	ApprovalMaxAgeHours *int `json:"approval_max_age_hours,omitempty"`
	// CreatedAt is when the project was created.
	CreatedAt time.Time `json:"created_at"`
}

const (
	// DefaultApprovalMaxAgeHours is the approval age limit of a project that sets none.
	DefaultApprovalMaxAgeHours = 24
	// MaxApprovalMaxAgeHours is the longest approval age limit a project may set, ten years.
	MaxApprovalMaxAgeHours = 10 * 365 * 24
)

// ValidateApprovalMaxAge returns ErrBadApprovalMaxAge when hours is not a limit a project may set. Nil
// sets none and is always allowed.
func ValidateApprovalMaxAge(hours *int) error {
	if hours != nil && (*hours < 0 || *hours > MaxApprovalMaxAgeHours) {
		return ErrBadApprovalMaxAge
	}
	return nil
}

// ApprovalAgeLimit returns how many hours after an approval the first workflow step it releases may
// still start, zero for no limit. A stored value outside the range the API accepts reads as the
// default, so a damaged row never lifts the limit.
func (p *Project) ApprovalAgeLimit() int {
	if p.ApprovalMaxAgeHours == nil || ValidateApprovalMaxAge(p.ApprovalMaxAgeHours) != nil {
		return DefaultApprovalMaxAgeHours
	}
	return *p.ApprovalMaxAgeHours
}

// clone returns a copy of p that shares no memory with it.
func (p *Project) clone() *Project {
	out := *p
	if p.ApprovalMaxAgeHours != nil {
		hours := *p.ApprovalMaxAgeHours
		out.ApprovalMaxAgeHours = &hours
	}
	return &out
}

// Store persists projects. Implementations must be safe for concurrent use.
type Store interface {
	// Save inserts or replaces the project identified by p.ID.
	Save(ctx context.Context, p *Project) error
	// Update changes an existing project's mutable fields, preserving its creation time, or returns
	// ErrNotFound.
	Update(ctx context.Context, p *Project) error
	// Get returns the project with the given id, or ErrNotFound.
	Get(ctx context.Context, id string) (*Project, error)
	// List returns all projects ordered by creation time, oldest first.
	List(ctx context.Context) ([]*Project, error)
	// Delete removes the project with the given id, or returns ErrNotFound.
	Delete(ctx context.Context, id string) error
}

// NewID returns a random project identifier prefixed with "proj_".
func NewID() string {
	return idgen.New("proj_", 6)
}

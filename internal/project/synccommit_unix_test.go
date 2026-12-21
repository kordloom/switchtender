//go:build !windows

package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-cmp/cmp"
)

// commitOrigin commits files to the repository at dir, creating it when there is none, and returns
// the commit.
func commitOrigin(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		repo, err = git.PlainInitWithOptions(dir, &git.PlainInitOptions{
			InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
		})
	}
	if err != nil {
		t.Fatalf("open origin: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree() error = %v", err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}
	h, err := wt.Commit("change", &git.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.invalid", When: time.Now()},
	})
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	return h.String()
}

// TestSyncCommitChecksOutACommitTheBranchMovedPast pins what a run executes when its commit is asked
// for by hash: that commit's files and the dependencies that commit declares, with the canonical
// checkout left on the branch. The dependencies of the branch's own commit are not installed for it,
// since a run that does not execute them must not fail on them.
func TestSyncCommitChecksOutACommitTheBranchMovedPast(t *testing.T) {
	t.Parallel()
	origin := t.TempDir()
	deps := func(role string) map[string]string {
		return map[string]string{"requirements.yml": "roles:\n  - src: " + role + "\n",
			"site.yml": "# " + role + "\n"}
	}
	older := commitOrigin(t, origin, deps("acme.older"))
	newer := commitOrigin(t, origin, deps("acme.newer"))

	bin := t.TempDir()
	stub := filepath.Join(bin, "ansible-galaxy")
	// The stub installs a role named by the requirements file it was handed into the path it was told.
	script := "#!/bin/sh\nmkdir -p \"$6\" && cp \"$4\" \"$6/installed\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	tests := []struct {
		SHA, WantRole string
	}{
		{SHA: older, WantRole: "acme.older"}, // Test 0: A commit the branch moved past.
		{SHA: newer, WantRole: "acme.newer"}, // Test 1: The commit the branch points at.
	}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			cache := t.TempDir()
			s, err := NewSyncer(cache, WithGalaxyCommand(func() (string, error) { return stub, nil }))
			if err != nil {
				t.Fatalf("NewSyncer() error = %v", err)
			}
			p := &Project{ID: "proj_commit", RepoURL: origin, Branch: "main", InstallDeps: true}
			wt, tip, err := s.SyncCommit(p, "", test.SHA)
			if err != nil {
				t.Fatalf("SyncCommit() error = %v", err)
			}
			defer wt.Cleanup()
			if wt.SHA != test.SHA || tip != newer {
				t.Errorf("SyncCommit() = commit %s, tip %s, want %s and %s", wt.SHA, tip, test.SHA, newer)
			}
			for _, file := range []string{"site.yml", ".galaxy/roles/installed"} {
				got, err := os.ReadFile(filepath.Join(wt.Dir, filepath.FromSlash(file)))
				if err != nil {
					t.Fatalf("read %s: %v", file, err)
				}
				if !strings.Contains(string(got), test.WantRole) {
					t.Errorf("%s holds %q, want what %s declares", file, got, test.WantRole)
				}
			}
			if len(wt.GalaxyEnv) == 0 {
				t.Error("the installed roles are not exposed to the run")
			}
			canonical, err := os.ReadFile(filepath.Join(cache, p.ID, "site.yml"))
			if err != nil {
				t.Fatalf("read the canonical checkout: %v", err)
			}
			if diff := cmp.Diff("# acme.newer\n", string(canonical)); diff != "" {
				t.Errorf("the canonical checkout left the branch (-want +got):\n%s", diff)
			}
			_, err = os.Stat(filepath.Join(cache, p.ID, galaxyDir))
			if installed := err == nil; installed != (test.SHA == newer) {
				t.Errorf("the branch's own dependencies installed = %v, want %v", installed,
					test.SHA == newer)
			}
		})
	}
}

// TestSyncCommitRefusesACommitOffTheBranch pins that a commit is served only when the branch the
// project tracks reaches it, whatever this machine's object store still holds.
func TestSyncCommitRefusesACommitOffTheBranch(t *testing.T) {
	t.Parallel()
	origin, other := t.TempDir(), t.TempDir()
	first := commitOrigin(t, origin, map[string]string{"site.yml": "# first\n"})
	commitOrigin(t, other, map[string]string{"site.yml": "# other\n"})
	s, err := NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	p := &Project{ID: "proj_off", RepoURL: origin, Branch: "main"}
	wt, _, err := s.SyncCommit(p, "", first)
	if err != nil {
		t.Fatalf("SyncCommit() error = %v", err)
	}
	wt.Cleanup()

	repointed := *p
	repointed.RepoURL = other
	for i, sha := range []string{first, "", "not-a-hash", strings.Repeat("0", 40)} {
		wt, _, err := s.SyncCommit(&repointed, "", sha)
		if !errors.Is(err, ErrCommitNotOnBranch) {
			wt.Cleanup()
			t.Errorf("Test %d: SyncCommit(%q) error = %v, want %v", i, sha, err, ErrCommitNotOnBranch)
		}
	}
}

package doctor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
)

// CommitWorthyFilesCheck warns when files meant to be committed to a git
// repository exist in the work tree but git does not track them (untracked
// or ignored). It covers the city's packs.lock and beads project identity
// file (contract.ProjectIdentityPath) and each rig's identity file. Missing
// files, tracked files and roots outside a git repository are silent. It is
// warning-only: the operator commits the files.
type CommitWorthyFilesCheck struct {
	roots []commitWorthyRoot
}

// commitWorthyRoot pairs one repository root with the root-relative files
// that are meant to be committed there.
type commitWorthyRoot struct {
	root  string
	files []string
}

// NewCommitWorthyFilesCheck builds a check over the city root and the
// configured rigs' roots (rig.Path). Empty roots are skipped and a root
// listed twice has its candidates merged.
func NewCommitWorthyFilesCheck(cityRoot string, rigs []config.Rig) *CommitWorthyFilesCheck {
	index := make(map[string]int)
	var roots []commitWorthyRoot
	add := func(root string, files ...string) {
		if strings.TrimSpace(root) == "" {
			return
		}
		clean := filepath.Clean(root)
		if i, ok := index[clean]; ok {
			roots[i].files = append(roots[i].files, files...)
			return
		}
		index[clean] = len(roots)
		roots = append(roots, commitWorthyRoot{root: clean, files: append([]string{}, files...)})
	}
	// contract owns the identity file's location; an empty scope root yields
	// its path relative to a scope root.
	identity := contract.ProjectIdentityPath("")
	add(cityRoot, "packs.lock", identity)
	for _, rig := range rigs {
		add(rig.Path, identity)
	}
	for i := range roots {
		seen := make(map[string]bool)
		deduped := roots[i].files[:0]
		for _, rel := range roots[i].files {
			if rel == "" || seen[rel] {
				continue
			}
			seen[rel] = true
			deduped = append(deduped, rel)
		}
		roots[i].files = deduped
	}
	return &CommitWorthyFilesCheck{roots: roots}
}

// Name returns the check identifier.
func (c *CommitWorthyFilesCheck) Name() string { return "commit-worthy-files" }

// Run reports a warning listing existing commit-worthy files that git does
// not track. It returns OK when git is unavailable, when a root is outside a
// git repository, when the files are missing, or when they are tracked.
func (c *CommitWorthyFilesCheck) Run(ctx *CheckContext) *CheckResult {
	r := &CheckResult{Name: c.Name()}
	var untracked []string
	for _, root := range c.roots {
		if ctx != nil && ctx.Canceled() {
			break
		}
		if _, ok := gitWorkTreeTop(root.root); !ok {
			continue
		}
		for _, rel := range root.files {
			path := filepath.Join(root.root, rel)
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				continue
			}
			_, err = runGitSanitized(root.root, "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
			if err == nil {
				continue
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				untracked = append(untracked, path)
			}
		}
	}
	if len(untracked) == 0 {
		r.Status = StatusOK
		r.Message = "no untracked commit-worthy files"
		return r
	}
	sort.Strings(untracked)
	r.Status = StatusWarning
	r.Severity = SeverityAdvisory
	r.Message = fmt.Sprintf("%d commit-worthy file(s) not tracked by git", len(untracked))
	r.Details = untracked
	r.FixHint = "git add and commit these files so other clones do not miss them"
	return r
}

// CanFix returns false — committing files is the operator's decision.
func (c *CommitWorthyFilesCheck) CanFix() bool { return false }

// Fix is a no-op.
func (c *CommitWorthyFilesCheck) Fix(_ *CheckContext) error { return nil }

// WarmupEligible returns false — this check is not part of the `gc start`
// warm-up scan.
func (c *CommitWorthyFilesCheck) WarmupEligible() bool { return false }

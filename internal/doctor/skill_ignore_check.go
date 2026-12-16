package doctor

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/materialize"
)

// runGitSanitized runs git in dir with git-locating variables stripped from
// the environment (git.SanitizedEnv), so the answer is about dir's repository
// rather than a parent repository leaked through GIT_DIR, GIT_WORK_TREE or
// GIT_INDEX_FILE. A failure carries git's stderr text and wraps the
// *exec.ExitError.
func runGitSanitized(dir string, args ...string) (string, error) {
	return runGitEnv(git.SanitizedEnv(), dir, args...)
}

// SkillIgnoreCheck warns when gc-generated skill entries in a git repository
// are not ignored by git. gc maintains a local exclude block for every sink
// it materializes into; an entry can still be exposed — a city upgraded from
// an older release, a hand-edited exclude file, or a failed write. The check
// uses the materializer's ownership manifest as the single source of truth,
// so hand-placed skills in the same sink are never reported. It is
// warning-only: the next materialization pass repairs the exclude block.
type SkillIgnoreCheck struct {
	staticSinks []string
	liveSinksFn func() []string
}

// NewSkillIgnoreCheck builds a check over the config-derived skill sink
// directories plus, when liveSinksFn is non-nil, the live session sinks it
// returns lazily inside Run (mirroring NewSkillDanglingSinkCheck). Each sink
// is inspected independently; sinks outside a git repository or without
// gc-owned entries are silent.
func NewSkillIgnoreCheck(staticSinks []string, liveSinksFn func() []string) *SkillIgnoreCheck {
	return &SkillIgnoreCheck{staticSinks: staticSinks, liveSinksFn: liveSinksFn}
}

// Name returns the check identifier.
func (c *SkillIgnoreCheck) Name() string { return "skill-ignore" }

// Run reports a warning listing gc-generated entries that git does not
// ignore. It returns OK when git is unavailable, when a sink is outside a
// git repository, or when every generated entry is already ignored.
func (c *SkillIgnoreCheck) Run(ctx *CheckContext) *CheckResult {
	r := &CheckResult{Name: c.Name()}
	seenSink := make(map[string]bool)
	var unignored []string
	sinks := append([]string{}, c.staticSinks...)
	if c.liveSinksFn != nil {
		sinks = append(sinks, c.liveSinksFn()...)
	}
	for _, sink := range sinks {
		if sink == "" {
			continue
		}
		if ctx != nil && ctx.Canceled() {
			break
		}
		absSink, err := filepath.Abs(sink)
		if err != nil {
			absSink = sink
		}
		absSink = filepath.Clean(absSink)
		if seenSink[absSink] {
			continue
		}
		seenSink[absSink] = true
		names := materialize.OwnedSinkNames(absSink)
		if len(names) == 0 {
			continue
		}
		repoTop, ok := gitWorkTreeTop(absSink)
		if !ok {
			continue
		}
		realSink := absSink
		if resolved, err := filepath.EvalSymlinks(absSink); err == nil {
			realSink = resolved
		}
		for _, name := range names {
			ignored, known := gitCheckIgnore(repoTop, filepath.Join(realSink, name))
			if known && !ignored {
				unignored = append(unignored, filepath.Join(absSink, name))
			}
		}
	}
	if len(unignored) == 0 {
		r.Status = StatusOK
		r.Message = "no unignored gc-generated skill entries"
		return r
	}
	sort.Strings(unignored)
	r.Status = StatusWarning
	r.Severity = SeverityAdvisory
	r.Message = fmt.Sprintf("%d gc-generated skill entry(s) not ignored by git", len(unignored))
	r.Details = unignored
	r.FixHint = "the next materialization pass updates the local git exclude block; run `gc start` or restart the city to repair it"
	return r
}

// CanFix returns false — the materializer repairs the exclude block on its
// next pass, and the check must not rewrite a user's exclude file.
func (c *SkillIgnoreCheck) CanFix() bool { return false }

// Fix is a no-op.
func (c *SkillIgnoreCheck) Fix(_ *CheckContext) error { return nil }

// WarmupEligible returns false — this check is not part of the `gc start`
// warm-up scan.
func (c *SkillIgnoreCheck) WarmupEligible() bool { return false }

// gitWorkTreeTop returns the work-tree root of the git repository enclosing
// dir, or ok=false when git is unavailable or dir is outside a repository.
func gitWorkTreeTop(dir string) (string, bool) {
	out, err := runGitSanitized(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", false
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return "", false
	}
	return filepath.Clean(top), true
}

// gitCheckIgnore reports whether path, which must live under repoTop, is
// ignored by git. known is false when git cannot answer (missing binary,
// path outside the repository, or an unexpected git failure); callers stay
// silent in that case rather than reporting an unverified entry.
func gitCheckIgnore(repoTop, path string) (ignored, known bool) {
	rel, err := filepath.Rel(repoTop, path)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false, false
	}
	_, err = runGitSanitized(repoTop, "check-ignore", "-q", "--", filepath.ToSlash(rel))
	if err == nil {
		return true, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, true
	}
	return false, false
}

package materialize

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
)

// Markers delimiting gc's block in a repository's local exclude file. The
// block is the only part of that file gc ever modifies; every line outside
// the two markers belongs to the user or to another tool.
const (
	excludeBlockStartMarker = "# >>> gas city generated skill entries"
	excludeBlockEndMarker   = "# <<< gas city generated skill entries"
)

// findEnclosingGit walks from startDir to the nearest ancestor holding a
// .git marker and returns the work-tree root (the directory holding the
// marker) and the common git directory of the repository. A .git directory
// is its own common git directory. A regular .git file is parsed as a
// gitfile ("gitdir: <path>"); a relative target is resolved against the
// directory holding the .git file. A commondir file inside that git dir
// (linked worktree) is resolved the same way; without one (submodules and
// other gitdir links) the git dir itself is the common git directory.
//
// No git process is spawned. A missing, malformed or unresolvable marker
// returns ok=false so callers silently do nothing.
func findEnclosingGit(startDir string) (repoTop, commonGitDir string, ok bool) {
	if startDir == "" {
		return "", "", false
	}
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", "", false
	}
	dir = filepath.Clean(dir)
	for {
		gitPath := filepath.Join(dir, ".git")
		info, err := os.Lstat(gitPath)
		if err == nil {
			switch {
			case info.IsDir():
				return dir, gitPath, true
			case info.Mode().IsRegular():
				return resolveGitFile(dir, gitPath)
			default:
				return "", "", false
			}
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
}

// resolveGitFile parses the .git file at gitPath in work-tree directory dir
// and resolves the repository's common git directory.
func resolveGitFile(dir, gitPath string) (repoTop, commonGitDir string, ok bool) {
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return "", "", false
	}
	content := strings.TrimSpace(string(data))
	if !strings.HasPrefix(content, "gitdir:") {
		return "", "", false
	}
	target := strings.TrimSpace(strings.TrimPrefix(content, "gitdir:"))
	if target == "" {
		return "", "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	gitdir := filepath.Clean(target)
	info, err := os.Stat(gitdir)
	if err != nil || !info.IsDir() {
		return "", "", false
	}
	common := gitdir
	commondirPath := filepath.Join(gitdir, "commondir")
	if info, err := os.Stat(commondirPath); err == nil && info.Mode().IsRegular() {
		if cdata, err := os.ReadFile(commondirPath); err == nil {
			c := strings.TrimSpace(string(cdata))
			if c != "" {
				if !filepath.IsAbs(c) {
					c = filepath.Join(gitdir, c)
				}
				c = filepath.Clean(c)
				if cinfo, err := os.Stat(c); err == nil && cinfo.IsDir() {
					common = c
				}
			}
		}
	}
	return dir, common, true
}

// sinkRepoRel returns absSink's repository-root-relative slash path inside
// repoTop. A sink that is the repository root itself, or that escapes it,
// returns ok=false.
func sinkRepoRel(repoTop, absSink string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(repoTop), filepath.Clean(absSink))
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if slash == "" || slash == "." {
		return "", false
	}
	return slash, true
}

// escapeSinkRepoRelPrefix turns a slash-separated repository-relative sink
// path into the repository-root-anchored escaped gitignore prefix
// ("/<escaped-rel>/"). Each component is escaped with escapeGitignoreName so
// pattern metacharacters match the literal directory names. The leading !/#
// escape that helper adds is harmless after the leading "/": \! and \# match
// the literal character.
func escapeSinkRepoRelPrefix(rel string) string {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = escapeGitignoreName(part)
	}
	return "/" + strings.Join(parts, "/") + "/"
}

// sinkRepoRelPrefix returns the repository-root-anchored, escaped slash
// prefix ("/<escaped-rel>/") of absSink inside repoTop. A sink that is the
// repository root itself, or that escapes it, returns ok=false: there is no
// directory prefix that could own lines without risking other entries.
func sinkRepoRelPrefix(repoTop, absSink string) (string, bool) {
	rel, ok := sinkRepoRel(repoTop, absSink)
	if !ok {
		return "", false
	}
	return escapeSinkRepoRelPrefix(rel), true
}

// escapeGitignoreName escapes name so a gitignore pattern matches exactly
// that directory entry: the pattern metacharacters \, *, ?, [, ] are escaped
// with a backslash, as are a leading ! or # and any trailing space.
func escapeGitignoreName(name string) string {
	if name == "" {
		return ""
	}
	lastNonSpace := len(name) - 1
	for lastNonSpace >= 0 && name[lastNonSpace] == ' ' {
		lastNonSpace--
	}
	var b strings.Builder
	b.Grow(len(name) + 4)
	for i := 0; i < len(name); i++ {
		c := name[i]
		escape := c == '\\' || c == '*' || c == '?' || c == '[' || c == ']' ||
			(i == 0 && (c == '!' || c == '#')) ||
			(c == ' ' && i > lastNonSpace)
		if escape {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// excludeLine is one line of the exclude file with its exact bytes (raw,
// including any newline) and its content without the trailing newline.
type excludeLine struct {
	raw  string
	text string
}

func splitExcludeLines(data []byte) []excludeLine {
	var lines []excludeLine
	s := string(data)
	for len(s) > 0 {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			lines = append(lines, excludeLine{raw: s, text: s})
			break
		}
		raw := s[:idx+1]
		lines = append(lines, excludeLine{raw: raw, text: s[:idx]})
		s = s[idx+1:]
	}
	return lines
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// updateExcludeBlock reconciles gc's delimited block in excludePath for the
// sink directory sinkPrefix. Owned names are the exact entry names owned by
// gc in the sink in every work tree of the repository; each becomes
// "<sinkPrefix><escaped-name>". Lines between the markers that start with
// another sink's prefix are kept, deduplicated and sorted with the owned
// lines. Nothing else in the file is changed; an unchanged result does not
// touch the file. Malformed markers leave the file byte-for-byte untouched
// and return a warning. A write failure also returns a warning and never a
// partial file.
func updateExcludeBlock(excludePath, sinkPrefix string, owned []string) (changed bool, warn string) {
	data, err := os.ReadFile(excludePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Sprintf("reading git exclude %q: %v", excludePath, err)
		}
		data = nil
	}

	ownedSet := make(map[string]struct{}, len(owned))
	for _, name := range owned {
		if name == "" {
			continue
		}
		ownedSet[sinkPrefix+escapeGitignoreName(name)] = struct{}{}
	}

	lines := splitExcludeLines(data)
	startIdx, endIdx := -1, -1
	starts, ends := 0, 0
	for i, ln := range lines {
		switch ln.text {
		case excludeBlockStartMarker:
			starts++
			if startIdx < 0 {
				startIdx = i
			}
		case excludeBlockEndMarker:
			ends++
			if endIdx < 0 {
				endIdx = i
			}
		}
	}

	switch {
	case starts == 0 && ends == 0:
		if len(ownedSet) == 0 {
			return false, ""
		}
		var b bytes.Buffer
		b.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteString(excludeBlockStartMarker)
		b.WriteByte('\n')
		for _, entry := range sortedKeys(ownedSet) {
			b.WriteString(entry)
			b.WriteByte('\n')
		}
		b.WriteString(excludeBlockEndMarker)
		b.WriteByte('\n')
		return writeExcludeIfChanged(excludePath, data, b.Bytes())

	case starts == 1 && ends == 1 && startIdx < endIdx:
		entries := make(map[string]struct{})
		for _, ln := range lines[startIdx+1 : endIdx] {
			if ln.text == "" || strings.HasPrefix(ln.text, sinkPrefix) {
				continue
			}
			entries[ln.text] = struct{}{}
		}
		for entry := range ownedSet {
			entries[entry] = struct{}{}
		}
		sortedEntries := sortedKeys(entries)

		var b bytes.Buffer
		for _, ln := range lines[:startIdx] {
			b.WriteString(ln.raw)
		}
		if len(sortedEntries) > 0 {
			b.WriteString(excludeBlockStartMarker)
			b.WriteByte('\n')
			for _, entry := range sortedEntries {
				b.WriteString(entry)
				b.WriteByte('\n')
			}
			b.WriteString(excludeBlockEndMarker)
			b.WriteByte('\n')
		}
		for _, ln := range lines[endIdx+1:] {
			b.WriteString(ln.raw)
		}
		return writeExcludeIfChanged(excludePath, data, b.Bytes())

	default:
		return false, fmt.Sprintf("updating git exclude %q: malformed gas city generated skill entries block markers; file left unchanged", excludePath)
	}
}

// writeExcludeIfChanged compares the new bytes with the existing ones and
// writes the file atomically only when they differ, preserving the existing
// mode (0o644 for a new file).
func writeExcludeIfChanged(excludePath string, oldData, newData []byte) (changed bool, warn string) {
	if bytes.Equal(oldData, newData) {
		return false, ""
	}
	dir := filepath.Dir(excludePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Sprintf("updating git exclude %q: creating %q: %v", excludePath, dir, err)
	}
	perm := os.FileMode(0o644)
	if info, err := os.Stat(excludePath); err == nil {
		perm = info.Mode().Perm()
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, excludePath, newData, perm); err != nil {
		return false, fmt.Sprintf("writing git exclude %q: %v", excludePath, err)
	}
	return true, ""
}

// ownedSinkNames returns the sorted unique names gc owns in absSink, the
// sink in one work tree of the repository, after a pass: manifest Targets
// whose on-disk entry is still a symlink to the
// recorded target or under an owned root, manifest Copies whose on-disk
// entry is still a directory, plus the ownership manifest file itself when
// present. User content is never listed. A dangling absolute link counts as
// owned when its normalized target still equals the recorded target or lies
// under an owned root: the link is gc's own even though its source is gone,
// and leaving it out would expose a stale gc entry as untracked content.
//
// Lot 2's exported OwnedSinkNames(absSink) doctor helper will call this same
// filter with no owned roots, so it matches only the manifest's recorded
// targets (the doctor has no Request to obtain owned roots from) instead of
// duplicating the filter.
func ownedSinkNames(absSink string, manifest ownershipManifest, ownedRoots []string) []string {
	roots := make([]string, 0, len(ownedRoots))
	for _, root := range ownedRoots {
		if root == "" {
			continue
		}
		canonRoot, _ := canonicalizePath(root)
		roots = append(roots, canonRoot)
	}
	names := make(map[string]struct{})
	for name, recorded := range manifest.Targets {
		if name == "" {
			continue
		}
		path := filepath.Join(absSink, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(path)
		if err != nil || !filepath.IsAbs(target) {
			continue
		}
		canonTarget, _ := canonicalizePath(target)
		canonRecorded, _ := canonicalizePath(recorded)
		if canonTarget == canonRecorded || targetUnderOwnedRoot(canonTarget, roots) {
			names[name] = struct{}{}
		}
	}
	for name := range manifest.Copies {
		if name == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(absSink, name))
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		names[name] = struct{}{}
	}
	if _, err := os.Lstat(filepath.Join(absSink, ownershipManifestFile)); err == nil {
		names[ownershipManifestFile] = struct{}{}
	}
	return sortedKeys(names)
}

// repoWorkTrees returns the work-tree roots of the repository whose common
// git directory is commonGitDir, for reconciling an exclude block shared by
// every work tree. It is filesystem-only: no git process runs and git config
// is not parsed, so a configured core.worktree is not honoured. The main
// work tree is the parent of commonGitDir when commonGitDir is named ".git";
// a bare repository or a submodule-style gitdir contributes no main tree.
// Linked work trees come from commonGitDir/worktrees/<id>/gitdir, whose
// content names the work tree's .git path; entries whose gitdir file is
// unreadable or empty, whose named .git path no longer exists (pruned or
// stale work tree; locked and prunable files are not read), or whose
// work-tree root is not a directory are skipped. repoTop (the current work
// tree) is always included. Roots are cleaned, deduplicated by canonical
// path, and sorted.
func repoWorkTrees(repoTop, commonGitDir string) []string {
	trees := make([]string, 0, 2)
	seen := make(map[string]struct{})
	add := func(root string) {
		if root == "" {
			return
		}
		root = filepath.Clean(root)
		canon, _ := canonicalizePath(root)
		if _, ok := seen[canon]; ok {
			return
		}
		seen[canon] = struct{}{}
		trees = append(trees, root)
	}
	add(repoTop)
	if filepath.Base(commonGitDir) == ".git" {
		add(filepath.Dir(commonGitDir))
	}
	entries, err := os.ReadDir(filepath.Join(commonGitDir, "worktrees"))
	if err != nil {
		sort.Strings(trees)
		return trees
	}
	for _, entry := range entries {
		adminDir := filepath.Join(commonGitDir, "worktrees", entry.Name())
		data, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
		if err != nil {
			continue
		}
		gitFile := strings.TrimSpace(string(data))
		if gitFile == "" {
			continue
		}
		if !filepath.IsAbs(gitFile) {
			gitFile = filepath.Join(adminDir, gitFile)
		}
		gitFile = filepath.Clean(gitFile)
		if _, err := os.Lstat(gitFile); err != nil {
			continue
		}
		root := filepath.Dir(gitFile)
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		add(root)
	}
	sort.Strings(trees)
	return trees
}

// reconcileGitExclude updates gc's block in the local exclude file of the
// repository enclosing absSink, with the union of the names owned in the
// sink in every work tree of the repository: the current work tree uses the
// in-memory post-pass manifest, the others their on-disk manifest with the
// same shape filter. The exclude file is shared by all work trees, and a
// pattern applies relative to each work-tree root, so every pass rewrites the
// full union. It returns a warning string on malformed markers or a write
// failure; outside a git repository, or when the sink has no usable
// repository-relative prefix, it does nothing and returns "".
//
// Two passes running at the same instant can lose an update (the
// read-modify-write on the one file is atomic but unlocked). It self-heals:
// every pass rewrites the union of all work trees and stage 1 passes on
// every tick.
func reconcileGitExclude(absSink string, manifest ownershipManifest, ownedRoots, legacyOwnedRoots []string) string {
	repoTop, commonGitDir, ok := findEnclosingGit(absSink)
	if !ok {
		return ""
	}
	rel, ok := sinkRepoRel(repoTop, absSink)
	if !ok {
		return ""
	}
	prefix := escapeSinkRepoRelPrefix(rel)
	roots := make([]string, 0, len(ownedRoots)+len(legacyOwnedRoots))
	roots = append(roots, ownedRoots...)
	roots = append(roots, legacyOwnedRoots...)
	currentCanon, _ := canonicalizePath(filepath.Clean(repoTop))
	ownedSet := make(map[string]struct{})
	for _, tree := range repoWorkTrees(repoTop, commonGitDir) {
		treeCanon, _ := canonicalizePath(filepath.Clean(tree))
		var names []string
		if treeCanon == currentCanon {
			names = ownedSinkNames(absSink, manifest, roots)
		} else {
			otherSink := filepath.Join(tree, filepath.FromSlash(rel))
			names = ownedSinkNames(otherSink, loadOwnershipManifest(otherSink), roots)
		}
		for _, name := range names {
			if name != "" {
				ownedSet[name] = struct{}{}
			}
		}
	}
	excludePath := filepath.Join(commonGitDir, "info", "exclude")
	_, warn := updateExcludeBlock(excludePath, prefix, sortedKeys(ownedSet))
	return warn
}

// OwnedSinkNames returns the sorted unique names gc owns in absSink, the
// sink in one work tree of the repository, derived from that sink's
// ownership manifest and checked against the
// on-disk shape: manifest Targets whose entry is still a symlink to the
// recorded target (no owned roots are passed, so only the recorded target
// matches), manifest Copies whose entry is still a real directory, plus
// the ownership manifest file itself when present. Hand-placed skills are
// never listed. The doctor's skill-ignore check uses this read-only view so
// it shares the materializer's ownership notion instead of keeping a
// second registry.
func OwnedSinkNames(absSink string) []string {
	return ownedSinkNames(absSink, loadOwnershipManifest(absSink), nil)
}

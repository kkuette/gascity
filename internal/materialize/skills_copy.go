package materialize

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Delivery selects how Run puts a skill into a sink.
type Delivery int

const (
	// DeliverLink writes a symlink to the skill's source directory. It is
	// the zero value and the historical behavior.
	DeliverLink Delivery = iota
	// DeliverCopy writes a real copy of the skill tree, so the session
	// reads the skill without following any path outside the sink. It is
	// for runtimes whose sessions cannot see the directory a link would
	// point at (for example a pack cache on the controller host).
	DeliverCopy
)

// copyRecord is the ownership manifest's record of one copied skill: the
// content fingerprint of the source tree the copy was made from.
type copyRecord struct {
	Fingerprint string `json:"fingerprint"`
}

// treeEntry is one directory or regular file of a skill tree, in the order
// walkSkillTree emits them (a directory before its children, names sorted).
// The fingerprint, the copy and the shape comparison all read this one
// list, so they always agree on which paths make up a skill.
type treeEntry struct {
	// Rel is the slash-separated path relative to the skill root.
	Rel string
	// Dir marks a directory.
	Dir bool
	// Src is the path the content is read from (the resolved path when the
	// entry is reached through a symlink). Empty for directories.
	Src string
	// Exec reports whether the source has any execute bit.
	Exec bool
	// Size is the content length in bytes. Zero for directories.
	Size int64
	// Sum is the hex SHA-256 of the content. Empty for directories.
	Sum string
}

// Modes a copy is written with. They are set explicitly so the result does
// not depend on the process umask or on the source's own modes.
const (
	copyDirMode      os.FileMode = 0o755
	copyFileMode     os.FileMode = 0o644
	copyExecFileMode os.FileMode = 0o755
)

// walkSkillTree lists the directories and regular files of the skill tree
// at root. A symlink inside the tree is followed and accepted only when
// its resolved path stays inside the tree's own canonical root; a
// symlinked directory is walked at the link's position, and a link back to
// one of its own ancestors is refused. A symlink that escapes the root, a
// dangling symlink, a non-regular file (FIFO, socket, device) and an
// unreadable file are errors: nothing partial is ever reported.
func walkSkillTree(root string) ([]treeEntry, error) {
	canonRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolving skill root: %w", err)
	}
	info, err := os.Stat(canonRoot)
	if err != nil {
		return nil, fmt.Errorf("reading skill root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("skill root %q is not a directory", root)
	}
	var out []treeEntry
	if err := walkSkillDir(canonRoot, canonRoot, "", []string{canonRoot}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func walkSkillDir(canonRoot, dir, rel string, stack []string, out *[]treeEntry) error {
	des, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading %q: %w", displayRel(rel), err)
	}
	for _, de := range des {
		name := de.Name()
		p := filepath.Join(dir, name)
		childRel := path.Join(rel, name)
		li, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("lstat %q: %w", childRel, err)
		}
		resolved, st := p, li
		if li.Mode()&os.ModeSymlink != 0 {
			resolved, err = filepath.EvalSymlinks(p)
			if err != nil {
				return fmt.Errorf("resolving symlink %q: %w", childRel, err)
			}
			if !pathWithin(canonRoot, resolved) {
				return fmt.Errorf("symlink %q points outside the skill root", childRel)
			}
			st, err = os.Stat(resolved)
			if err != nil {
				return fmt.Errorf("stat symlink %q: %w", childRel, err)
			}
		}
		switch {
		case st.IsDir():
			if slices.Contains(stack, resolved) {
				return fmt.Errorf("symlink %q loops back to one of its parent directories", childRel)
			}
			*out = append(*out, treeEntry{Rel: childRel, Dir: true})
			if err := walkSkillDir(canonRoot, resolved, childRel, append(stack, resolved), out); err != nil {
				return err
			}
		case st.Mode().IsRegular():
			size, sum, err := hashFile(resolved)
			if err != nil {
				return fmt.Errorf("reading %q: %w", childRel, err)
			}
			*out = append(*out, treeEntry{
				Rel:  childRel,
				Src:  resolved,
				Exec: st.Mode()&0o111 != 0,
				Size: size,
				Sum:  sum,
			})
		default:
			return fmt.Errorf("%q is not a regular file or directory", childRel)
		}
	}
	return nil
}

func displayRel(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}

// pathWithin reports whether p is root or lies under it (both canonical).
func pathWithin(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(os.PathSeparator))
}

func hashFile(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close() //nolint:errcheck // read-only handle
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// fingerprintEntries is the content fingerprint of a skill tree. It covers
// relative paths, file contents and the executable bit; it deliberately
// ignores absolute paths and timestamps, so a pack bump that only moves
// the cache path (or touches mtimes) leaves it unchanged.
func fingerprintEntries(entries []treeEntry) string {
	h := sha256.New()
	for _, e := range entries {
		switch {
		case e.Dir:
			fmt.Fprintf(h, "d %s\n", strconv.Quote(e.Rel)) //nolint:errcheck // hash.Write never errors
		case e.Exec:
			fmt.Fprintf(h, "f %s x %s\n", strconv.Quote(e.Rel), e.Sum) //nolint:errcheck // hash.Write never errors
		default:
			fmt.Fprintf(h, "f %s - %s\n", strconv.Quote(e.Rel), e.Sum) //nolint:errcheck // hash.Write never errors
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// copySource is the validated, fingerprinted source tree of one desired
// skill; err is set when the tree cannot be copied safely.
type copySource struct {
	fingerprint string
	entries     []treeEntry
	err         error
}

func loadCopySource(source string) copySource {
	abs, err := filepath.Abs(source)
	if err != nil {
		return copySource{err: err}
	}
	entries, err := walkSkillTree(abs)
	if err != nil {
		return copySource{err: err}
	}
	return copySource{fingerprint: fingerprintEntries(entries), entries: entries}
}

// shapeInfo is what copyShapeMatches reads from a destination entry.
type shapeInfo struct {
	dir     bool
	regular bool
	size    int64
	exec    bool
}

// copyShapeMatches reports whether dst holds exactly the paths of entries:
// same directories, same regular files with the same sizes and executable
// bits, nothing else (a symlink or an extra file is a difference). It uses
// Lstat only and never reads file contents, so the next pass can tell that
// a copy was damaged or partially deleted without hashing it.
func copyShapeMatches(dst string, entries []treeEntry) bool {
	got := make(map[string]shapeInfo, len(entries))
	if err := collectShape(dst, "", got); err != nil {
		return false
	}
	if len(got) != len(entries) {
		return false
	}
	for _, e := range entries {
		g, ok := got[e.Rel]
		if !ok {
			return false
		}
		if e.Dir {
			if !g.dir {
				return false
			}
			continue
		}
		if !g.regular || g.size != e.Size || g.exec != e.Exec {
			return false
		}
	}
	return true
}

func collectShape(dir, rel string, out map[string]shapeInfo) error {
	des, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			return err
		}
		childRel := path.Join(rel, de.Name())
		switch {
		case info.IsDir():
			out[childRel] = shapeInfo{dir: true}
			if err := collectShape(filepath.Join(dir, de.Name()), childRel, out); err != nil {
				return err
			}
		default:
			out[childRel] = shapeInfo{
				regular: info.Mode().IsRegular(),
				size:    info.Size(),
				exec:    info.Mode()&0o111 != 0,
			}
		}
	}
	return nil
}

// tempEntryPath returns a unique hidden sibling path `.<base>.<kind>.<16 hex>`
// next to the entry. kind is "tmp" (being written) or "old" (set aside by a
// swap).
func tempEntryPath(dir, base, kind string) (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return filepath.Join(dir, "."+base+"."+kind+"."+hex.EncodeToString(nonce[:])), nil
}

// copyLeftoverPattern matches the hidden directories a copy write leaves
// behind if the process dies mid-swap.
var copyLeftoverPattern = regexp.MustCompile(`^\.(.+)\.(?:tmp|old)\.[0-9a-f]{16}$`)

// copyLeftoverBase returns the skill name a crash-leftover directory name
// belongs to, or false when the name is not of that shape.
func copyLeftoverBase(name string) (string, bool) {
	m := copyLeftoverPattern.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// writeSkillCopy materializes entries at dst as real files: it builds the
// tree under a hidden temp sibling, then swaps it into place, so a reader
// sees the old entry, the new entry, or (for the instant between the two
// renames of a replacement) no entry, but never a half-written one. An
// existing entry at dst (an older copy or a symlink) is replaced; any
// failure removes the temp tree and leaves the previous entry.
func writeSkillCopy(dst string, entries []treeEntry) (err error) {
	dir, name := filepath.Dir(dst), filepath.Base(dst)
	tmp, err := tempEntryPath(dir, name, "tmp")
	if err != nil {
		return fmt.Errorf("allocating temp path: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := mkdirMode(tmp); err != nil {
		return err
	}
	for _, e := range entries {
		target := filepath.Join(tmp, filepath.FromSlash(e.Rel))
		if e.Dir {
			if err := mkdirMode(target); err != nil {
				return err
			}
			continue
		}
		if err := copyEntryFile(e, target); err != nil {
			return err
		}
	}
	return swapIntoPlace(tmp, dst)
}

func mkdirMode(p string) error {
	if err := os.Mkdir(p, copyDirMode); err != nil {
		return fmt.Errorf("creating %q: %w", p, err)
	}
	if err := os.Chmod(p, copyDirMode); err != nil {
		return fmt.Errorf("setting mode of %q: %w", p, err)
	}
	return nil
}

// copyEntryFile copies one file and verifies the bytes read are the bytes
// the fingerprint was computed from, so a source edited mid-pass fails the
// entry instead of recording a fingerprint the copy does not match.
func copyEntryFile(e treeEntry, target string) (err error) {
	in, err := os.Open(e.Src)
	if err != nil {
		return fmt.Errorf("reading %q: %w", e.Rel, err)
	}
	defer in.Close() //nolint:errcheck // read-only handle
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("creating %q: %w", e.Rel, err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("closing %q: %w", e.Rel, cerr)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		return fmt.Errorf("copying %q: %w", e.Rel, err)
	}
	if hex.EncodeToString(h.Sum(nil)) != e.Sum {
		return fmt.Errorf("%q changed while it was being copied", e.Rel)
	}
	mode := copyFileMode
	if e.Exec {
		mode = copyExecFileMode
	}
	if err := out.Chmod(mode); err != nil {
		return fmt.Errorf("setting mode of %q: %w", e.Rel, err)
	}
	return nil
}

// swapIntoPlace renames tmp to dst. An existing dst is first renamed to a
// hidden `.old` sibling, which is removed after the swap and renamed back
// if the second rename fails.
func swapIntoPlace(tmp, dst string) error {
	if _, err := os.Lstat(dst); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lstat %q: %w", dst, err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			return fmt.Errorf("renaming copy into place: %w", err)
		}
		return nil
	}
	old, err := tempEntryPath(filepath.Dir(dst), filepath.Base(dst), "old")
	if err != nil {
		return fmt.Errorf("allocating temp path: %w", err)
	}
	if err := os.Rename(dst, old); err != nil {
		return fmt.Errorf("setting the previous entry aside: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(old, dst)
		return fmt.Errorf("renaming copy into place: %w", err)
	}
	// A failed removal leaves a hidden `.old` directory that the next pass
	// recognizes (copyLeftoverBase) and deletes.
	_ = os.RemoveAll(old)
	return nil
}

// replaceDirWithSymlink swaps a copied directory for a symlink with the
// same set-aside protocol as swapIntoPlace, so a name never holds a
// half-state and a failed link creation restores the directory.
func replaceDirWithSymlink(target, dst string) error {
	old, err := tempEntryPath(filepath.Dir(dst), filepath.Base(dst), "old")
	if err != nil {
		return fmt.Errorf("allocating temp path: %w", err)
	}
	if err := os.Rename(dst, old); err != nil {
		return fmt.Errorf("setting the copy aside: %w", err)
	}
	if err := atomicSymlink(target, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	_ = os.RemoveAll(old)
	return nil
}

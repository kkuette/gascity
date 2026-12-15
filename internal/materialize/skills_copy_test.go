package materialize

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// copyFixture is a pack-like source root holding skills, plus a sink.
type copyFixture struct {
	t    *testing.T
	root string
	sink string
}

func newCopyFixture(t *testing.T) *copyFixture {
	t.Helper()
	base := t.TempDir()
	return &copyFixture{t: t, root: filepath.Join(base, "cache", "skills"), sink: filepath.Join(base, "scope", ".claude", "skills")}
}

// skill writes a skill tree under the fixture root and returns its entry.
func (f *copyFixture) skill(name string, files map[string]string) SkillEntry {
	f.t.Helper()
	return writeSkillTree(f.t, f.root, name, files)
}

func writeSkillTree(t *testing.T, root, name string, files map[string]string) SkillEntry {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return SkillEntry{Name: name, Source: dir}
}

func (f *copyFixture) request(mode Delivery, entries ...SkillEntry) Request {
	return Request{SinkDir: f.sink, Desired: entries, OwnedRoots: []string{f.root}, Delivery: mode}
}

func (f *copyFixture) run(req Request) Result {
	f.t.Helper()
	res, err := Run(req)
	if err != nil {
		f.t.Fatalf("Run: %v", err)
	}
	return res
}

func (f *copyFixture) manifestBytes() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.sink, ownershipManifestFile))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *copyFixture) manifest() ownershipManifest {
	f.t.Helper()
	return loadOwnershipManifest(f.sink)
}

// fsNode is one path of a snapshot.
type fsNode struct {
	Mode  os.FileMode
	MTime int64
	Data  string
	Link  string
}

// snapshotTree records every path under root without following symlinks.
func snapshotTree(t *testing.T, root string) map[string]fsNode {
	t.Helper()
	out := map[string]fsNode{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		n := fsNode{Mode: info.Mode(), MTime: info.ModTime().UnixNano()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			n.Link, _ = os.Readlink(p)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			n.Data = string(data)
		}
		out[rel] = n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ageTree moves every non-symlink mtime far into the past, so any later
// write shows up as a changed mtime.
func ageTree(t *testing.T, root string) {
	t.Helper()
	past := time.Now().Add(-48 * time.Hour)
	var paths []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&os.ModeSymlink == 0 {
			paths = append(paths, p)
		}
		return nil
	})
	for _, p := range paths {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
}

// assertNoSymlinks fails when any path under root is a symlink.
func assertNoSymlinks(t *testing.T, root string) {
	t.Helper()
	for rel, n := range snapshotTree(t, root) {
		if n.Mode&os.ModeSymlink != 0 {
			t.Errorf("%s is a symlink (-> %s)", rel, n.Link)
		}
	}
}

func assertNoTempNames(t *testing.T, sink string) {
	t.Helper()
	des, err := os.ReadDir(sink)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		if _, ok := copyLeftoverBase(de.Name()); ok {
			t.Errorf("temp name left in sink: %s", de.Name())
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func skillFiles(body string) map[string]string {
	return map[string]string{"SKILL.md": "---\nname: x\ndescription: d\n---\n" + body}
}

func TestRunCopyModeEntriesReadableWithoutSource(t *testing.T) {
	for _, tc := range []struct {
		name string
		hide func(t *testing.T, f *copyFixture)
	}{
		{"source removed", func(t *testing.T, f *copyFixture) {
			if err := os.RemoveAll(f.root); err != nil {
				t.Fatal(err)
			}
		}},
		{"source unreadable", func(t *testing.T, f *copyFixture) {
			if err := os.Chmod(f.root, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(f.root, 0o755) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCopyFixture(t)
			alpha := f.skill("alpha", skillFiles("alpha body\n"))
			beta := f.skill("beta", map[string]string{
				"SKILL.md":          "---\nname: beta\ndescription: b\n---\nbeta body\n",
				"scripts/run.sh":    "#!/bin/sh\necho hi\n",
				"references/ref.md": "ref\n",
			})
			if err := os.Chmod(filepath.Join(beta.Source, "scripts", "run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}

			res := f.run(f.request(DeliverCopy, alpha, beta))
			if want := []string{"alpha", "beta"}; !reflect.DeepEqual(res.Created, want) {
				t.Fatalf("Created = %v, want %v", res.Created, want)
			}
			tc.hide(t, f)

			assertNoSymlinks(t, f.sink)
			for _, name := range []string{"alpha", "beta"} {
				info, err := os.Lstat(filepath.Join(f.sink, name))
				if err != nil || !info.IsDir() {
					t.Fatalf("%s: want a real directory, got %v (%v)", name, info, err)
				}
				if got := readFile(t, filepath.Join(f.sink, name, "SKILL.md")); !strings.Contains(got, "body") {
					t.Errorf("%s/SKILL.md = %q", name, got)
				}
			}
			if got := readFile(t, filepath.Join(f.sink, "beta", "references", "ref.md")); got != "ref\n" {
				t.Errorf("nested file = %q", got)
			}
			info, err := os.Stat(filepath.Join(f.sink, "beta", "scripts", "run.sh"))
			if err != nil || info.Mode().Perm() != 0o755 {
				t.Errorf("script mode = %v (%v), want 0755", info, err)
			}
		})
	}
}

func TestRunCopyModeSecondPassWritesNothing(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	// A symlinked file and a symlinked directory inside the skill root: the
	// copy and the shape comparison must walk the same set as the fingerprint.
	if err := os.WriteFile(filepath.Join(alpha.Source, "extra.md"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(alpha.Source, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alpha.Source, "real", "a.md"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("extra.md", filepath.Join(alpha.Source, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(alpha.Source, "linked")); err != nil {
		t.Fatal(err)
	}
	beta := f.skill("beta", skillFiles("beta\n"))
	req := f.request(DeliverCopy, alpha, beta)

	first := f.run(req)
	if len(first.Warnings) != 0 || len(first.Created) != 2 {
		t.Fatalf("first pass = %+v", first)
	}
	assertNoSymlinks(t, f.sink)
	if got := readFile(t, filepath.Join(f.sink, "alpha", "alias.md")); got != "extra\n" {
		t.Errorf("symlinked file copied as %q", got)
	}
	if got := readFile(t, filepath.Join(f.sink, "alpha", "linked", "a.md")); got != "a\n" {
		t.Errorf("symlinked dir copied as %q", got)
	}
	ageTree(t, f.sink)
	before, manifestBefore := snapshotTree(t, f.sink), f.manifestBytes()

	second := f.run(req)
	if len(second.Created)+len(second.Refreshed)+len(second.Removed)+len(second.Relinked) != 0 || len(second.Warnings) != 0 || len(second.Skipped) != 0 {
		t.Errorf("second pass changed something: %+v", second)
	}
	if want := []string{"alpha", "beta"}; !reflect.DeepEqual(second.Materialized, want) {
		t.Errorf("Materialized = %v, want %v", second.Materialized, want)
	}
	if after := snapshotTree(t, f.sink); !reflect.DeepEqual(before, after) {
		t.Errorf("second pass wrote to the sink:\nbefore=%v\nafter=%v", before, after)
	}
	if f.manifestBytes() != manifestBefore {
		t.Errorf("manifest rewritten")
	}
	m := f.manifest()
	if len(m.Copies) != 2 || len(m.Targets) != 0 || !strings.HasPrefix(m.Copies["alpha"].Fingerprint, "sha256:") {
		t.Errorf("manifest = %+v", m)
	}
}

func TestRunCopyModeSameContentNewSourcePath(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", map[string]string{"SKILL.md": "s\n", "sub/x.md": "x\n"})
	f.run(f.request(DeliverCopy, alpha))
	ageTree(t, f.sink)
	before := snapshotTree(t, f.sink)

	// The same content under a new, unrelated root (a pinned pack bump).
	root2 := filepath.Join(t.TempDir(), "cache2", "skills")
	moved := writeSkillTree(t, root2, "alpha", map[string]string{"SKILL.md": "s\n", "sub/x.md": "x\n"})
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(moved.Source, "SKILL.md"), later, later); err != nil {
		t.Fatal(err)
	}
	res := f.run(Request{SinkDir: f.sink, Desired: []SkillEntry{moved}, OwnedRoots: []string{root2}, Delivery: DeliverCopy})
	if len(res.Created)+len(res.Refreshed)+len(res.Removed) != 0 {
		t.Errorf("pass rewrote an unchanged skill: %+v", res)
	}
	if after := snapshotTree(t, f.sink); !reflect.DeepEqual(before, after) {
		t.Errorf("sink changed although only the source path moved")
	}
}

func TestRunCopyModeRefreshesChangedSkillOnly(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", map[string]string{"SKILL.md": "one\n", "sub/x.md": "xx\n"})
	beta := f.skill("beta", skillFiles("beta\n"))
	req := f.request(DeliverCopy, alpha, beta)
	f.run(req)
	ageTree(t, f.sink)
	betaBefore := snapshotTree(t, filepath.Join(f.sink, "beta"))

	if err := os.WriteFile(filepath.Join(alpha.Source, "sub", "x.md"), []byte("xy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := f.run(req)
	if want := []string{"alpha"}; !reflect.DeepEqual(res.Refreshed, want) || len(res.Created)+len(res.Removed) != 0 {
		t.Fatalf("result = %+v, want only alpha refreshed", res)
	}
	if got := readFile(t, filepath.Join(f.sink, "alpha", "sub", "x.md")); got != "xy\n" {
		t.Errorf("alpha not refreshed: %q", got)
	}
	if !reflect.DeepEqual(betaBefore, snapshotTree(t, filepath.Join(f.sink, "beta"))) {
		t.Errorf("unchanged skill was rewritten")
	}
	assertNoTempNames(t, f.sink)
}

func TestRunCopyModeRefreshesDamagedCopy(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, dir string){
		"file removed":  func(t *testing.T, dir string) { _ = os.Remove(filepath.Join(dir, "sub", "x.md")) },
		"skill missing": func(t *testing.T, dir string) { _ = os.Remove(filepath.Join(dir, "SKILL.md")) },
		"file resized": func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "sub", "x.md"), []byte("longer than before\n"), 0o644)
		},
		"extra file": func(t *testing.T, dir string) { _ = os.WriteFile(filepath.Join(dir, "stray"), nil, 0o644) },
		"exec bit":   func(t *testing.T, dir string) { _ = os.Chmod(filepath.Join(dir, "sub", "x.md"), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCopyFixture(t)
			alpha := f.skill("alpha", map[string]string{"SKILL.md": "one\n", "sub/x.md": "xx\n"})
			req := f.request(DeliverCopy, alpha)
			f.run(req)
			damage(t, filepath.Join(f.sink, "alpha"))
			res := f.run(req)
			if want := []string{"alpha"}; !reflect.DeepEqual(res.Refreshed, want) {
				t.Fatalf("Refreshed = %v, want %v", res.Refreshed, want)
			}
			if got := readFile(t, filepath.Join(f.sink, "alpha", "sub", "x.md")); got != "xx\n" {
				t.Errorf("copy not repaired: %q", got)
			}
		})
	}
}

func TestRunCopyModeOldManifestShapeLoads(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	if err := os.MkdirAll(f.sink, 0o755); err != nil {
		t.Fatal(err)
	}
	// A link into a cache root that no longer exists and is not in the
	// current OwnedRoots: only the manifest says it is ours.
	oldTarget := filepath.Join(t.TempDir(), "old-cache", "alpha")
	if err := os.Symlink(oldTarget, filepath.Join(f.sink, "alpha")); err != nil {
		t.Fatal(err)
	}
	canonOld, _ := canonicalizePath(oldTarget)
	old, _ := json.Marshal(map[string]map[string]string{"targets": {"alpha": canonOld}})
	if err := os.WriteFile(filepath.Join(f.sink, ownershipManifestFile), old, 0o644); err != nil {
		t.Fatal(err)
	}

	res := f.run(f.request(DeliverCopy, alpha))
	if want := []string{"alpha"}; !reflect.DeepEqual(res.Refreshed, want) || len(res.Warnings) != 0 {
		t.Fatalf("result = %+v", res)
	}
	assertNoSymlinks(t, f.sink)
	m := f.manifest()
	if _, ok := m.Targets["alpha"]; ok || len(m.Copies) != 1 {
		t.Errorf("manifest = %+v, want alpha moved to copies", m)
	}
}

func TestRunLinkModeManifestHasNoCopiesKey(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	f.run(f.request(DeliverLink, alpha))
	if strings.Contains(f.manifestBytes(), "copies") {
		t.Errorf("link-mode manifest mentions copies: %s", f.manifestBytes())
	}
}

func TestRunCopyModeReplacesDanglingOwnedLink(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	if err := os.MkdirAll(f.sink, 0o755); err != nil {
		t.Fatal(err)
	}
	// Dangling, but its target lies under an owned root.
	if err := os.Symlink(filepath.Join(f.root, "gone", "alpha"), filepath.Join(f.sink, "alpha")); err != nil {
		t.Fatal(err)
	}
	res := f.run(f.request(DeliverCopy, alpha))
	if want := []string{"alpha"}; !reflect.DeepEqual(res.Refreshed, want) {
		t.Fatalf("Refreshed = %v", res.Refreshed)
	}
	assertNoSymlinks(t, f.sink)
	if got := readFile(t, filepath.Join(f.sink, "alpha", "SKILL.md")); !strings.Contains(got, "alpha") {
		t.Errorf("SKILL.md = %q", got)
	}
}

func TestRunCopyModeReplacesLiveOwnedLink(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	f.run(f.request(DeliverLink, alpha))
	res := f.run(f.request(DeliverCopy, alpha))
	if want := []string{"alpha"}; !reflect.DeepEqual(res.Refreshed, want) || len(res.Created) != 0 {
		t.Fatalf("result = %+v", res)
	}
	assertNoSymlinks(t, f.sink)
	assertNoTempNames(t, f.sink)
	if m := f.manifest(); len(m.Targets) != 0 || len(m.Copies) != 1 {
		t.Errorf("manifest = %+v", m)
	}
}

func TestRunCopyModeKeepsExternalLink(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	elsewhere := t.TempDir()
	if err := os.MkdirAll(f.sink, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.sink, "alpha")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	res := f.run(f.request(DeliverCopy, alpha))
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "alpha" || !strings.Contains(res.Skipped[0].Reason, "symlink") {
		t.Errorf("Skipped = %+v", res.Skipped)
	}
	if got, err := os.Readlink(link); err != nil || got != elsewhere {
		t.Errorf("external link changed: %q %v", got, err)
	}
}

func TestRunCopyModePrunesUndesiredCopy(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	beta := f.skill("beta", skillFiles("beta\n"))
	f.run(f.request(DeliverCopy, alpha, beta))

	res := f.run(f.request(DeliverCopy, alpha))
	if want := []string{"beta"}; !reflect.DeepEqual(res.Removed, want) {
		t.Fatalf("Removed = %v, want %v", res.Removed, want)
	}
	if _, err := os.Lstat(filepath.Join(f.sink, "beta")); !os.IsNotExist(err) {
		t.Errorf("beta still present: %v", err)
	}
	if _, ok := f.manifest().Copies["beta"]; ok {
		t.Errorf("beta still recorded")
	}
	if _, err := os.Lstat(filepath.Join(f.sink, "alpha", "SKILL.md")); err != nil {
		t.Errorf("alpha damaged: %v", err)
	}
}

func TestRunCopyModeNeverTouchesHandPlacedDirOrFile(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	beta := f.skill("beta", skillFiles("beta\n"))
	for p, content := range map[string]string{
		"mine/SKILL.md":  "mine\n",    // hand-placed, never desired
		"alpha/SKILL.md": "custom\n",  // hand-placed at a desired name
		"notes.txt":      "keep me\n", // a plain file
		".hidden/x":      "x\n",       // a dot directory that is not ours
	} {
		full := filepath.Join(f.sink, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ageTree(t, f.sink)
	handBefore := snapshotTree(t, f.sink)

	res := f.run(f.request(DeliverCopy, alpha, beta))
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "alpha" {
		t.Errorf("Skipped = %+v, want alpha only", res.Skipped)
	}
	if want := []string{"beta"}; !reflect.DeepEqual(res.Created, want) {
		t.Errorf("Created = %v, want %v", res.Created, want)
	}
	after := snapshotTree(t, f.sink)
	for _, rel := range []string{"mine", "mine/SKILL.md", "alpha", "alpha/SKILL.md", "notes.txt", ".hidden", ".hidden/x"} {
		if !reflect.DeepEqual(handBefore[rel], after[rel]) {
			t.Errorf("%s changed: %+v -> %+v", rel, handBefore[rel], after[rel])
		}
	}

	// Pruning pass: nothing desired. Hand-placed content still stays.
	res = f.run(f.request(DeliverCopy))
	if want := []string{"beta"}; !reflect.DeepEqual(res.Removed, want) {
		t.Errorf("Removed = %v, want %v", res.Removed, want)
	}
	for _, rel := range []string{"mine/SKILL.md", "alpha/SKILL.md", "notes.txt", ".hidden/x"} {
		if _, err := os.Lstat(filepath.Join(f.sink, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s was removed: %v", rel, err)
		}
	}
}

func TestRunCopyModeRecordedCopyReplacedByFileIsLeftAlone(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	f.run(f.request(DeliverCopy, alpha))
	path := filepath.Join(f.sink, "alpha")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := f.run(f.request(DeliverCopy, alpha))
	if len(res.Skipped) != 1 || res.Skipped[0].Name != "alpha" {
		t.Errorf("Skipped = %+v", res.Skipped)
	}
	if got := readFile(t, path); got != "mine\n" {
		t.Errorf("file overwritten: %q", got)
	}
	if _, ok := f.manifest().Copies["alpha"]; ok {
		t.Errorf("stale record kept")
	}
	// Undesired now: the user's file must still survive.
	f.run(f.request(DeliverCopy))
	if got := readFile(t, path); got != "mine\n" {
		t.Errorf("file removed by prune: %q", got)
	}
}

func TestRunCopyModeUnsafeSourceSkipsOnlyThatSkill(t *testing.T) {
	f := newCopyFixture(t)
	good := f.skill("good", skillFiles("good\n"))
	bad := f.skill("bad", skillFiles("bad\n"))
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bad.Source, "leak.md")); err != nil {
		t.Fatal(err)
	}
	loop := f.skill("loop", skillFiles("loop\n"))
	if err := os.MkdirAll(filepath.Join(loop.Source, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(loop.Source, "sub", "back")); err != nil {
		t.Fatal(err)
	}
	dangling := f.skill("dangling", skillFiles("dangling\n"))
	if err := os.Symlink("nowhere", filepath.Join(dangling.Source, "broken")); err != nil {
		t.Fatal(err)
	}
	missing := SkillEntry{Name: "missing", Source: filepath.Join(f.root, "missing")}

	res := f.run(f.request(DeliverCopy, good, bad, loop, dangling, missing))
	if want := []string{"good"}; !reflect.DeepEqual(res.Created, want) {
		t.Errorf("Created = %v, want %v", res.Created, want)
	}
	gotSkipped := map[string]string{}
	for _, s := range res.Skipped {
		gotSkipped[s.Name] = s.Reason
	}
	for _, name := range []string{"bad", "loop", "dangling", "missing"} {
		if !strings.Contains(gotSkipped[name], "source tree not copyable") {
			t.Errorf("%s: Skipped reason = %q", name, gotSkipped[name])
		}
		if _, err := os.Lstat(filepath.Join(f.sink, name)); !os.IsNotExist(err) {
			t.Errorf("%s left an entry: %v", name, err)
		}
	}
	if len(res.Warnings) != 4 {
		t.Errorf("Warnings = %v, want 4", res.Warnings)
	}
	assertNoTempNames(t, f.sink)

	// An existing entry is left as it is when its source turns unsafe.
	if err := os.Remove(filepath.Join(bad.Source, "leak.md")); err != nil {
		t.Fatal(err)
	}
	f.run(f.request(DeliverCopy, bad))
	before := snapshotTree(t, filepath.Join(f.sink, "bad"))
	if err := os.Symlink(outside, filepath.Join(bad.Source, "leak.md")); err != nil {
		t.Fatal(err)
	}
	res = f.run(f.request(DeliverCopy, bad))
	if len(res.Skipped) != 1 || len(res.Refreshed)+len(res.Removed) != 0 {
		t.Errorf("result = %+v", res)
	}
	if !reflect.DeepEqual(before, snapshotTree(t, filepath.Join(f.sink, "bad"))) {
		t.Errorf("existing copy was modified")
	}
}

func TestRunCopyModeModes(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", map[string]string{"SKILL.md": "a\n", "sub/data.txt": "d\n", "sub/tool.sh": "#!/bin/sh\n"})
	for p, mode := range map[string]os.FileMode{
		"SKILL.md":     0o600,
		"sub/data.txt": 0o600,
		"sub/tool.sh":  0o700,
		"sub":          0o700,
	} {
		if err := os.Chmod(filepath.Join(alpha.Source, filepath.FromSlash(p)), mode); err != nil {
			t.Fatal(err)
		}
	}
	f.run(f.request(DeliverCopy, alpha))
	for p, want := range map[string]os.FileMode{
		"":             0o755,
		"SKILL.md":     0o644,
		"sub":          0o755,
		"sub/data.txt": 0o644,
		"sub/tool.sh":  0o755,
	} {
		info, err := os.Lstat(filepath.Join(f.sink, "alpha", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%q mode = %v, want %v", p, info.Mode().Perm(), want)
		}
	}
	// The mode of the copy does not make the next pass rewrite it.
	if res := f.run(f.request(DeliverCopy, alpha)); len(res.Refreshed)+len(res.Created) != 0 {
		t.Errorf("second pass rewrote: %+v", res)
	}
}

func TestRunCopyModeDryRunWritesNothing(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	beta := f.skill("beta", skillFiles("beta\n"))
	gamma := f.skill("gamma", skillFiles("gamma\n"))
	dry := f.request(DeliverCopy, alpha, beta, gamma)
	dry.DryRun = true

	// A sink that does not exist yet stays absent.
	res := f.run(dry)
	if want := []string{"alpha", "beta", "gamma"}; !reflect.DeepEqual(res.Created, want) {
		t.Errorf("Created = %v, want %v", res.Created, want)
	}
	if _, err := os.Lstat(f.sink); !os.IsNotExist(err) {
		t.Fatalf("dry run created the sink: %v", err)
	}

	// A populated sink: stale copy, gc link, undesired copy, leftover dir.
	f.run(f.request(DeliverCopy, alpha, beta))
	extra := f.skill("extra", skillFiles("extra\n"))
	f.run(f.request(DeliverCopy, alpha, beta, extra))
	if err := os.RemoveAll(filepath.Join(f.sink, "beta")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(beta.Source), filepath.Join(f.sink, "beta")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alpha.Source, "SKILL.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.sink, ".alpha.tmp.0123456789abcdef"), 0o755); err != nil {
		t.Fatal(err)
	}
	ageTree(t, f.sink)
	before, manifestBefore := snapshotTree(t, f.sink), f.manifestBytes()

	dry = f.request(DeliverCopy, alpha, beta, gamma)
	dry.DryRun = true
	res = f.run(dry)
	if want := []string{"alpha", "beta"}; !reflect.DeepEqual(res.Refreshed, want) {
		t.Errorf("Refreshed = %v, want %v", res.Refreshed, want)
	}
	if want := []string{"gamma"}; !reflect.DeepEqual(res.Created, want) {
		t.Errorf("Created = %v, want %v", res.Created, want)
	}
	if want := []string{"extra"}; !reflect.DeepEqual(res.Removed, want) {
		t.Errorf("Removed = %v, want %v", res.Removed, want)
	}
	if !reflect.DeepEqual(before, snapshotTree(t, f.sink)) || f.manifestBytes() != manifestBefore {
		t.Errorf("dry run changed the sink")
	}
}

func TestRunLinkModeConvergesRecordedCopyToLink(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	beta := f.skill("beta", skillFiles("beta\n"))
	f.run(f.request(DeliverCopy, alpha, beta))

	res := f.run(f.request(DeliverLink, alpha))
	if want := []string{"alpha"}; !reflect.DeepEqual(res.Relinked, want) {
		t.Errorf("Relinked = %v, want %v", res.Relinked, want)
	}
	if want := []string{"beta"}; !reflect.DeepEqual(res.Removed, want) {
		t.Errorf("Removed = %v, want %v", res.Removed, want)
	}
	if got, err := os.Readlink(filepath.Join(f.sink, "alpha")); err != nil || got != alpha.Source {
		t.Errorf("alpha link = %q (%v), want %q", got, err, alpha.Source)
	}
	if _, err := os.Lstat(filepath.Join(f.sink, "beta")); !os.IsNotExist(err) {
		t.Errorf("beta still present: %v", err)
	}
	assertNoTempNames(t, f.sink)
	m := f.manifest()
	if len(m.Copies) != 0 || m.Targets["alpha"] == "" {
		t.Errorf("manifest = %+v", m)
	}
	if strings.Contains(f.manifestBytes(), "copies") {
		t.Errorf("empty copies map serialized: %s", f.manifestBytes())
	}
	// And the link-mode pass is now idempotent again.
	if res := f.run(f.request(DeliverLink, alpha)); len(res.Relinked)+len(res.Created)+len(res.Removed) != 0 {
		t.Errorf("second link pass changed: %+v", res)
	}
}

func TestRunCopyModeRemovesCrashLeftoversOfOwnNamesOnly(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", skillFiles("alpha\n"))
	f.run(f.request(DeliverCopy, alpha))
	mine := []string{".alpha.tmp.0123456789abcdef", ".alpha.old.fedcba9876543210"}
	notMine := []string{".other.tmp.0123456789abcdef", ".alpha.tmp.short", ".alpha.keep"}
	for _, n := range append(append([]string{}, mine...), notMine...) {
		if err := os.MkdirAll(filepath.Join(f.sink, n, "inner"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	res := f.run(f.request(DeliverCopy, alpha))
	if len(res.Created)+len(res.Refreshed)+len(res.Removed) != 0 {
		t.Errorf("leftover cleanup was reported as a change: %+v", res)
	}
	for _, n := range mine {
		if _, err := os.Lstat(filepath.Join(f.sink, n)); !os.IsNotExist(err) {
			t.Errorf("%s not removed (%v)", n, err)
		}
	}
	for _, n := range notMine {
		if _, err := os.Lstat(filepath.Join(f.sink, n)); err != nil {
			t.Errorf("%s was touched: %v", n, err)
		}
	}
}

func TestRunCopyModeLegacyStubLookalikeIsNotMigratedAway(t *testing.T) {
	f := newCopyFixture(t)
	// A pack skill whose bytes equal a v0.15.0 stub.
	stub := f.skill("gc-work", map[string]string{"SKILL.md": legacyStubBodies["gc-work"]})
	req := f.request(DeliverCopy, stub)
	req.LegacyNames = LegacyStubNames()
	f.run(req)
	ageTree(t, f.sink)
	before := snapshotTree(t, f.sink)
	res := f.run(req)
	if len(res.LegacyMigrated) != 0 || len(res.Created)+len(res.Refreshed) != 0 {
		t.Errorf("second pass = %+v", res)
	}
	if !reflect.DeepEqual(before, snapshotTree(t, f.sink)) {
		t.Errorf("stub-shaped copy was rewritten")
	}

	// A real, unrecorded legacy stub is still migrated and replaced.
	f2 := newCopyFixture(t)
	stub2 := f2.skill("gc-work", skillFiles("new\n"))
	dir := filepath.Join(f2.sink, "gc-work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(legacyStubBodies["gc-work"]), 0o644); err != nil {
		t.Fatal(err)
	}
	req2 := f2.request(DeliverCopy, stub2)
	req2.LegacyNames = LegacyStubNames()
	res = f2.run(req2)
	if want := []string{"gc-work"}; !reflect.DeepEqual(res.LegacyMigrated, want) || !reflect.DeepEqual(res.Created, want) {
		t.Errorf("result = %+v", res)
	}
}

func TestWalkSkillTreeFingerprintIgnoresPathAndMtime(t *testing.T) {
	files := map[string]string{"SKILL.md": "s\n", "a/b.md": "b\n"}
	e1 := writeSkillTree(t, filepath.Join(t.TempDir(), "one"), "x", files)
	e2 := writeSkillTree(t, filepath.Join(t.TempDir(), "two"), "x", files)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(e2.Source, "a", "b.md"), later, later); err != nil {
		t.Fatal(err)
	}
	c1, c2 := loadCopySource(e1.Source), loadCopySource(e2.Source)
	if c1.err != nil || c2.err != nil || c1.fingerprint != c2.fingerprint {
		t.Fatalf("fingerprints differ: %v %v / %q %q", c1.err, c2.err, c1.fingerprint, c2.fingerprint)
	}
	if err := os.WriteFile(filepath.Join(e2.Source, "a", "b.md"), []byte("B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c3 := loadCopySource(e2.Source); c3.fingerprint == c1.fingerprint {
		t.Errorf("fingerprint ignores content")
	}
	if err := os.Chmod(filepath.Join(e2.Source, "a", "b.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e2.Source, "a", "b.md"), []byte("b\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c4 := loadCopySource(e2.Source); c4.fingerprint == c1.fingerprint {
		t.Errorf("fingerprint ignores the executable bit")
	}
}

func TestWalkSkillTreeListsFingerprintAndCopySetsIdentically(t *testing.T) {
	f := newCopyFixture(t)
	alpha := f.skill("alpha", map[string]string{"SKILL.md": "s\n", "d/x.md": "x\n"})
	if err := os.Symlink("d", filepath.Join(alpha.Source, "dlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("SKILL.md", filepath.Join(alpha.Source, "flink")); err != nil {
		t.Fatal(err)
	}
	f.run(f.request(DeliverCopy, alpha))
	cs := loadCopySource(alpha.Source)
	if cs.err != nil {
		t.Fatal(cs.err)
	}
	var wantRels []string
	for _, e := range cs.entries {
		wantRels = append(wantRels, e.Rel)
	}
	var gotRels []string
	for rel := range snapshotTree(t, filepath.Join(f.sink, "alpha")) {
		if rel != "." {
			gotRels = append(gotRels, filepath.ToSlash(rel))
		}
	}
	sort.Strings(wantRels)
	sort.Strings(gotRels)
	if !reflect.DeepEqual(wantRels, gotRels) {
		t.Errorf("copy has %v, walker listed %v", gotRels, wantRels)
	}
	if !copyShapeMatches(filepath.Join(f.sink, "alpha"), cs.entries) {
		t.Errorf("shape of the fresh copy does not match its own walk")
	}
}

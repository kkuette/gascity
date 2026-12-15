//go:build !windows

package fsys

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// publishTempFiles lists the temporaries a publish leaves in dir.
func publishTempFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".*.publish-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// otherFileHolds reports whether a file of dir other than skip holds want.
func otherFileHolds(dir, skip, want string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if path == skip || e.IsDir() || e.Name() == ".publish.lock" {
			continue
		}
		if got, err := os.ReadFile(path); err == nil && strings.Contains(string(got), want) {
			return true
		}
	}
	return false
}

// A reader of newPath must see either no file or the whole file: the copy goes
// to a temporary that is renamed into place once complete. The source is a
// FIFO so that the test controls when the copy is half done.
func TestPublishNewWithoutHardLinksNeverShowsAPartialTarget(t *testing.T) {
	refuseHardLinks(t)
	dir := t.TempDir()
	src := filepath.Join(dir, ".tmp-src")
	if err := syscall.Mkfifo(src, 0o640); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	dst := filepath.Join(dir, "published")

	done := make(chan error, 1)
	go func() { done <- PublishNew(src, dst) }()

	// Opening the write end blocks until the copy opens the read end.
	w, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = w.Close() // unblocks the goroutine with an EOF if an assertion failed
			<-done
		}
	}()

	if _, err := w.WriteString("partial"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !otherFileHolds(dir, src, "partial") {
		if time.Now().After(deadline) {
			t.Fatal("the copy never wrote the bytes it had read")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("target exists while the copy is half done: Lstat err = %v", err)
	}

	if _, err := w.WriteString(" and the rest"); err != nil {
		t.Fatal(err)
	}
	closed = true
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("PublishNew: %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "partial and the rest" {
		t.Fatalf("published content = %q, %v; want the whole source", got, err)
	}
	if left := publishTempFiles(t, dir); len(left) != 0 {
		t.Fatalf("temporaries left behind: %v", left)
	}
}

func TestPublishNewWithoutHardLinksHasOneWinner(t *testing.T) {
	refuseHardLinks(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "published")
	const writers = 8

	srcs := make([]string, writers)
	for i := range srcs {
		srcs[i] = filepath.Join(dir, "src-"+string(rune('a'+i)))
		if err := os.WriteFile(srcs[i], []byte("writer "+string(rune('a'+i))+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	errs := make([]error, writers)
	var ready, wg sync.WaitGroup
	start := make(chan struct{})
	ready.Add(writers)
	wg.Add(writers)
	for i := range srcs {
		go func() {
			defer wg.Done()
			ready.Done()
			<-start
			errs[i] = PublishNew(srcs[i], dst)
		}()
	}
	ready.Wait()
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			if winner >= 0 {
				t.Fatalf("writers %d and %d both won", winner, i)
			}
			winner = i
		case !os.IsExist(err):
			t.Fatalf("writer %d: err = %v, want nil or an os.IsExist error", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no writer won")
	}
	want := "writer " + string(rune('a'+winner)) + "\n"
	if got, err := os.ReadFile(dst); err != nil || string(got) != want {
		t.Fatalf("published content = %q, %v; want the winner's %q", got, err, want)
	}
	if left := publishTempFiles(t, dir); len(left) != 0 {
		t.Fatalf("temporaries left behind: %v", left)
	}
}

// The temporary is created by os.CreateTemp with mode 0600 and the umask
// applies to creates: the published file must still carry the source's mode.
// The umask is process-wide, hence no t.Parallel.
func TestPublishNewWithoutHardLinksIgnoresTheUmask(t *testing.T) {
	refuseHardLinks(t)
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	src := writeSource(t, dir, "id\n", 0o640)
	dst := filepath.Join(dir, "published")

	if err := PublishNew(src, dst); err != nil {
		t.Fatalf("PublishNew: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("published mode = %v, want the source's 0640 despite the umask", info.Mode().Perm())
	}
}

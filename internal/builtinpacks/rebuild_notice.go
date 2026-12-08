package builtinpacks

import (
	"fmt"
	"io"
	"os"
)

// rebuildNoticeOut is where ReportInvalidCacheRebuild writes. Tests replace it
// through SetRebuildNoticeOutput.
var rebuildNoticeOut io.Writer = os.Stderr

// SetRebuildNoticeOutput overrides the destination of the cache rebuild notice
// and returns a function that restores the previous one. Tests use it to
// capture the line deterministically.
func SetRebuildNoticeOutput(w io.Writer) (restore func()) {
	prev := rebuildNoticeOut
	rebuildNoticeOut = w
	return func() { rebuildNoticeOut = prev }
}

// ReportInvalidCacheRebuild writes one line saying that the bundled pack cache
// at dir failed validation with validationErr and is about to be rebuilt. An
// absent cache is the normal first-use case and says nothing: only a cache that
// is present and rejected is reported, because that is the one that comes back
// every session when something keeps altering it.
func ReportInvalidCacheRebuild(dir string, validationErr error) {
	if validationErr == nil {
		return
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return
	}
	fmt.Fprintf(rebuildNoticeOut, "gc: bundled pack cache %s is invalid, rebuilding it: %v\n", dir, validationErr) //nolint:errcheck // best-effort stderr
}

package nudgequeue

import (
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/platform/localsocket"
)

func TestWakeSocketPathStaysInCityByDefault(t *testing.T) {
	t.Setenv(localsocket.DirEnv, "")
	cityPath := filepath.Join(string(filepath.Separator)+"gc", "cities", "smb-city")
	want := citylayout.RuntimePath(cityPath, "nudges", "wake.sock")
	if got := WakeSocketPath(cityPath); got != want {
		t.Fatalf("WakeSocketPath(%q) = %q, want %q", cityPath, got, want)
	}
}

func TestWakeSocketPathHonorsLocalSocketDir(t *testing.T) {
	socketDir := filepath.Join(string(filepath.Separator)+"run", "gc", "sockets")
	t.Setenv(localsocket.DirEnv, socketDir)
	cityPath := filepath.Join(string(filepath.Separator)+"gc", "cities", "smb-city")

	got := WakeSocketPath(cityPath)
	if want := filepath.Join(socketDir, "gascity-nudge"); filepath.Dir(got) != want {
		t.Fatalf("WakeSocketPath(%q) = %q, want a name under %q", cityPath, got, want)
	}
}

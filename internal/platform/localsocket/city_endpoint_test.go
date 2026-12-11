package localsocket

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCityEndpointKeepsCanonicalPathWithoutOverride(t *testing.T) {
	t.Setenv(DirEnv, "")
	canonical := filepath.Join(string(filepath.Separator)+"city", ".gc", "controller.sock")
	if got := CityEndpoint("gascity-controller", canonical, "/city"); got != canonical {
		t.Fatalf("CityEndpoint = %q, want the canonical %q", got, canonical)
	}
}

func TestCityEndpointFallsBackWhenCanonicalIsTooLong(t *testing.T) {
	t.Setenv(DirEnv, "")
	canonical := string(filepath.Separator) + strings.Repeat("c", PathLimit+1)
	got := CityEndpoint("gascity-controller", canonical, "/city")
	if want := FallbackDir("gascity-controller"); filepath.Dir(got) != want {
		t.Fatalf("CityEndpoint = %q, want a name under %q", got, want)
	}
}

func TestCityEndpointHonorsOverrideEvenForShortCanonicalPath(t *testing.T) {
	root := shortTempDir(t)
	t.Setenv(DirEnv, root)
	canonical := filepath.Join(string(filepath.Separator)+"city", ".gc", "controller.sock")

	got := CityEndpoint("gascity-controller", canonical, "/city")
	if want := filepath.Join(root, "gascity-controller"); filepath.Dir(got) != want {
		t.Fatalf("CityEndpoint = %q, want a name under %q", got, want)
	}
	if again := CityEndpoint("gascity-controller", canonical, "/city"); again != got {
		t.Fatalf("CityEndpoint is not stable: %q then %q", got, again)
	}
	if other := CityEndpoint("gascity-controller", canonical, "/other-city"); other == got {
		t.Fatalf("two cities share the endpoint %q", got)
	}
	if nudge := CityEndpoint("gascity-nudge", canonical, "/city"); nudge == got {
		t.Fatalf("two endpoint families share %q", got)
	}
}

func TestOverriddenCityEndpointListensAndDials(t *testing.T) {
	t.Setenv(DirEnv, shortTempDir(t))
	sock := CityEndpoint("gascity-controller", "/unused/.gc/controller.sock", "/city")

	lis, err := Listen(sock, Options{DirMode: 0o700, SocketMode: 0o600})
	if err != nil {
		t.Fatalf("Listen(%q): %v", sock, err)
	}
	defer lis.Close() //nolint:errcheck // test cleanup
	go func() {
		if conn, acceptErr := lis.Accept(); acceptErr == nil {
			conn.Close() //nolint:errcheck // test cleanup
		}
	}()
	conn, err := Dial(sock, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial(%q): %v", sock, err)
	}
	conn.Close() //nolint:errcheck // test cleanup
}

func TestRelativeOverrideIsRefused(t *testing.T) {
	t.Setenv(DirEnv, "relative/sockets")
	sock := CityEndpoint("gascity-controller", "/unused/.gc/controller.sock", "/city")

	if _, err := Listen(sock, Options{}); err == nil || !strings.Contains(err.Error(), DirEnv) {
		t.Fatalf("Listen with a relative %s: err = %v, want an error naming it", DirEnv, err)
	}
	if _, err := Dial(sock, time.Second); err == nil || !strings.Contains(err.Error(), DirEnv) {
		t.Fatalf("Dial with a relative %s: err = %v, want an error naming it", DirEnv, err)
	}
}

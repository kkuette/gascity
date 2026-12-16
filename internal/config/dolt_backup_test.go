package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

// TestDoltBackupValidationBothLoadPaths pins the [dolt] backup setting and its
// load-time validation on both load paths: Parse (one layer) and
// LoadWithIncludes (the composed root, including a fragment-supplied value).
func TestDoltBackupValidationBothLoadPaths(t *testing.T) {
	checkErr := func(t *testing.T, label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected an error for [dolt] backup = \"off\"", label)
		}
		for _, want := range []string{"dolt.backup", "managed", "external"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error %q does not mention %q", label, err, want)
			}
		}
	}

	t.Run("Parse rejects unknown value", func(t *testing.T) {
		_, err := Parse([]byte("[dolt]\nbackup = \"off\"\n"))
		checkErr(t, "Parse", err)
	})

	t.Run("LoadWithIncludes rejects unknown value", func(t *testing.T) {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte("[workspace]\nname = \"test\"\n\n[dolt]\nbackup = \"off\"\n")
		_, _, err := LoadWithIncludes(fs, "/city/city.toml")
		checkErr(t, "LoadWithIncludes", err)
	})

	t.Run("LoadWithIncludes rejects unknown value from an included fragment", func(t *testing.T) {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte("include = [\"fragment.toml\"]\n\n[workspace]\nname = \"test\"\n")
		fs.Files["/city/fragment.toml"] = []byte("[dolt]\nbackup = \"off\"\n")
		_, _, err := LoadWithIncludes(fs, "/city/city.toml")
		checkErr(t, "LoadWithIncludes fragment", err)
	})

	t.Run("accepted values and accessors", func(t *testing.T) {
		cases := []struct {
			name          string
			backup        string // raw TOML value; empty means the key is omitted
			wantEffective string
			wantExternal  bool
		}{
			{"absent", "", DoltBackupManaged, false},
			{"managed", "managed", DoltBackupManaged, false},
			{"external", "external", DoltBackupExternal, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				layer := "[workspace]\nname = \"test\"\n"
				if tc.backup != "" {
					layer += "\n[dolt]\nbackup = \"" + tc.backup + "\"\n"
				}
				cfg, err := Parse([]byte(layer))
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				if got := cfg.Dolt.EffectiveBackup(); got != tc.wantEffective {
					t.Fatalf("Parse: EffectiveBackup = %q, want %q", got, tc.wantEffective)
				}
				if got := cfg.Dolt.BackupsExternal(); got != tc.wantExternal {
					t.Fatalf("Parse: BackupsExternal = %v, want %v", got, tc.wantExternal)
				}

				fs := fsys.NewFake()
				fs.Files["/city/city.toml"] = []byte(layer)
				cfg, _, err = LoadWithIncludes(fs, "/city/city.toml")
				if err != nil {
					t.Fatalf("LoadWithIncludes: %v", err)
				}
				if got := cfg.Dolt.EffectiveBackup(); got != tc.wantEffective {
					t.Fatalf("LoadWithIncludes: EffectiveBackup = %q, want %q", got, tc.wantEffective)
				}
				if got := cfg.Dolt.BackupsExternal(); got != tc.wantExternal {
					t.Fatalf("LoadWithIncludes: BackupsExternal = %v, want %v", got, tc.wantExternal)
				}
			})
		}
		if got := (DoltConfig{}).EffectiveBackup(); got != DoltBackupManaged {
			t.Fatalf("zero-value EffectiveBackup = %q, want %q", got, DoltBackupManaged)
		}
		if (DoltConfig{}).BackupsExternal() {
			t.Fatalf("zero-value BackupsExternal = true, want false")
		}
	})
}

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/fsys"
)

const wantDoctorExternalDoltBackupMessage = `Dolt backups are managed outside gc ([dolt] backup = "external"); this assumes a backup of the Dolt data exists outside gc`

func doctorCheckByName(checks []doctor.Check, name string) doctor.Check {
	for _, c := range checks {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

// buildDoctorChecks wires the five backup checks to the city's [dolt] backup
// setting: with "external" on an empty city each returns the shared OK
// message, including the per-rig check and proxied-backup-coverage when a
// proxied scope exists.
func TestBuildDoctorChecksExternalBackupChecksUseSharedMessage(t *testing.T) {
	clearInheritedBeadsEnv(t)

	cityDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(`[workspace]
name = "demo"

[dolt]
backup = "external"

[[rigs]]
name = "managed"
path = "managed"
prefix = "ma"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeDoctorProxiedScope(t, cityDir, "hq")
	rigDir := filepath.Join(cityDir, "managed")
	if err := os.MkdirAll(filepath.Join(rigDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := contract.EnsureCanonicalMetadata(fsys.OSFS{}, filepath.Join(rigDir, ".beads", "metadata.json"), contract.MetadataState{
		Database:     "dolt",
		Backend:      "dolt",
		DoltMode:     "server",
		DoltDatabase: "ma",
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_DOLT", "skip")
	t.Setenv("PATH", filepath.Join(cityDir, "empty-path"))

	old := doctorBeadStorePreflight
	t.Cleanup(func() { doctorBeadStorePreflight = old })
	doctorBeadStorePreflight = func(string, func(string) (beads.Store, error)) error { return nil }

	cfg := &config.City{
		Workspace: config.Workspace{Name: "demo"},
		Dolt:      config.DoltConfig{Backup: config.DoltBackupExternal},
		Rigs: []config.Rig{
			{Name: "managed", Path: "managed", Prefix: "ma"},
		},
	}
	checks := buildDoctorChecks(cityDir, cfg, nil, buildDoctorChecksOpts{
		SkipCityDoltCheck:    true,
		SkipManagedDoltCheck: true,
	})

	wantNames := []string{
		"rig:managed:dolt-backup",
		"proxied-backup-coverage",
		"bd-backup-size",
		"bd-backup-state",
		"bd-backup-freshness",
	}
	for _, name := range wantNames {
		name := name
		t.Run(name, func(t *testing.T) {
			check := doctorCheckByName(checks, name)
			if check == nil {
				t.Fatalf("check %q is not registered", name)
			}
			r := check.Run(&doctor.CheckContext{CityPath: cityDir})
			if r.Status != doctor.StatusOK {
				t.Fatalf("status = %v, want OK; message = %q", r.Status, r.Message)
			}
			if r.Message != wantDoctorExternalDoltBackupMessage {
				t.Fatalf("message = %q, want %q", r.Message, wantDoctorExternalDoltBackupMessage)
			}
			if r.FixHint != "" {
				t.Fatalf("FixHint = %q, want empty", r.FixHint)
			}
			if len(r.Details) != 0 {
				t.Fatalf("Details = %v, want empty", r.Details)
			}
			if r.Payload != nil {
				t.Fatalf("Payload = %v, want nil", r.Payload)
			}
		})
	}
}

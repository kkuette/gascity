package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

const wantExternalDoltBackupMessage = `Dolt backups are managed outside gc ([dolt] backup = "external"); this assumes a backup of the Dolt data exists outside gc`

func assertExternalDoltBackupResult(t *testing.T, r *CheckResult) {
	t.Helper()
	if r.Status != StatusOK {
		t.Fatalf("status = %v, want StatusOK; message = %q", r.Status, r.Message)
	}
	if r.Message != wantExternalDoltBackupMessage {
		t.Fatalf("message = %q, want %q", r.Message, wantExternalDoltBackupMessage)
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
}

// With [dolt] backup = "external" each of the five backup checks returns OK
// with the shared message and its assumption, even on a city with no local
// backup signals at all, and without reading check-specific state.
func TestBackupChecksExternalMode(t *testing.T) {
	cfg := &config.City{Dolt: config.DoltConfig{Backup: config.DoltBackupExternal}}

	t.Run("rig dolt-backup", func(t *testing.T) {
		city := t.TempDir()
		rig := config.Rig{Name: "r1", Path: "rigs/r1"}
		c := NewDoltBackupCheck(city, rig, filepath.Join(city, ".beads", "dolt"))
		c.SetBackupMode(config.DoltBackupExternal)
		r := c.Run(&CheckContext{CityPath: city})
		if r.Name != "rig:r1:dolt-backup" {
			t.Fatalf("name = %q, want rig:r1:dolt-backup", r.Name)
		}
		assertExternalDoltBackupResult(t, r)
	})

	t.Run("bd-backup-size", func(t *testing.T) {
		city := t.TempDir()
		c := NewBdBackupSizeCheckForConfig(city, cfg, nil)
		r := c.Run(&CheckContext{CityPath: city})
		if r.Name != "bd-backup-size" {
			t.Fatalf("name = %q, want bd-backup-size", r.Name)
		}
		assertExternalDoltBackupResult(t, r)
	})

	t.Run("bd-backup-state", func(t *testing.T) {
		city := t.TempDir()
		c := NewBdBackupStateCheckForConfig(city, cfg, nil)
		r := c.Run(&CheckContext{CityPath: city})
		if r.Name != "bd-backup-state" {
			t.Fatalf("name = %q, want bd-backup-state", r.Name)
		}
		assertExternalDoltBackupResult(t, r)
	})

	t.Run("bd-backup-freshness", func(t *testing.T) {
		city := t.TempDir()
		c := NewBdBackupFreshnessCheckForConfig(city, cfg, nil)
		r := c.Run(&CheckContext{CityPath: city})
		if r.Name != "bd-backup-freshness" {
			t.Fatalf("name = %q, want bd-backup-freshness", r.Name)
		}
		assertExternalDoltBackupResult(t, r)
	})

	t.Run("proxied-backup-coverage reads no proxy state and calls no bd", func(t *testing.T) {
		city := t.TempDir()
		writeProxiedLocalScope(t, city, "hq")
		c := NewProxiedBackupCoverageCheckForConfig(city, cfg, nil, nil)
		if c == nil {
			t.Fatal("no check built for a proxied city")
		}
		liveCalls, statusCalls := 0, 0
		c.proxyLive = func(string) bool {
			liveCalls++
			return true
		}
		c.status = func(context.Context, *CheckContext, string, string) (bdBackupStatusReport, error) {
			statusCalls++
			return bdBackupStatusReport{}, errors.New("bd must not be called in external mode")
		}
		r := c.Run(&CheckContext{CityPath: city})
		if r.Name != "proxied-backup-coverage" {
			t.Fatalf("name = %q, want proxied-backup-coverage", r.Name)
		}
		assertExternalDoltBackupResult(t, r)
		if liveCalls != 0 || statusCalls != 0 {
			t.Fatalf("proxyLive calls = %d, status calls = %d, want 0 and 0", liveCalls, statusCalls)
		}
	})
}

// In external mode the shared message wins over the pre-existing external
// Dolt endpoint branch of DoltBackupCheck.
func TestDoltBackupCheckExternalModeOverridesExternalEndpoint(t *testing.T) {
	cityPath := t.TempDir()
	doltDataDir := filepath.Join(cityPath, ".beads", "dolt")
	rigPath := filepath.Join(cityPath, "rig")
	if err := os.MkdirAll(rigPath, 0o700); err != nil {
		t.Fatal(err)
	}
	writeRigMetadata(t, rigPath, "extdb")
	writeScopeConfig(t, cityPath, "issue_prefix: gc\ngc.endpoint_origin: managed_city\ndolt.auto-start: false\n")
	writeScopeConfig(t, rigPath, "issue_prefix: fe\ngc.endpoint_origin: explicit\ndolt.host: db.example.com\ndolt.port: \"3307\"\ndolt.auto-start: false\n")

	rig := config.Rig{Name: "extrig", Path: rigPath}
	c := NewDoltBackupCheck(cityPath, rig, doltDataDir)
	c.SetBackupMode(config.DoltBackupExternal)
	r := c.Run(&CheckContext{CityPath: cityPath})
	assertExternalDoltBackupResult(t, r)
	if strings.Contains(r.Message, "external Dolt endpoint") {
		t.Fatalf("message keeps the old endpoint text: %q", r.Message)
	}
}

// Omitted and managed values keep today's results on the same missing-signal
// city for all five checks.
func TestBackupChecksOmittedAndManagedUnchanged(t *testing.T) {
	for _, backup := range []string{"", config.DoltBackupManaged} {
		name := backup
		if name == "" {
			name = "omitted"
		}
		t.Run(name, func(t *testing.T) {
			cfg := &config.City{Dolt: config.DoltConfig{Backup: backup}}

			city := t.TempDir()
			rig := config.Rig{Name: "r1", Path: "rigs/r1"}
			db := NewDoltBackupCheck(city, rig, filepath.Join(city, ".beads", "dolt"))
			if backup != "" {
				db.SetBackupMode(backup)
			}
			dbr := db.Run(&CheckContext{CityPath: city})
			if dbr.Status != StatusWarning || !strings.Contains(dbr.Message, "no dolt backup registered") || dbr.FixHint == "" {
				t.Fatalf("dolt-backup = %v %q (hint %q), want today's warning with fix hint", dbr.Status, dbr.Message, dbr.FixHint)
			}

			size := NewBdBackupSizeCheckForConfig(city, cfg, nil).Run(&CheckContext{CityPath: city})
			if size.Status != StatusOK || size.Message != "no bd backup directory present across 1 managed scope" {
				t.Fatalf("bd-backup-size = %v %q, want today's empty-city OK", size.Status, size.Message)
			}

			state := NewBdBackupStateCheckForConfig(city, cfg, nil).Run(&CheckContext{CityPath: city})
			if state.Status != StatusOK || state.Message != "no corrupt-store quarantines or stale backup registrations" {
				t.Fatalf("bd-backup-state = %v %q, want today's OK", state.Status, state.Message)
			}

			fresh := NewBdBackupFreshnessCheckForConfig(city, cfg, nil).Run(&CheckContext{CityPath: city})
			if fresh.Status != StatusOK || fresh.Message != "all configured bd backups synced within 24h0m0s" {
				t.Fatalf("bd-backup-freshness = %v %q, want today's OK", fresh.Status, fresh.Message)
			}

			proxiedCity := t.TempDir()
			writeProxiedLocalScope(t, proxiedCity, "hq")
			pc := NewProxiedBackupCoverageCheckForConfig(proxiedCity, cfg, nil, nil)
			if pc == nil {
				t.Fatal("no proxied-backup-coverage check built")
			}
			now := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
			pc.now = func() time.Time { return now }
			statusCalls := 0
			pc.proxyLive = func(string) bool { return true }
			pc.status = func(context.Context, *CheckContext, string, string) (bdBackupStatusReport, error) {
				statusCalls++
				var report bdBackupStatusReport
				report.Dolt.Configured = true
				report.Dolt.BackupURL = "file:///backups/hq"
				report.Dolt.LastSync = now.Add(-time.Hour).Format(time.RFC3339)
				return report, nil
			}
			pr := pc.Run(&CheckContext{CityPath: proxiedCity})
			if statusCalls != 1 {
				t.Fatalf("bd status calls = %d, want 1 (check must still ask bd outside external mode)", statusCalls)
			}
			if pr.Status != StatusOK || !strings.Contains(pr.Message, "backed up through bd") {
				t.Fatalf("proxied-backup-coverage = %v %q, want today's coverage OK", pr.Status, pr.Message)
			}
			if pr.Message == wantExternalDoltBackupMessage {
				t.Fatalf("proxied-backup-coverage returned the external message with backup=%q", backup)
			}
		})
	}
}

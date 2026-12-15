package doctor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// writeOrderBackupExternalTestOrder writes the order "backup-order", which
// requires gc-managed Dolt backups.
func writeOrderBackupExternalTestOrder(t *testing.T, cityPath string) {
	t.Helper()
	writeOrderFiringRawOrder(t, cityPath, "backup-order", `[order]
exec = "true"
trigger = "cooldown"
interval = "30s"
requires_managed_dolt_backup = true
`)
}

// An order that requires gc-managed Dolt backups never fires in a city whose
// [dolt] backup is external: order-firing-current reports it inapplicable,
// never stale or never-fired, and leaves every other order monitored.
func TestOrderFiringCurrent_DoltBackupExternalOrderInapplicable(t *testing.T) {
	now := time.Date(2026, 5, 17, 12, 0, 0, 0, time.UTC)

	t.Run("external reports inapplicable and stays OK", func(t *testing.T) {
		cityPath, cfg := orderFiringTestCity(t)
		cfg.Dolt.Backup = config.DoltBackupExternal
		writeOrderBackupExternalTestOrder(t, cityPath)
		writeOrderFiringTestEvents(t, cityPath, events.Event{
			Type: events.ControllerStarted,
			Ts:   now.Add(-8 * time.Hour),
		})

		result := runOrderFiringCurrentTest(t, cfg, cityPath, now)
		if result.Status != StatusOK {
			t.Fatalf("status = %v, want OK; msg = %s; details = %v", result.Status, result.Message, result.Details)
		}
		details := strings.Join(result.Details, "\n")
		if !strings.Contains(details, "backup-order: inapplicable (dolt backup external)") {
			t.Fatalf("details = %v, want backup-order reported inapplicable (dolt backup external)", result.Details)
		}
		if strings.Contains(details, "never fired") || strings.Contains(details, "stale") {
			t.Fatalf("details = %v, an inapplicable order must not be counted as stale or never fired", result.Details)
		}
	})

	t.Run("external leaves other orders monitored", func(t *testing.T) {
		cityPath, cfg := orderFiringTestCity(t)
		cfg.Dolt.Backup = config.DoltBackupExternal
		writeOrderBackupExternalTestOrder(t, cityPath)
		writeOrderFiringTestOrder(t, cityPath, "ordinary", "cooldown", "30s")
		writeOrderFiringTestEvents(t, cityPath, events.Event{
			Type: events.ControllerStarted,
			Ts:   now.Add(-8 * time.Hour),
		})

		result := runOrderFiringCurrentTest(t, cfg, cityPath, now)
		if result.Status != StatusError {
			t.Fatalf("status = %v, want error for the stale ordinary order; msg = %s; details = %v", result.Status, result.Message, result.Details)
		}
		details := strings.Join(result.Details, "\n")
		if !strings.Contains(details, "backup-order: inapplicable (dolt backup external)") {
			t.Fatalf("details = %v, want backup-order reported inapplicable (dolt backup external)", result.Details)
		}
		if !strings.Contains(details, "ordinary:") || strings.Contains(details, "backup-order: never fired") {
			t.Fatalf("details = %v, want ordinary monitored and backup-order not counted", result.Details)
		}
	})

	for _, backup := range []string{"", config.DoltBackupManaged} {
		name := backup
		if name == "" {
			name = "omitted"
		}
		t.Run(name+" monitors the order as today", func(t *testing.T) {
			cityPath, cfg := orderFiringTestCity(t)
			cfg.Dolt.Backup = backup
			writeOrderBackupExternalTestOrder(t, cityPath)
			writeOrderFiringTestEvents(t, cityPath, events.Event{
				Type: events.ControllerStarted,
				Ts:   now.Add(-8 * time.Hour),
			})

			result := runOrderFiringCurrentTest(t, cfg, cityPath, now)
			if result.Status != StatusError {
				t.Fatalf("status = %v, want error for the never-fired order; msg = %s; details = %v", result.Status, result.Message, result.Details)
			}
			details := strings.Join(result.Details, "\n")
			if !strings.Contains(details, "backup-order:") || strings.Contains(details, "inapplicable") {
				t.Fatalf("details = %v, want backup-order monitored as before", result.Details)
			}
		})
	}
}

// An order that requires gc-managed Dolt backups takes no dispatch slot in a
// city whose [dolt] backup is external, so it never raises the dispatch floor.
func TestOrderDispatchFloor_DoltBackupExternalOrderOutOfRing(t *testing.T) {
	run := func(t *testing.T, backup string) *CheckResult {
		t.Helper()
		cityPath, cfg := orderDispatchFloorCity(t, "30s", 0)
		cfg.Dolt.Backup = backup
		writeOrderBackupExternalTestOrder(t, cityPath)
		writeOrderDispatchFloorFillers(t, filepath.Join(cityPath, "orders"), "ring", 4)
		return runOrderDispatchFloorTest(t, cfg, cityPath)
	}

	if got := run(t, config.DoltBackupExternal); got.Status != StatusOK {
		t.Fatalf("external: status = %v, want OK (backup-order out of the ring); msg = %s; details = %v", got.Status, got.Message, got.Details)
	}
	for _, backup := range []string{"", config.DoltBackupManaged} {
		got := run(t, backup)
		if got.Status != StatusWarning {
			t.Fatalf("backup=%q: status = %v, want warning; msg = %s; details = %v", backup, got.Status, got.Message, got.Details)
		}
		if !strings.Contains(strings.Join(got.Details, "\n"), "backup-order:") {
			t.Fatalf("backup=%q: details = %v, want backup-order counted in the ring", backup, got.Details)
		}
	}
}

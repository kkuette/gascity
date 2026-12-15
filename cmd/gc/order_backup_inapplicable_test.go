package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/orderdispatch"
	"github.com/gastownhall/gascity/internal/orders"
)

const orderManagedBackupInapplicableLabel = "inapplicable (dolt backup external)"

func orderManagedBackupInapplicableReason(name string) string {
	return `order "` + name + `" is ` + orderManagedBackupInapplicableLabel +
		`: it requires gc-managed Dolt backups, and city config sets [dolt] backup = "external"`
}

func orderManagedBackupEventMessage() string {
	return orderManagedBackupInapplicableLabel + `: [dolt] backup = "external", so it is not dispatched there`
}

// An order that requires gc-managed Dolt backups is skipped before any store
// or script when [dolt] backup = "external", reported once as inapplicable and
// never failed; with the default or managed it dispatches as today.
func TestOrderManagedBackupInapplicableSkipsDispatch(t *testing.T) {
	backupOrder := orders.Order{
		Name: "backup-order", Trigger: "cooldown", Interval: "1m",
		Exec: "scripts/backup-order.sh", RequiresManagedDoltBackup: true,
	}
	run := func(t *testing.T, backup string, aa []orders.Order) (map[string]int, *recordingRecorder) {
		t.Helper()
		cityPath := orderBackendTestCity(t, `{"database":"dolt","backend":"dolt","dolt_database":"hq"}`)
		var mu sync.Mutex
		calls := map[string]int{}
		execRun := func(_ context.Context, command, _ string, _ []string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			calls[command]++
			return []byte("ok"), nil
		}
		rec := &recordingRecorder{}
		ad := buildOrderDispatcherFromListExec(aa, beads.NewMemStore(), nil, execRun, rec).(*memoryOrderDispatcher)
		ad.cfg.Dolt.Backup = backup
		now := time.Now()
		for i := range 3 {
			ad.dispatch(context.Background(), cityPath, now.Add(time.Duration(i)*2*time.Minute))
			ad.drain(context.Background())
		}
		mu.Lock()
		defer mu.Unlock()
		out := map[string]int{}
		for k, v := range calls {
			out[k] = v
		}
		return out, rec
	}

	t.Run("external skips and reports once", func(t *testing.T) {
		calls, rec := run(t, config.DoltBackupExternal, []orders.Order{backupOrder})
		if calls["scripts/backup-order.sh"] != 0 {
			t.Fatalf("backup-order ran %d times with [dolt] backup = external, want 0", calls["scripts/backup-order.sh"])
		}
		inapplicable := rec.ofType(events.OrderInapplicable)
		if len(inapplicable) != 1 {
			t.Fatalf("order.inapplicable events = %d, want exactly 1 across 3 ticks", len(inapplicable))
		}
		ev := inapplicable[0]
		if ev.Subject != "backup-order" {
			t.Fatalf("subject = %q, want backup-order", ev.Subject)
		}
		if ev.Message != orderManagedBackupEventMessage() {
			t.Fatalf("message = %q, want %q", ev.Message, orderManagedBackupEventMessage())
		}
		var payload events.OrderInapplicablePayload
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		if payload.OrderName != "backup-order" || payload.Scope != "city" || payload.Backend != "" || len(payload.RequiresBackend) != 0 {
			t.Fatalf("payload = %+v, want backup-order / city / empty backend / empty requires_backend", payload)
		}
		if !strings.Contains(string(ev.Payload), `"backend":""`) || !strings.Contains(string(ev.Payload), `"requires_backend":[]`) {
			t.Fatalf("payload JSON = %s, want empty backend and requires_backend", string(ev.Payload))
		}
		for _, e := range append(rec.ofType(events.OrderFailed), rec.ofType(events.OrderFired)...) {
			if e.Subject == "backup-order" {
				t.Fatalf("inapplicable order produced %s", e.Type)
			}
		}
	})

	for _, backup := range []string{"", config.DoltBackupManaged} {
		name := backup
		if name == "" {
			name = "omitted"
		}
		t.Run(name+" dispatches as today", func(t *testing.T) {
			calls, rec := run(t, backup, []orders.Order{backupOrder})
			if calls["scripts/backup-order.sh"] == 0 {
				t.Fatalf("backup-order did not run with backup=%q", backup)
			}
			if n := len(rec.ofType(events.OrderInapplicable)); n != 0 {
				t.Fatalf("order.inapplicable events with backup=%q = %d, want 0", backup, n)
			}
		})
	}
}

// The webhook seam refuses an order that requires gc-managed Dolt backups when
// the city sets [dolt] backup = external, before any store or tracking bead.
func TestOrderManagedBackupInapplicableSeam(t *testing.T) {
	cityPath := orderBackendTestCity(t, `{"database":"dolt","backend":"dolt","dolt_database":"hq"}`)
	store := beads.NewMemStore()
	ran := false
	execRun := func(context.Context, string, string, []string) ([]byte, error) {
		ran = true
		return nil, nil
	}
	a := orders.Order{Name: "backup-hook", Trigger: "webhook", Exec: "true", RequiresManagedDoltBackup: true}
	m := buildOrderDispatcherFromListExec([]orders.Order{a}, store, nil, execRun, events.Discard).(*memoryOrderDispatcher)
	m.cityPath = cityPath
	m.cfg.Dolt.Backup = config.DoltBackupExternal
	res, err := m.Dispatch(context.Background(), orderdispatch.DispatchRequest{Order: a})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !res.Rejected || res.Fired {
		t.Fatalf("result = %+v, want rejected and not fired", res)
	}
	if got := res.Reason; !strings.Contains(got, orderManagedBackupInapplicableLabel) || got != orderManagedBackupInapplicableReason("backup-hook") {
		t.Fatalf("reason = %q, want %q", got, orderManagedBackupInapplicableReason("backup-hook"))
	}
	m.drain(context.Background())
	if ran {
		t.Fatal("an inapplicable webhook order ran")
	}
	if got := trackingBeads(t, store, "order-run:backup-hook"); len(got) != 0 {
		t.Fatalf("tracking beads = %d, want 0", len(got))
	}

	// With managed backups the same order fires.
	m2 := buildOrderDispatcherFromListExec([]orders.Order{a}, beads.NewMemStore(), nil, execRun, events.Discard).(*memoryOrderDispatcher)
	m2.cityPath = cityPath
	m2.cfg.Dolt.Backup = config.DoltBackupManaged
	res, err = m2.Dispatch(context.Background(), orderdispatch.DispatchRequest{Order: a})
	if err != nil || !res.Fired {
		t.Fatalf("Dispatch with managed backups = %+v, %v; want fired", res, err)
	}
	m2.drain(context.Background())
}

// gc order list, check and run report an order that requires gc-managed Dolt
// backups as inapplicable (dolt backup external) when the city sets
// [dolt] backup = external; managed and omitted values are unchanged.
func TestOrderCommandsReportManagedBackupInapplicable(t *testing.T) {
	cfg := &config.City{Dolt: config.DoltConfig{Backup: config.DoltBackupExternal}}
	cityPath := orderBackendTestCity(t, `{"database":"dolt","backend":"dolt","dolt_database":"hq"}`)
	aa := []orders.Order{
		{Name: "backup-order", Trigger: "cooldown", Interval: "6h", Exec: "true", RequiresManagedDoltBackup: true},
		{Name: "anywhere", Trigger: "cooldown", Interval: "1m", Exec: "true"},
	}

	t.Run("list text and JSON", func(t *testing.T) {
		var table bytes.Buffer
		if code := doOrderListForCity(cityPath, cfg, aa, &table); code != 0 {
			t.Fatalf("doOrderListForCity = %d", code)
		}
		if !strings.Contains(table.String(), "STATUS") {
			t.Fatalf("header missing STATUS column:\n%s", table.String())
		}
		var row string
		for _, line := range strings.Split(table.String(), "\n") {
			if strings.HasPrefix(line, "backup-order") {
				row = line
			}
		}
		if !strings.HasSuffix(row, orderManagedBackupInapplicableLabel) {
			t.Fatalf("backup-order row = %q, want status %q", row, orderManagedBackupInapplicableLabel)
		}

		var js bytes.Buffer
		if code := doOrderListJSON(cityPath, cfg, aa, &js); code != 0 {
			t.Fatalf("doOrderListJSON = %d", code)
		}
		var payload struct {
			Orders []struct {
				Name                      string `json:"name"`
				RequiresManagedDoltBackup bool   `json:"requires_managed_dolt_backup"`
				Inapplicable              string `json:"inapplicable"`
			} `json:"orders"`
		}
		if err := json.Unmarshal(js.Bytes(), &payload); err != nil {
			t.Fatalf("decode: %v\n%s", err, js.String())
		}
		got := map[string]string{}
		for _, o := range payload.Orders {
			got[o.Name] = o.Inapplicable
			if o.Name == "backup-order" && !o.RequiresManagedDoltBackup {
				t.Fatalf("requires_managed_dolt_backup = false, want true; JSON=%s", js.String())
			}
		}
		if got["backup-order"] != "dolt backup external" || got["anywhere"] != "" {
			t.Fatalf("inapplicable = %v, want backup-order=dolt backup external, anywhere empty", got)
		}
	})

	for _, backup := range []string{"", config.DoltBackupManaged} {
		name := backup
		if name == "" {
			name = "omitted"
		}
		t.Run(name+" list unchanged", func(t *testing.T) {
			other := &config.City{Dolt: config.DoltConfig{Backup: backup}}
			var table bytes.Buffer
			doOrderListForCity(cityPath, other, aa, &table)
			if strings.Contains(table.String(), "inapplicable") || strings.Contains(table.String(), "STATUS") {
				t.Fatalf("backup=%q: list unexpectedly marks orders inapplicable:\n%s", backup, table.String())
			}
		})
	}

	t.Run("check text and JSON", func(t *testing.T) {
		checkOrders := []orders.Order{
			{Name: "backup-order", Trigger: "condition", Check: "exit 0", Exec: "true", RequiresManagedDoltBackup: true},
		}
		resolve := func(orders.Order) ([]beads.OrdersStore, error) {
			t.Fatal("an inapplicable order's stores were resolved")
			return nil, nil
		}
		var table, stderr bytes.Buffer
		code := doOrderCheckWithStoresResolverScopedJSON(cityPath, cfg, checkOrders, time.Now(), nil, resolve, false, &table, &stderr)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (nothing due); stderr=%s", code, stderr.String())
		}
		var row string
		for _, line := range strings.Split(table.String(), "\n") {
			if strings.HasPrefix(line, "backup-order") {
				row = line
			}
		}
		if !strings.Contains(row, orderManagedBackupInapplicableLabel) || strings.Contains(row, " yes ") {
			t.Fatalf("row = %q, want inapplicable and not due", row)
		}

		var js bytes.Buffer
		doOrderCheckWithStoresResolverScopedJSON(cityPath, cfg, checkOrders, time.Now(), nil, resolve, true, &js, &stderr)
		var payload orderCheckJSON
		if err := json.Unmarshal(js.Bytes(), &payload); err != nil {
			t.Fatalf("decode: %v\n%s", err, js.String())
		}
		if payload.AnyDue || payload.DueTotal != 0 || len(payload.Orders) != 1 {
			t.Fatalf("payload = %+v, want one not-due order", payload)
		}
		if got := payload.Orders[0]; got.Due || got.Inapplicable != "dolt backup external" || got.Reason != orderManagedBackupInapplicableLabel {
			t.Fatalf("row = %+v, want inapplicable dolt backup external", got)
		}

		// With managed backups the order is evaluated as before.
		managed := &config.City{Dolt: config.DoltConfig{Backup: config.DoltBackupManaged}}
		var managedTable, managedErr bytes.Buffer
		doOrderCheckWithStoresResolverScopedJSON(cityPath, managed, checkOrders, time.Now(), nil, func(orders.Order) ([]beads.OrdersStore, error) {
			return nil, nil
		}, false, &managedTable, &managedErr)
		if strings.Contains(managedTable.String(), "inapplicable") {
			t.Fatalf("managed check unexpectedly marks the order inapplicable:\n%s", managedTable.String())
		}
	})

	t.Run("run refuses without force and warns with force", func(t *testing.T) {
		marker := orderManagedBackupRunCity(t, config.DoltBackupExternal)
		var stdout, stderr bytes.Buffer
		if code := cmdOrderRun("backup-order", "", false, false, nil, &stdout, &stderr); code == 0 {
			t.Fatalf("cmdOrderRun = 0, want refusal; stdout=%s", stdout.String())
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("the inapplicable order ran without --force")
		}
		refusal := "gc order run: " + orderManagedBackupInapplicableReason("backup-order") + "; refusing to run it (pass --force to run it anyway)"
		if !strings.Contains(stderr.String(), refusal) {
			t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), refusal)
		}

		var forceOut, forceErr bytes.Buffer
		if code := cmdOrderRun("backup-order", "", false, true, nil, &forceOut, &forceErr); code != 0 {
			t.Fatalf("cmdOrderRun --force = %d, want 0; stderr=%s", code, forceErr.String())
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("the forced order did not run: %v", err)
		}
		warning := "gc order run: warning: " + orderManagedBackupInapplicableReason("backup-order") + "; running it anyway because of --force"
		if !strings.Contains(forceErr.String(), warning) {
			t.Fatalf("stderr = %q, want it to contain %q", forceErr.String(), warning)
		}

		for _, backup := range []string{"", config.DoltBackupManaged} {
			managedMarker := orderManagedBackupRunCity(t, backup)
			var managedOut, managedErr bytes.Buffer
			if code := cmdOrderRun("backup-order", "", false, false, nil, &managedOut, &managedErr); code != 0 {
				t.Fatalf("backup=%q: cmdOrderRun = %d, want 0; stderr=%s", backup, code, managedErr.String())
			}
			if _, err := os.Stat(managedMarker); err != nil {
				t.Fatalf("backup=%q: the order did not run: %v", backup, err)
			}
			if strings.Contains(managedErr.String(), "inapplicable") {
				t.Fatalf("backup=%q: stderr = %q, want no inapplicability warning", backup, managedErr.String())
			}
		}
	})
}

// orderManagedBackupRunCity is a city with the given [dolt] backup setting
// (omitted when backup is empty) and one manual exec order that requires
// gc-managed Dolt backups and leaves a marker when it runs.
func orderManagedBackupRunCity(t *testing.T, backup string) string {
	t.Helper()
	cityPath := t.TempDir()
	t.Setenv("GC_BEADS_BACKEND", "")
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	t.Setenv("GC_EVENTS", "")
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_CITY_PATH", cityPath)
	t.Setenv("GC_CITY_ROOT", cityPath)
	t.Setenv("GC_RIG", "")
	t.Setenv("GC_RIG_ROOT", "")
	t.Chdir(cityPath)

	cityToml := "[workspace]\nname = \"t\"\n"
	if backup != "" {
		cityToml += "[dolt]\nbackup = \"" + backup + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(cityToml), 0o644); err != nil { //nolint:gosec // fixture
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.MkdirAll(filepath.Join(cityPath, "orders"), 0o755); err != nil {
		t.Fatal(err)
	}
	orderToml := `[order]
exec = "touch ` + marker + `"
trigger = "manual"
requires_managed_dolt_backup = true
`
	if err := os.WriteFile(filepath.Join(cityPath, "orders", "backup-order.toml"), []byte(orderToml), 0o644); err != nil { //nolint:gosec // fixture
		t.Fatal(err)
	}
	return marker
}

// gc doctor's order-firing-current, as buildDoctorChecks registers it, reports
// an order requiring gc-managed Dolt backups as inapplicable when city.toml
// sets [dolt] backup = external.
func TestBuildDoctorChecksReportsManagedBackupInapplicable(t *testing.T) {
	cityPath := orderBackendTestCity(t, `{"database":"dolt","backend":"dolt","dolt_database":"hq"}`)
	t.Setenv("GC_DOLT", "skip")
	if err := os.MkdirAll(filepath.Join(cityPath, "orders"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "orders", "mol-dog-backup.toml"), []byte(`[order]
exec = "true"
trigger = "cooldown"
interval = "6h"
requires_managed_dolt_backup = true
`), 0o644); err != nil { //nolint:gosec // fixture
		t.Fatal(err)
	}
	cfg := &config.City{
		Workspace:     config.Workspace{Name: "t"},
		Dolt:          config.DoltConfig{Backup: config.DoltBackupExternal},
		FormulaLayers: config.FormulaLayers{City: []string{filepath.Join(cityPath, "formulas")}},
	}
	var firing doctor.Check
	for _, c := range buildDoctorChecks(cityPath, cfg, nil, buildDoctorChecksOpts{
		ControllerRunning:    true,
		SkipCityDoltCheck:    true,
		SkipManagedDoltCheck: true,
	}) {
		if c.Name() == "order-firing-current" {
			firing = c
		}
	}
	if firing == nil {
		t.Fatal("order-firing-current not registered")
	}
	result := firing.Run(&doctor.CheckContext{CityPath: cityPath})
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; msg = %s; details = %v", result.Status, result.Message, result.Details)
	}
	if got := strings.Join(result.Details, "\n"); !strings.Contains(got, "mol-dog-backup: "+orderManagedBackupInapplicableLabel) {
		t.Fatalf("details = %v, want mol-dog-backup reported inapplicable (dolt backup external)", result.Details)
	}
}

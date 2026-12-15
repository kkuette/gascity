package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/orders"
)

// orderScopeBackend names the backend of the bead store at scopeRoot, in the
// vocabulary an order's requires_backend uses: "dolt", "doltlite",
// "postgres", "http", or whatever other backend the metadata names.
//
// The scope's own .beads/metadata.json answers when it names a backend. A rig
// with no metadata.json of its own inherits its city's; metadata that exists
// is the scope's own answer even when it names nothing. A scope with no
// backend named anywhere uses the city's configured [beads] backend, which
// defaults to dolt. Metadata is read raw rather than through the validating
// loader, because that loader refuses a backend this build does not project
// (http on a build that wires no remote backend), and an order's
// applicability must still be answerable there.
func orderScopeBackend(cityPath, scopeRoot string) string {
	if strings.TrimSpace(scopeRoot) == "" {
		scopeRoot = cityPath
	}
	path := scopeMetadataJSONPath(scopeRoot)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) && strings.TrimSpace(cityPath) != "" && !samePath(cityPath, scopeRoot) {
		path = scopeMetadataJSONPath(cityPath)
	}
	var meta struct {
		Backend  string `json:"backend"`
		Database string `json:"database"`
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &meta) //nolint:errcheck // malformed metadata names no backend
	}
	backend := strings.ToLower(strings.TrimSpace(meta.Backend))
	if backend == "" {
		backend = beadsBackend(cityPath)
	}
	if backend == "bd" {
		backend = "dolt"
	}
	if backend == "dolt" && strings.EqualFold(strings.TrimSpace(meta.Database), "doltlite") {
		// A doltlite scope may leave backend at the dolt default and name the
		// engine in database instead (cmd/gc/cmd_bd_store_bridge.go).
		return "doltlite"
	}
	return backend
}

// orderScopeBackendFn is the scope-backend resolver every order path uses. A
// var so tests can count resolutions.
var orderScopeBackendFn = orderScopeBackend

// orderInapplicableBackend reports whether order a declares requires_backend
// and its bead scope uses a backend it does not name. It returns the scope's
// backend when the order is inapplicable there. An order that declares
// nothing, or whose scope cannot be resolved, is never inapplicable: the
// dispatcher's own resolution reports a scope it cannot resolve.
func orderInapplicableBackend(cityPath string, cfg *config.City, a orders.Order) (string, bool) {
	if a.RequiresBackend == nil {
		return "", false
	}
	target, err := resolveOrderStoreTarget(cityPath, cfg, a)
	if err != nil {
		return "", false
	}
	backend := orderScopeBackendFn(cityPath, target.ScopeRoot)
	if a.AppliesToBackend(backend) {
		return "", false
	}
	return backend, true
}

// orderInapplicableLabel is how gc order list and gc doctor show an order
// that does not apply to its scope's backend.
func orderInapplicableLabel(backend string) string {
	return "inapplicable (backend " + backend + ")"
}

// orderInapplicableReason is the one-line explanation every refusal of an
// inapplicable order gives: the label, what the order requires, and what the
// scope uses.
func orderInapplicableReason(a orders.Order, backend string) string {
	return fmt.Sprintf("order %q is %s: it requires backend %s, and its scope uses %s",
		a.ScopedName(), orderInapplicableLabel(backend), strings.Join(a.RequiresBackend, " or "), backend)
}

// orderInapplicability describes why an order does not apply: either its
// scope's backend is ruled out by requires_backend, or it requires
// gc-managed Dolt backups and the city declares them external.
type orderInapplicability struct {
	StatusKey      string // "backend http" or "dolt backup external"
	Label          string // "inapplicable (" + StatusKey + ")"
	Reason         string // one-line explanation for refusals/events
	Backend        string // non-empty only for the backend cause
	BackupExternal bool   // true only for the [dolt] backup = "external" cause
}

// orderBackendInapplicability builds the inapplicability for an order whose
// requires_backend rules out backend.
func orderBackendInapplicability(a orders.Order, backend string) orderInapplicability {
	return orderInapplicability{
		StatusKey: "backend " + backend,
		Label:     orderInapplicableLabel(backend),
		Reason:    orderInapplicableReason(a, backend),
		Backend:   backend,
	}
}

// orderDoltBackupInapplicability reports whether order a requires gc-managed
// Dolt backups while the city declares them external ([dolt] backup =
// "external"). A nil cfg means managed.
func orderDoltBackupInapplicability(a orders.Order, cfg *config.City) (orderInapplicability, bool) {
	if !a.RequiresManagedDoltBackup || cfg == nil || !cfg.Dolt.BackupsExternal() {
		return orderInapplicability{}, false
	}
	return orderInapplicability{
		StatusKey:      "dolt backup external",
		Label:          "inapplicable (dolt backup external)",
		Reason:         fmt.Sprintf("order %q is inapplicable (dolt backup external): it requires gc-managed Dolt backups, and city config sets [dolt] backup = \"external\"", a.ScopedName()),
		BackupExternal: true,
	}, true
}

// orderInapplicabilityFor reports whether order a is inapplicable on its
// scope, in precedence order: requires_backend first (existing behavior and
// label unchanged), then requires_managed_dolt_backup against [dolt] backup.
func orderInapplicabilityFor(cityPath string, cfg *config.City, a orders.Order) (orderInapplicability, bool) {
	if backend, ok := orderInapplicableBackend(cityPath, cfg, a); ok {
		return orderBackendInapplicability(a, backend), true
	}
	return orderDoltBackupInapplicability(a, cfg)
}

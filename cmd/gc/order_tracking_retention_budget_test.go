package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/orders"
)

// goneOnDeleteStore reports one bead as already missing when the retention
// prune deletes it, as a store does for an orphaned row that a listing still
// returns or for a bead another sweeper deleted first.
type goneOnDeleteStore struct {
	*beads.MemStore
	goneID string
}

func (s *goneOnDeleteStore) Delete(id string) error {
	if id == s.goneID {
		return fmt.Errorf("%s: %w", id, beads.ErrNotFound)
	}
	return s.MemStore.Delete(id)
}

func TestSweepClosedOrderTrackingRetentionTreatsMissingBeadAsDeleted(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	total := minClosedOrderTrackingRetained + 3
	seed := make([]beads.Bead, 0, total)
	for i := range total {
		seed = append(seed, beads.Bead{
			ID:        fmt.Sprintf("orphan-%02d", i),
			Title:     "order:orphan",
			Status:    "closed",
			Type:      "task",
			CreatedAt: now.Add(-48*time.Hour + time.Duration(i)*time.Minute),
			Labels:    []string{"order-run:orphan", labelOrderTracking},
			Ephemeral: true,
		})
	}
	store := &goneOnDeleteStore{
		MemStore: beads.NewMemStoreFrom(100, seed, nil),
		goneID:   "orphan-00",
	}

	result, err := retentionSweepAcross([]beads.Store{store}, now, orderTrackingRetentionPolicy{
		deleteAfterClose: 24 * time.Hour,
		retainLast:       minClosedOrderTrackingRetained,
	}, nil, orderTrackingRetentionBudget{})
	if err != nil {
		t.Fatalf("sweepClosedOrderTrackingRetentionAcrossStores err = %v, want nil when a bead is already gone", err)
	}
	if result.storesSwept != 1 {
		t.Fatalf("storesSwept = %d, want 1", result.storesSwept)
	}
	// The prune deletes what it cleared as one batch and reports the batch's
	// size: an id that was already gone is not told apart, on this per-bead
	// path or in a store's own DeleteBatch.
	if result.deleted != 3 {
		t.Fatalf("deleted = %d, want 3 (the cleared batch, the bead that was already gone included)", result.deleted)
	}
	for _, id := range []string{"orphan-01", "orphan-02"} {
		if _, err := store.Get(id); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Get(%s) err = %v, want the bead pruned although %s was already gone", id, err, store.goneID)
		}
	}
}

func TestSweepOrderTrackingCommandMaxDeleteStopsAfterBudget(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")

	cityDir := t.TempDir()
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	t.Setenv("GC_CITY_ROOT", cityDir)
	t.Setenv("GC_RIG", "")
	t.Setenv("GC_RIG_ROOT", "")
	t.Chdir(cityDir)

	writeFile(t, filepath.Join(cityDir, "city.toml"), `[workspace]
name = "test-city"
prefix = "ct"

[beads.policies.order_tracking]
delete_after_close = "1ns"
`)
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatal(err)
	}
	store, err := openStoreAtForCity(cityDir, cityDir)
	if err != nil {
		t.Fatalf("openStoreAtForCity(city): %v", err)
	}
	total := minClosedOrderTrackingRetained + 5
	ids := make([]string, 0, total)
	for i := range total {
		tracking, err := store.Create(beads.Bead{
			Title:     "order:cleanup",
			Labels:    []string{"order-run:cleanup", labelOrderTracking},
			Ephemeral: true,
		})
		if err != nil {
			t.Fatalf("Create(tracking-%d): %v", i, err)
		}
		if err := store.Close(tracking.ID); err != nil {
			t.Fatalf("Close(tracking-%d): %v", i, err)
		}
		ids = append(ids, tracking.ID)
	}

	countRemaining := func() int {
		t.Helper()
		reopened, err := openStoreAtForCity(cityDir, cityDir)
		if err != nil {
			t.Fatalf("openStoreAtForCity(city reopen): %v", err)
		}
		remaining := 0
		for _, id := range ids {
			if _, err := reopened.Get(id); err == nil {
				remaining++
			}
		}
		return remaining
	}
	run := func() string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := newOrderSweepTrackingCmd(&stdout, &stderr)
		cmd.SetOut(&stderr)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--max-delete", "2", "--confirm"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("sweep-tracking --max-delete 2: %v; stderr: %s", err, stderr.String())
		}
		return stdout.String()
	}

	// Five beads are past the TTL beyond the retain-10 floor; a budget of 2
	// deletes two per run, exits 0, and leaves the rest for the next run.
	out := run()
	if got, want := countRemaining(), total-2; got != want {
		t.Fatalf("remaining after first run = %d, want %d", got, want)
	}
	if !strings.Contains(out, "deleted 2 closed order-tracking bead") || !strings.Contains(out, "stopped at --max-delete 2") {
		t.Fatalf("stdout = %q, want 2 deleted and the budget stop", out)
	}
	run()
	out = run()
	if got := countRemaining(); got != minClosedOrderTrackingRetained {
		t.Fatalf("remaining after three runs = %d, want the retain floor %d", got, minClosedOrderTrackingRetained)
	}
	if !strings.Contains(out, "deleted 1 closed order-tracking bead") || strings.Contains(out, "stopped at --max-delete") {
		t.Fatalf("stdout = %q, want the last bead deleted with no budget stop", out)
	}
}

// retentionProbeStore records how the retention prune reads and deletes. It
// counts every call the prune makes on the store, by kind, so a test can say
// what a pass costs; deletes go through DeleteBatch (tolerating an id that is
// already gone, as the BatchDeleter contract has it) and are recorded one
// batch at a time. The prune is sequential, so the batches need no lock; the
// counters are atomic anyway.
type retentionProbeStore struct {
	*beads.MemStore
	// historyReads counts the reads of the closed tracking history.
	historyReads atomic.Int32
	// openLists counts the reads of every not-closed bead (the screen).
	openLists atomic.Int32
	// memberReads counts the reads filtered on a root (the per-candidate
	// check the set screen replaces).
	memberReads atomic.Int32
	getCalls    atomic.Int32
	depCalls    atomic.Int32
	// afterHistoryRead runs once the closed history has been returned.
	afterHistoryRead func()
	// afterOpenList runs after each screen's read, with the running count.
	afterOpenList func(n int32)
	batches       [][]string
}

func (s *retentionProbeStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	got, err := s.MemStore.List(q)
	switch {
	case q.Label == labelOrderTracking && q.Status == "closed":
		s.historyReads.Add(1)
		if s.afterHistoryRead != nil {
			s.afterHistoryRead()
		}
	case q.Metadata[beadmeta.RootBeadIDMetadataKey] != "":
		s.memberReads.Add(1)
	case q.AllowScan && q.Label == "" && q.Status == "":
		n := s.openLists.Add(1)
		if s.afterOpenList != nil {
			s.afterOpenList(n)
		}
	}
	return got, err
}

func (s *retentionProbeStore) Get(id string) (beads.Bead, error) {
	s.getCalls.Add(1)
	return s.MemStore.Get(id)
}

func (s *retentionProbeStore) DepList(id, direction string) ([]beads.Dep, error) {
	s.depCalls.Add(1)
	return s.MemStore.DepList(id, direction)
}

func (s *retentionProbeStore) DeleteBatch(ids []string) error {
	s.batches = append(s.batches, slices.Clone(ids))
	for _, id := range ids {
		if err := s.Delete(id); err != nil && !errors.Is(err, beads.ErrNotFound) {
			return err
		}
	}
	return nil
}

// calls is every read the prune made apart from the one of the closed history.
func (s *retentionProbeStore) calls() int {
	return int(s.openLists.Load() + s.memberReads.Load() + s.getCalls.Load() + s.depCalls.Load())
}

// The retention engine has no per-store entry point in production any more
// (count reads every store's history once, the sweep prunes from that read), so
// the tests that exercise one store, or drive the gate over stores, go through
// these. They compose the production functions exactly as the command and the
// controller's pass do.

// pruneClosedOrderTrackingRetention reads store's closed history and prunes it.
func pruneClosedOrderTrackingRetention(store beads.Store, now time.Time, policy orderTrackingRetentionPolicy, budget orderTrackingRetentionBudget) (orderTrackingRetentionPrune, error) {
	if store == nil {
		return orderTrackingRetentionPrune{}, fmt.Errorf("bead store unavailable")
	}
	if policy.deleteAfterClose <= 0 {
		return orderTrackingRetentionPrune{}, nil
	}
	_, runs, err := countClosedOrderTrackingRetentionEligible([]beads.Store{store}, now, policy, nil)
	if err != nil {
		return orderTrackingRetentionPrune{}, fmt.Errorf("listing closed order-tracking beads: %w", err)
	}
	del := func(ids []string) error { return deleteWorkflowBeadsBatchGuarded(store, ids) }
	return pruneClosedOrderTrackingRetentionFrom(store, del, now, policy, nil, runs[0], budget)
}

// sweepClosedOrderTrackingRetentionBounded prunes store's expired closed
// order-tracking beads through the controller pass engine, stopping once limit
// deletions have occurred, with a nil error.
func sweepClosedOrderTrackingRetentionBounded(store beads.Store, now time.Time, policy orderTrackingRetentionPolicy, onlyOrders map[string]struct{}, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	_, runs, err := countClosedOrderTrackingRetentionEligible([]beads.Store{store}, now, policy, onlyOrders)
	if err != nil {
		return 0, fmt.Errorf("listing closed order-tracking beads: %w", err)
	}
	del := func(ids []string) error { return deleteWorkflowBeadsBatchGuarded(store, ids) }
	prune, err := pruneClosedOrderTrackingRetentionFrom(store, del, now, policy, onlyOrders, runs[0], orderTrackingRetentionBudget{limit: limit})
	return prune.deleted, err
}

// retentionSweepAcross reads every store's history and prunes the stores from
// it under budget; an unreadable store is reported and the others still pruned,
// as the controller's pass does.
func retentionSweepAcross(stores []beads.Store, now time.Time, policy orderTrackingRetentionPolicy, onlyOrders map[string]struct{}, budget orderTrackingRetentionBudget) (orderTrackingRetentionSweepResult, error) {
	_, runs, readErr := countClosedOrderTrackingRetentionEligible(stores, now, policy, onlyOrders)
	entries := make([]orderTrackingRetentionStore, len(stores))
	for i, store := range stores {
		if store == nil {
			continue
		}
		s := store
		entries[i] = orderTrackingRetentionStore{
			reader: s,
			label:  orderTrackingSweepStoreLabel(s, i),
			deleteBatch: func(ids []string) error {
				return deleteWorkflowBeadsBatchGuarded(s, ids)
			},
		}
	}
	result, err := sweepClosedOrderTrackingRetentionAcrossStoresFromRuns(entries, runs, now, policy, onlyOrders, budget)
	return result, errors.Join(readErr, err)
}

// retentionGateOver runs the confirm gate the way the command wires it.
func retentionGateOver(stores []beads.Store, now time.Time, policy orderTrackingRetentionPolicy, onlyOrders map[string]struct{}, confirm bool, budget orderTrackingRetentionBudget, stderr io.Writer) orderTrackingRetentionGateResult {
	return runClosedOrderTrackingRetentionGate(
		func() (int, [][]orders.OrderRun, error) {
			return countClosedOrderTrackingRetentionEligible(stores, now, policy, onlyOrders)
		},
		func([][]orders.OrderRun) (orderTrackingRetentionSweepResult, error) {
			return sweepClosedOrderTrackingRetentionAcrossStores(stores, now, policy, onlyOrders, budget.limit)
		},
		confirm, stderr)
}

// seedRetentionBacklog builds a store holding perOrder closed tracking beads
// for each of the named orders, all older than the 24h test TTL. Bead i of an
// order is closed i minutes after bead 0, so the highest indexes are the
// newest (and the 10 newest per order are the retained floor). A bead whose
// index satisfies live still owns an open step. It returns the store seed and,
// in the order the prune takes them, the ids of the candidates and the ids of
// the candidates that own live work.
func seedRetentionBacklog(now time.Time, names []string, perOrder int, live func(i int) bool) (seed []beads.Bead, candidates, owners []string) {
	for _, name := range names {
		for i := range perOrder {
			id := fmt.Sprintf("%s-%03d", name, i)
			seed = append(seed, beads.Bead{
				ID:        id,
				Title:     "order:" + name,
				Status:    "closed",
				Type:      "task",
				CreatedAt: now.Add(-48*time.Hour + time.Duration(i)*time.Minute),
				Labels:    []string{"order-run:" + name, labelOrderTracking},
				Ephemeral: i%2 == 0,
			})
		}
		for i := perOrder - 1 - minClosedOrderTrackingRetained; i >= 0; i-- {
			id := fmt.Sprintf("%s-%03d", name, i)
			candidates = append(candidates, id)
			if live(i) {
				owners = append(owners, id)
				seed = append(seed, beads.Bead{
					ID: "step-" + id, Title: "live step", Status: "open", Type: "task",
					Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: id},
				})
			}
		}
	}
	return seed, candidates, owners
}

func remainingBeads(t *testing.T, store beads.Store, ids []string) []string {
	t.Helper()
	var left []string
	for _, id := range ids {
		if _, err := store.Get(id); err == nil {
			left = append(left, id)
		} else if !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Get(%s): %v", id, err)
		}
	}
	return left
}

var retentionTestPolicy = orderTrackingRetentionPolicy{
	deleteAfterClose: 24 * time.Hour,
	retainLast:       minClosedOrderTrackingRetained,
}

// TestPruneClosedOrderTrackingRetentionDeletesWhatTheRuleSelects pins the
// final set of a prune over a backlog bigger than one batch, with live work
// under some candidates and three orders: with and without a cap it deletes
// exactly the candidates that own nothing live, in the order the rule takes
// them, and never one that owns an open step.
func TestPruneClosedOrderTrackingRetentionDeletesWhatTheRuleSelects(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	names := []string{"alpha", "beta", "gamma"}
	const perOrder = 100
	liveEverySeventh := func(i int) bool { return i%7 == 3 }
	for _, limit := range []int{0, 100} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			seed, candidates, owners := seedRetentionBacklog(now, names, perOrder, liveEverySeventh)
			store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}

			var want []string
			for _, id := range candidates {
				if slices.Contains(owners, id) {
					continue
				}
				want = append(want, id)
			}
			if limit > 0 {
				want = want[:limit]
			}

			prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, orderTrackingRetentionBudget{limit: limit})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if prune.deleted != len(want) {
				t.Fatalf("deleted = %d, want %d", prune.deleted, len(want))
			}
			var batched []string
			for _, batch := range store.batches {
				if len(batch) > orderTrackingRetentionBatch {
					t.Fatalf("a delete batch holds %d ids, want at most %d", len(batch), orderTrackingRetentionBatch)
				}
				batched = append(batched, batch...)
			}
			if !slices.Equal(batched, want) {
				t.Fatalf("deleted ids = %v, want %v", batched, want)
			}
			wantStop := orderTrackingRetentionStopNone
			if limit > 0 {
				wantStop = orderTrackingRetentionStopLimit
			}
			if prune.stop != wantStop {
				t.Fatalf("stop = %q, want %q", prune.stop, wantStop)
			}
			if left := remainingBeads(t, store, owners); !slices.Equal(left, owners) {
				t.Fatalf("roots with live steps left = %v, want all of %v kept", left, owners)
			}
			for _, owner := range owners {
				if _, err := store.Get("step-" + owner); err != nil {
					t.Fatalf("Get(step-%s): %v, want the live step kept", owner, err)
				}
			}
			if limit == 0 {
				var floor []string
				for _, name := range names {
					for i := perOrder - minClosedOrderTrackingRetained; i < perOrder; i++ {
						floor = append(floor, fmt.Sprintf("%s-%03d", name, i))
					}
				}
				if left := remainingBeads(t, store, floor); !slices.Equal(left, floor) {
					t.Fatalf("retained floor = %d beads, want all %d kept", len(left), len(floor))
				}
			}
		})
	}
}

// TestPruneClosedOrderTrackingRetentionCostsRoundTripsPerBatchNotPerCandidate
// counts the calls a pass makes on the store, over backlogs of very different
// sizes: apart from the one read of the closed history, a pass makes two
// reads of the open beads per batch (the screen and the re-check before the
// delete) and no read of its own for any candidate (no member read, no Get,
// no dependency read), so the cost per batch is the same
// whatever the backlog holds, and the number of batches is the backlog divided
// by the batch size.
func TestPruneClosedOrderTrackingRetentionCostsRoundTripsPerBatchNotPerCandidate(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	var perBatch []float64
	for _, candidates := range []int{40, 3 * orderTrackingRetentionBatch, 5*orderTrackingRetentionBatch + 17} {
		seed, ids, _ := seedRetentionBacklog(now, []string{"alpha"}, candidates+minClosedOrderTrackingRetained, func(i int) bool { return i%50 == 7 })
		store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
		prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, orderTrackingRetentionBudget{})
		if err != nil {
			t.Fatalf("%d candidates: prune: %v", candidates, err)
		}
		if prune.examined != len(ids) {
			t.Fatalf("%d candidates: examined = %d", candidates, prune.examined)
		}
		batches := (len(ids) + orderTrackingRetentionBatch - 1) / orderTrackingRetentionBatch
		if got := store.historyReads.Load(); got != 1 {
			t.Fatalf("%d candidates: closed-history reads = %d, want 1", candidates, got)
		}
		if got := store.memberReads.Load(); got != 0 {
			t.Fatalf("%d candidates: %d per-root member reads, want none", candidates, got)
		}
		if got := store.getCalls.Load(); got != 0 {
			t.Fatalf("%d candidates: %d Get calls, want none (no ancestor is closed here)", candidates, got)
		}
		if got := store.depCalls.Load(); got != 0 {
			t.Fatalf("%d candidates: %d dependency reads, want none", candidates, got)
		}
		if got := int(store.openLists.Load()); got != 2*batches {
			t.Fatalf("%d candidates: %d reads of the open beads, want two per batch (the screen and the re-check): %d", candidates, got, 2*batches)
		}
		if len(store.batches) != batches {
			t.Fatalf("%d candidates: %d delete batches, want %d", candidates, len(store.batches), batches)
		}
		perBatch = append(perBatch, float64(store.calls())/float64(batches))
	}
	for _, got := range perBatch {
		if got != perBatch[0] {
			t.Fatalf("calls per batch = %v, want the same at every backlog size", perBatch)
		}
	}
}

// TestPruneClosedOrderTrackingRetentionKeepsWhatEarlierBatchesDeletedAtDeadline
// is the interrupted pass: a run stopped by its deadline between batches has
// deleted the batches it finished, reports why it stopped and how many
// candidates it never examined, and leaves exactly those in the store.
func TestPruneClosedOrderTrackingRetentionKeepsWhatEarlierBatchesDeletedAtDeadline(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 3*orderTrackingRetentionBatch+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}

	// The clock reads "past the deadline" once the first batch is deleted.
	deadline := now.Add(time.Hour)
	budget := orderTrackingRetentionBudget{
		deadline: deadline,
		clock: func() time.Time {
			if len(store.batches) >= 1 {
				return deadline
			}
			return deadline.Add(-time.Minute)
		},
	}
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, budget)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.stop != orderTrackingRetentionStopDeadline {
		t.Fatalf("stop = %q, want %q", prune.stop, orderTrackingRetentionStopDeadline)
	}
	if prune.deleted != orderTrackingRetentionBatch || len(store.batches) != 1 {
		t.Fatalf("deleted = %d in %d batch(es), want one batch of %d", prune.deleted, len(store.batches), orderTrackingRetentionBatch)
	}
	if want := len(candidates) - orderTrackingRetentionBatch; prune.unexamined != want {
		t.Fatalf("unexamined = %d, want %d", prune.unexamined, want)
	}
	if left := remainingBeads(t, store, candidates); len(left) != prune.unexamined {
		t.Fatalf("%d candidates left in the store, want the %d it did not examine", len(left), prune.unexamined)
	}
	for _, id := range store.batches[0] {
		if _, err := store.Get(id); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Get(%s) = %v, want it deleted with the first batch", id, err)
		}
	}
}

// TestPruneClosedOrderTrackingRetentionDeadlineInsideAScreenStillDeletesTheBatch
// stops the budget while a batch is being screened: the batch is a screen, a
// re-check and a delete, all finish, and nothing after it is started.
func TestPruneClosedOrderTrackingRetentionDeadlineInsideAScreenStillDeletesTheBatch(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 3*orderTrackingRetentionBatch+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	var expired atomic.Bool
	store.afterOpenList = func(int32) { expired.Store(true) }
	deadline := now.Add(time.Hour)
	budget := orderTrackingRetentionBudget{
		deadline: deadline,
		clock: func() time.Time {
			if expired.Load() {
				return deadline
			}
			return deadline.Add(-time.Minute)
		},
	}
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, budget)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.stop != orderTrackingRetentionStopDeadline {
		t.Fatalf("stop = %q, want %q", prune.stop, orderTrackingRetentionStopDeadline)
	}
	if prune.deleted != orderTrackingRetentionBatch || store.openLists.Load() != 2 {
		t.Fatalf("deleted = %d after %d read(s) of the open beads, want the one batch that was being screened, screen and re-check included", prune.deleted, store.openLists.Load())
	}
	if prune.deleted+prune.unexamined != len(candidates) {
		t.Fatalf("deleted %d + unexamined %d != %d candidates", prune.deleted, prune.unexamined, len(candidates))
	}
	if left := remainingBeads(t, store, candidates); len(left) != prune.unexamined {
		t.Fatalf("%d candidates left in the store, want the %d it did not examine", len(left), prune.unexamined)
	}
}

// TestPruneClosedOrderTrackingRetentionExpiredDeadlineExaminesNothing: a budget
// already spent on entry deletes nothing and says everything is left.
func TestPruneClosedOrderTrackingRetentionExpiredDeadlineExaminesNothing(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 5+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, orderTrackingRetentionBudget{deadline: time.Now().Add(-time.Second)})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.deleted != 0 || prune.unexamined != len(candidates) || prune.stop != orderTrackingRetentionStopDeadline || len(store.batches) != 0 {
		t.Fatalf("prune = %+v with %d batch(es), want nothing deleted and all %d unexamined", prune, len(store.batches), len(candidates))
	}
}

// TestPruneClosedOrderTrackingRetentionACandidateGoneBetweenListAndDeleteDoesNotBlock:
// another sweeper deletes some candidates after the closed history was read.
// They are not in the store when the batch is screened or deleted; the pass
// still finishes, deletes the others, reports no error and terminates.
func TestPruneClosedOrderTrackingRetentionACandidateGoneBetweenListAndDeleteDoesNotBlock(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 2*orderTrackingRetentionBatch+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	gone := []string{candidates[0], candidates[orderTrackingRetentionBatch+3], candidates[len(candidates)-1]}
	store.afterHistoryRead = func() {
		for _, id := range gone {
			if err := store.Delete(id); err != nil {
				t.Errorf("Delete(%s): %v", id, err)
			}
		}
	}
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, orderTrackingRetentionBudget{})
	if err != nil {
		t.Fatalf("prune: %v, want nil when candidates vanished", err)
	}
	if prune.stop != orderTrackingRetentionStopNone || prune.examined != len(candidates) {
		t.Fatalf("prune = %+v, want every candidate examined and no early stop", prune)
	}
	if left := remainingBeads(t, store, candidates); len(left) != 0 {
		t.Fatalf("%d candidates left, want them all deleted or already gone", len(left))
	}
}

// TestPruneClosedOrderTrackingRetentionExamineBoundCountsKeptCandidates: the
// bound of the controller's cycle counts the candidates looked at, not the
// ones deleted. A backlog whose candidates all own live work deletes nothing,
// so no delete cap ever stops it; the examine bound does, after exactly that
// many candidates.
func TestPruneClosedOrderTrackingRetentionExamineBoundCountsKeptCandidates(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, owners := seedRetentionBacklog(now, []string{"alpha"}, 3*orderTrackingRetentionBatch+minClosedOrderTrackingRetained, func(int) bool { return true })
	if len(owners) != len(candidates) {
		t.Fatalf("fixture: %d owners for %d candidates", len(owners), len(candidates))
	}
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	const examine = orderTrackingRetentionBatch + 44
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, orderTrackingRetentionBudget{limit: 100, examine: examine})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.deleted != 0 || prune.examined != examine || prune.stop != orderTrackingRetentionStopExamined {
		t.Fatalf("prune = %+v, want nothing deleted, %d examined, stop %q", prune, examine, orderTrackingRetentionStopExamined)
	}
	if want := len(candidates) - examine; prune.unexamined != want {
		t.Fatalf("unexamined = %d, want %d", prune.unexamined, want)
	}
}

// TestSweepClosedOrderTrackingRetentionExamineBoundIsSharedAcrossStores: the
// examine bound is one budget for the cycle, not one per store.
func TestSweepClosedOrderTrackingRetentionExamineBoundIsSharedAcrossStores(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	var stores []beads.Store
	for range 3 {
		seed, _, _ := seedRetentionBacklog(now, []string{"alpha"}, 2*orderTrackingRetentionBatch+minClosedOrderTrackingRetained, func(int) bool { return true })
		stores = append(stores, &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)})
	}
	const examine = 3*orderTrackingRetentionBatch + 10
	result, err := retentionSweepAcross(stores, now, retentionTestPolicy, nil, orderTrackingRetentionBudget{limit: 100, examine: examine})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if result.examined != examine || result.stop != orderTrackingRetentionStopExamined || result.deleted != 0 {
		t.Fatalf("result = %+v, want %d examined in all, stop %q, nothing deleted", result, examine, orderTrackingRetentionStopExamined)
	}
}

// TestSweepClosedOrderTrackingRetentionAcrossStoresBoundedStopsAtItsExamineBound
// is the controller cycle's own entry point, with a backlog of more candidates
// than its bound whose candidates all own live work: nothing is ever deleted, so
// the delete cap (100) is never reached, and the pass still stops after the
// candidates the cycle may examine instead of reading the whole backlog.
func TestSweepClosedOrderTrackingRetentionAcrossStoresBoundedStopsAtItsExamineBound(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 1300+minClosedOrderTrackingRetained, func(int) bool { return true })
	if len(candidates) <= orderTrackingRetentionWatchdogExamineBudget {
		t.Fatalf("fixture: %d candidates do not exceed the examine bound %d", len(candidates), orderTrackingRetentionWatchdogExamineBudget)
	}
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(10000, seed, nil)}
	deleted, err := sweepClosedOrderTrackingRetentionAcrossStoresBounded([]beads.Store{store}, now, retentionTestPolicy, nil, orderTrackingRetentionWatchdogDeleteBudget)
	if err != nil || deleted != 0 {
		t.Fatalf("sweep = (%d, %v), want (0, nil)", deleted, err)
	}
	// Every batch is kept whole, so there is no re-check: one read of the open
	// beads per batch, and the batches stop at the bound. A batch never holds
	// more candidates than the delete cap still allows, so here they are the
	// size of the cap.
	size := min(orderTrackingRetentionBatch, orderTrackingRetentionWatchdogDeleteBudget)
	wantBatches := (orderTrackingRetentionWatchdogExamineBudget + size - 1) / size
	if got := int(store.openLists.Load()); got != wantBatches {
		t.Fatalf("reads of the open beads = %d, want %d (the batches that fit in the %d candidates the cycle may examine)", got, wantBatches, orderTrackingRetentionWatchdogExamineBudget)
	}
}

// openListFailsStore cannot read the open beads, as a store whose server went
// away between the closed history and the screen cannot.
type openListFailsStore struct {
	*retentionProbeStore
}

func (s *openListFailsStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.AllowScan && q.Label == "" && q.Status == "" {
		return nil, errors.New("store unreachable")
	}
	return s.retentionProbeStore.List(q)
}

// TestPruneClosedOrderTrackingRetentionFailsClosedWhenTheScreenCannotRead: a
// screen that cannot read the open beads cannot prove a batch safe, so nothing
// is deleted and the error is returned.
func TestPruneClosedOrderTrackingRetentionFailsClosedWhenTheScreenCannotRead(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 5+minClosedOrderTrackingRetained, func(int) bool { return false })
	probe := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	prune, err := pruneClosedOrderTrackingRetention(&openListFailsStore{probe}, now, retentionTestPolicy, orderTrackingRetentionBudget{})
	if err == nil || !strings.Contains(err.Error(), "store unreachable") {
		t.Fatalf("err = %v, want the read error", err)
	}
	if prune.deleted != 0 || len(probe.batches) != 0 {
		t.Fatalf("deleted %d in %d batch(es), want nothing", prune.deleted, len(probe.batches))
	}
	if left := remainingBeads(t, probe, candidates); len(left) != len(candidates) {
		t.Fatalf("%d of %d candidates left, want all", len(left), len(candidates))
	}
}

// TestOrderTrackingRetentionLiveRootsKeepsAtLeastWhatThePerRootCheckKeeps
// compares the set screen with the per-root check it replaces
// (assertWorkflowDeleteLeavesNothingStranded) over every shape of live work
// the check knows: a member stamped with the root, a step linked by ParentID
// only, a grandchild under a closed step, a transient message, work under a
// transient bead, a graph.v2 dependent, closed members only, and nothing at
// all. The screen keeps every root the check keeps, plus the two shapes pinned
// below, and never reports a bead outside the ids it was asked about.
func TestOrderTrackingRetentionLiveRootsKeepsAtLeastWhatThePerRootCheckKeeps(t *testing.T) {
	root := func(id string) beads.Bead {
		return beads.Bead{ID: id, Title: "order:x", Status: "closed", Type: "task", Labels: []string{labelOrderTracking}}
	}
	stamped := func(id, rootID, status string) beads.Bead {
		return beads.Bead{ID: id, Title: "step", Status: status, Type: "task", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: rootID}}
	}
	seed := []beads.Bead{
		root("r-stamped"), stamped("s1", "r-stamped", "open"),
		root("r-parent"),
		{ID: "s2", Title: "step", Status: "in_progress", Type: "task", ParentID: "r-parent"},
		root("r-grand"),
		{ID: "g-mid", Title: "mid", Status: "closed", Type: "task", ParentID: "r-grand"},
		{ID: "g-leaf", Title: "leaf", Status: "open", Type: "task", ParentID: "g-mid"},
		root("r-mail"),
		{ID: "m1", Title: "mail", Status: "open", Type: "message", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "r-mail"}},
		root("r-closed"), stamped("c1", "r-closed", "closed"),
		root("r-none"),
		root("r-stamped-chain"),
		{ID: "sc-mid", Title: "mid", Status: "closed", Type: "task", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "r-stamped-chain"}},
		{ID: "sc-leaf", Title: "leaf", Status: "open", Type: "task", ParentID: "sc-mid"},
		root("r-other"),
		{ID: "other-step", Title: "step", Status: "open", Type: "task", ParentID: "unrelated-open-parent"},
		{ID: "unrelated-open-parent", Title: "p", Status: "open", Type: "task"},
		// Work under a transient bead: the mail is not live work, its open child is.
		root("r-undermail"),
		{ID: "m2", Title: "mail", Status: "open", Type: "message", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "r-undermail"}},
		{ID: "e2", Title: "step", Status: "open", Type: "task", ParentID: "m2"},
		// A graph.v2 shape: a stamped dependent of the root (a blocks edge), closed,
		// with an open step linked to it by ParentID and carrying no stamp itself.
		{ID: "r-graph", Title: "order:x", Status: "closed", Type: "task", Labels: []string{labelOrderTracking}, Metadata: map[string]string{beadmeta.StepRefMetadataKey: "root"}},
		stamped("d1", "r-graph", "closed"),
		{ID: "e1", Title: "step", Status: "open", Type: "task", ParentID: "d1"},
	}
	deps := []beads.Dep{{IssueID: "d1", DependsOnID: "r-graph", Type: "blocks"}}
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, deps)}
	ids := []string{"r-stamped", "r-parent", "r-grand", "r-mail", "r-closed", "r-none", "r-stamped-chain", "r-other", "r-undermail", "r-graph"}
	// Roots the screen keeps and the per-root check lets go: an open step below
	// a member (or a transient bead) that carries the root's stamp, linked to it
	// by ParentID only.
	keptMore := []string{"r-stamped-chain", "r-undermail"}

	live, err := orderTrackingRetentionLiveRoots(store, ids)
	if err != nil {
		t.Fatalf("orderTrackingRetentionLiveRoots: %v", err)
	}
	for _, id := range ids {
		perRoot := assertWorkflowDeleteLeavesNothingStranded(store, id, nil)
		if perRoot != nil && !errors.Is(perRoot, errWorkflowDeleteLiveDescendants) {
			t.Fatalf("per-root check of %s: %v", id, perRoot)
		}
		_, kept := live[id]
		perRootKeeps := perRoot != nil
		switch {
		case perRootKeeps && !kept:
			t.Errorf("%s: the per-root check keeps it and the set screen does not", id)
		case !perRootKeeps && kept && !slices.Contains(keptMore, id):
			t.Errorf("%s: the set screen keeps it and the per-root check does not", id)
		}
	}
	// The roots the screen keeps and the check lets go: the check reaches a
	// stamped member only through the membership index (closed, or transient,
	// so no hit) and the walk (the member is not a ParentID child of the root);
	// the screen reads the member's own root stamp and keeps the root. It is a
	// root kept one sweep longer, never a stranded step.
	for _, id := range keptMore {
		if _, kept := live[id]; !kept {
			t.Errorf("%s: the screen lets go of a root with an open step below a stamped member", id)
		}
	}
	for id := range live {
		if !slices.Contains(ids, id) {
			t.Errorf("screen reported %s, which it was not asked about", id)
		}
	}
	if got := store.getCalls.Load(); got < 1 {
		t.Fatalf("Get calls = %d, want the closed ancestors read (g-mid, sc-mid)", got)
	}
}

// TestOrderTrackingRetentionLiveRootsReadsNoAncestorOfATransientBead: an open
// notification bead hanging from a parent the store does not hold (deleted, as
// retention leaves them) is not live work, so its missing ancestor costs no
// read; an open step in the same position does.
func TestOrderTrackingRetentionLiveRootsReadsNoAncestorOfATransientBead(t *testing.T) {
	seed := []beads.Bead{
		{ID: "r-1", Title: "order:x", Status: "closed", Type: "task", Labels: []string{labelOrderTracking}},
		{ID: "mail-1", Title: "mail", Status: "open", Type: "message", ParentID: "gone-parent"},
		{ID: "nudge-1", Title: "nudge", Status: "open", Type: "message", ParentID: "gone-parent-2"},
	}
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	live, err := orderTrackingRetentionLiveRoots(store, []string{"r-1"})
	if err != nil || len(live) != 0 {
		t.Fatalf("live = %v, %v, want nothing live", live, err)
	}
	if got := store.getCalls.Load(); got != 0 {
		t.Fatalf("Get calls = %d, want none for the ancestors of notification beads", got)
	}
	if _, err := store.Create(beads.Bead{ID: "step-1", Title: "step", Status: "open", Type: "task", ParentID: "gone-parent-3"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := orderTrackingRetentionLiveRoots(store, []string{"r-1"}); err != nil {
		t.Fatalf("orderTrackingRetentionLiveRoots: %v", err)
	}
	if got := store.getCalls.Load(); got == 0 {
		t.Fatalf("Get calls = 0, want the missing ancestor of an open step confirmed")
	}
}

// listFailsStore cannot read the closed tracking history, as a store whose
// backing server is down cannot.
type listFailsStore struct {
	*beads.MemStore
}

func (s *listFailsStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Label == labelOrderTracking {
		return nil, errors.New("store unreachable")
	}
	return s.MemStore.List(q)
}

// TestRetentionGateFailsClosedOnAnUnreadableStoreWithOrWithoutConfirm: one
// store whose history cannot be read blocks the retention deletions of every
// store, readable ones included, whether or not --confirm is given: --confirm
// acknowledges the size of a delete, not a store the sweep cannot see.
func TestRetentionGateFailsClosedOnAnUnreadableStoreWithOrWithoutConfirm(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	for _, confirm := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirm), func(t *testing.T) {
			seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 5+minClosedOrderTrackingRetained, func(int) bool { return false })
			readable := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
			unreadable := &listFailsStore{MemStore: beads.NewMemStore()}
			var stderr bytes.Buffer

			gate := retentionGateOver([]beads.Store{readable, unreadable}, now, retentionTestPolicy, nil, confirm, orderTrackingRetentionBudget{}, &stderr)
			if !gate.blocked || gate.sweep.deleted != 0 || len(readable.batches) != 0 {
				t.Fatalf("gate = %+v with %d batch(es), want it blocked with nothing deleted", gate, len(readable.batches))
			}
			if got := stderr.String(); !strings.Contains(got, "cannot count eligible beads for confirm gate") || !strings.Contains(got, "store unreachable") {
				t.Fatalf("stderr = %q, want the fail-closed message naming the read error", got)
			}
			if left := remainingBeads(t, readable, candidates); len(left) != len(candidates) {
				t.Fatalf("%d of %d candidates left in the readable store, want all of them", len(left), len(candidates))
			}
		})
	}
}

// TestRetentionGateReadsEachStoresHistoryOnce: the gate's count and the prune
// work from the same read of each store's closed history, with or without
// --confirm, instead of reading it for the count and again for the sweep.
func TestRetentionGateReadsEachStoresHistoryOnce(t *testing.T) {
	t.Skip("upstream d61eaa73e: the command sweep re-reads each store's closed history; our shared single-read gate was removed (BR-004)")
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	for _, confirm := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirm), func(t *testing.T) {
			t.Setenv("GC_BULK_DELETE_CONFIRM_THRESHOLD", "1000")
			seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 30+minClosedOrderTrackingRetained, func(int) bool { return false })
			store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
			var stderr bytes.Buffer
			gate := retentionGateOver([]beads.Store{store}, now, retentionTestPolicy, nil, confirm, orderTrackingRetentionBudget{}, &stderr)
			if gate.blocked || gate.err != nil || gate.sweep.deleted != len(candidates) {
				t.Fatalf("gate = %+v (stderr %q), want %d deleted", gate, stderr.String(), len(candidates))
			}
			if got := store.historyReads.Load(); got != 1 {
				t.Fatalf("closed-history reads = %d, want 1 shared by the count and the prune", got)
			}
		})
	}
}

// TestRetentionGateStillBlocksAboveTheThresholdWithoutConfirm keeps the gate
// itself: more eligible beads than the threshold, no --confirm, nothing deleted.
func TestRetentionGateStillBlocksAboveTheThresholdWithoutConfirm(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	t.Setenv("GC_BULK_DELETE_CONFIRM_THRESHOLD", "5")
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 6+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	var stderr bytes.Buffer
	gate := retentionGateOver([]beads.Store{store}, now, retentionTestPolicy, nil, false, orderTrackingRetentionBudget{}, &stderr)
	if !gate.blocked || !strings.Contains(stderr.String(), "6 beads would be deleted") {
		t.Fatalf("gate = %+v, stderr %q, want it blocked on 6 eligible beads", gate, stderr.String())
	}
	if left := remainingBeads(t, store, candidates); len(left) != len(candidates) {
		t.Fatalf("%d of %d candidates left, want all", len(left), len(candidates))
	}
}

// retentionBudgetCityFixture builds a file-backed city holding total closed
// tracking beads of one order, all expired, and returns a function that counts
// the ones still present.
func retentionBudgetCityFixture(t *testing.T, total int) (remaining func() int) {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	cityDir := t.TempDir()
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	t.Setenv("GC_CITY_ROOT", cityDir)
	t.Setenv("GC_RIG", "")
	t.Setenv("GC_RIG_ROOT", "")
	t.Chdir(cityDir)
	writeFile(t, filepath.Join(cityDir, "city.toml"), `[workspace]
name = "test-city"
prefix = "ct"

[beads.policies.order_tracking]
delete_after_close = "1ns"
`)
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatal(err)
	}
	store, err := openStoreAtForCity(cityDir, cityDir)
	if err != nil {
		t.Fatalf("openStoreAtForCity(city): %v", err)
	}
	ids := make([]string, 0, total)
	for i := range total {
		tracking, err := store.Create(beads.Bead{
			Title:     "order:cleanup",
			Labels:    []string{"order-run:cleanup", labelOrderTracking},
			Ephemeral: true,
		})
		if err != nil {
			t.Fatalf("Create(tracking-%d): %v", i, err)
		}
		if err := store.Close(tracking.ID); err != nil {
			t.Fatalf("Close(tracking-%d): %v", i, err)
		}
		ids = append(ids, tracking.ID)
	}
	return func() int {
		t.Helper()
		reopened, err := openStoreAtForCity(cityDir, cityDir)
		if err != nil {
			t.Fatalf("openStoreAtForCity(city reopen): %v", err)
		}
		return len(remainingBeads(t, reopened, ids))
	}
}

func runSweepTrackingCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := newOrderSweepTrackingCmd(&stdout, &stderr)
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String() + stderr.String(), err
}

// TestSweepOrderTrackingCommandTimeBudgetStopsCleanlyAndTheNextRunContinues:
// a spent --time-budget deletes nothing, exits 0 and says what is left; a
// roomy one finishes the work. The budget is measured from the command's start.
func TestSweepOrderTrackingCommandTimeBudgetStopsCleanlyAndTheNextRunContinues(t *testing.T) {
	t.Skip("superseded by upstream d61eaa73e: --time-budget was replaced by --check-budget")
	total := minClosedOrderTrackingRetained + 5
	remaining := retentionBudgetCityFixture(t, total)

	out, err := runSweepTrackingCommand(t, "--time-budget", "1ns", "--confirm")
	if err != nil {
		t.Fatalf("sweep-tracking --time-budget 1ns: %v (want exit 0); output: %s", err, out)
	}
	if got := remaining(); got != total {
		t.Fatalf("remaining after the spent budget = %d, want %d", got, total)
	}
	if !strings.Contains(out, "deleted 0 closed order-tracking bead") || !strings.Contains(out, "stopped at --time-budget 1ns: 1 store(s) not reached; the rest is left for the next run") {
		t.Fatalf("output = %q, want the budget stop naming the store not reached", out)
	}

	out, err = runSweepTrackingCommand(t, "--time-budget", "1h", "--confirm")
	if err != nil {
		t.Fatalf("sweep-tracking --time-budget 1h: %v; output: %s", err, out)
	}
	if got := remaining(); got != minClosedOrderTrackingRetained {
		t.Fatalf("remaining after the roomy budget = %d, want the retain floor %d", got, minClosedOrderTrackingRetained)
	}
	if !strings.Contains(out, "deleted 5 closed order-tracking bead") || strings.Contains(out, "stopped at") {
		t.Fatalf("output = %q, want the 5 beads deleted with no stop", out)
	}
}

func TestSweepOrderTrackingCommandRejectsNegativeTimeBudget(t *testing.T) {
	t.Skip("superseded by upstream d61eaa73e: --time-budget was replaced by --check-budget")
	if _, err := runSweepTrackingCommand(t, "--time-budget", "-1s"); err == nil {
		t.Fatal("sweep-tracking --time-budget -1s succeeded, want it refused")
	}
}

// TestSweepOrderTrackingCommandQuietStillSaysTheBudgetStopped: the packaged
// order runs with --quiet, and a run its time budget cut short must still say
// so (on stderr), or a backlog that is not draining looks like a clean run.
func TestSweepOrderTrackingCommandQuietStillSaysTheBudgetStopped(t *testing.T) {
	t.Skip("superseded by upstream d61eaa73e: --quiet budget stops are reported by --check-budget and reportOrderTrackingRetentionCutShort")
	total := minClosedOrderTrackingRetained + 5
	remaining := retentionBudgetCityFixture(t, total)
	var stdout, stderr bytes.Buffer
	cmd := newOrderSweepTrackingCmd(&stdout, &stderr)
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--quiet", "--time-budget", "1ns", "--confirm"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sweep-tracking --quiet --time-budget 1ns: %v (want exit 0); stderr: %s", err, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want nothing under --quiet", stdout.String())
	}
	if got := stderr.String(); !strings.Contains(got, "stopped at --time-budget 1ns") || !strings.Contains(got, "the rest is left for the next run") {
		t.Fatalf("stderr = %q, want the budget stop reported under --quiet", got)
	}
	if got := remaining(); got != total {
		t.Fatalf("remaining = %d, want %d: a spent budget deletes nothing", got, total)
	}
}

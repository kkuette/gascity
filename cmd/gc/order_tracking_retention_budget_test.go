package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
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

	result, err := sweepClosedOrderTrackingRetentionAcrossStores([]beads.Store{store}, now, orderTrackingRetentionPolicy{
		deleteAfterClose: 24 * time.Hour,
		retainLast:       minClosedOrderTrackingRetained,
	}, nil, 0)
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

// retentionProbeStore records how the retention prune reads and deletes. Its
// reads of a root's members (the "nothing left stranded" screen, and the
// set-level re-check before a delete) can be slowed, to make overlap between
// workers observable, and counted; deletes go through DeleteBatch and are
// recorded one batch at a time. DeleteBatch is only ever called from the
// goroutine that runs the prune, so batches needs no lock; the read counters
// are touched by the screening workers and are atomic.
type retentionProbeStore struct {
	*beads.MemStore
	delay       time.Duration
	rootReads   atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	listCalls   atomic.Int32
	// historyReads counts the reads of the closed tracking history.
	historyReads atomic.Int32
	// afterRootReads runs after each members read, with the running count.
	afterRootReads func(n int32)
	batches        [][]string
}

func (s *retentionProbeStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls.Add(1)
	if q.Label == labelOrderTracking && q.Status == "closed" {
		s.historyReads.Add(1)
	}
	if q.Metadata[beadmeta.RootBeadIDMetadataKey] == "" {
		return s.MemStore.List(q)
	}
	running := s.inFlight.Add(1)
	for {
		seen := s.maxInFlight.Load()
		if running <= seen || s.maxInFlight.CompareAndSwap(seen, running) {
			break
		}
	}
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	got, err := s.MemStore.List(q)
	s.inFlight.Add(-1)
	n := s.rootReads.Add(1)
	if s.afterRootReads != nil {
		s.afterRootReads(n)
	}
	return got, err
}

func (s *retentionProbeStore) DeleteBatch(ids []string) error {
	s.batches = append(s.batches, slices.Clone(ids))
	for _, id := range ids {
		if err := s.MemStore.Delete(id); err != nil {
			return err
		}
	}
	return nil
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
// final set of a prune over a backlog bigger than one chunk, with live work
// under some candidates and three orders: with and without a cap it deletes
// exactly the candidates that own nothing live, in the order the rule takes
// them, and never one that owns an open step. The screens run in parallel, so
// this is also the case to run under -race.
func TestPruneClosedOrderTrackingRetentionDeletesWhatTheRuleSelects(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	names := []string{"alpha", "beta", "gamma"}
	const perOrder = 100
	liveEverySeventh := func(i int) bool { return i%7 == 3 }
	for _, limit := range []int{0, 100} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			seed, candidates, owners := seedRetentionBacklog(now, names, perOrder, liveEverySeventh)
			if len(candidates) <= orderTrackingRetentionChunk*2 {
				t.Fatalf("backlog of %d candidates does not span several chunks", len(candidates))
			}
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

			prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, nil, orderTrackingRetentionBudget{limit: limit})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if prune.deleted != len(want) {
				t.Fatalf("deleted = %d, want %d", prune.deleted, len(want))
			}
			var batched []string
			for _, batch := range store.batches {
				if len(batch) > orderTrackingRetentionChunk {
					t.Fatalf("a delete batch holds %d ids, want at most one chunk of %d", len(batch), orderTrackingRetentionChunk)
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

// TestPruneClosedOrderTrackingRetentionScreensInParallelWithinTheWorkerBound
// shows the screens overlap, and never by more than the worker bound.
func TestPruneClosedOrderTrackingRetentionScreensInParallelWithinTheWorkerBound(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 40+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil), delay: 2 * time.Millisecond}

	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, nil, orderTrackingRetentionBudget{})
	if err != nil || prune.deleted != len(candidates) {
		t.Fatalf("prune = (%d, %v), want (%d, nil)", prune.deleted, err, len(candidates))
	}
	if got := store.maxInFlight.Load(); got < 2 || got > orderTrackingRetentionCheckWorkers {
		t.Fatalf("most member reads in flight = %d, want between 2 and the worker bound %d", got, orderTrackingRetentionCheckWorkers)
	}
}

// TestPruneClosedOrderTrackingRetentionKeepsWhatEarlierChunksDeletedAtDeadline
// is the interrupted pass: a run stopped by its deadline between chunks has
// deleted the chunks it finished, reports why it stopped and how many
// candidates it never examined, and leaves exactly those in the store.
func TestPruneClosedOrderTrackingRetentionKeepsWhatEarlierChunksDeletedAtDeadline(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 3*orderTrackingRetentionChunk+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}

	// The clock reads "past the deadline" once the first chunk is deleted.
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
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, nil, budget)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.stop != orderTrackingRetentionStopDeadline {
		t.Fatalf("stop = %q, want %q", prune.stop, orderTrackingRetentionStopDeadline)
	}
	if prune.deleted != orderTrackingRetentionChunk || len(store.batches) != 1 {
		t.Fatalf("deleted = %d in %d batch(es), want one chunk of %d", prune.deleted, len(store.batches), orderTrackingRetentionChunk)
	}
	if want := len(candidates) - orderTrackingRetentionChunk; prune.unexamined != want {
		t.Fatalf("unexamined = %d, want %d", prune.unexamined, want)
	}
	if left := remainingBeads(t, store, candidates); len(left) != prune.unexamined {
		t.Fatalf("%d candidates left in the store, want the %d it did not examine", len(left), prune.unexamined)
	}
	for _, id := range store.batches[0] {
		if _, err := store.Get(id); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Get(%s) = %v, want it deleted with the first chunk", id, err)
		}
	}
}

// TestPruneClosedOrderTrackingRetentionDeadlineInsideAChunkDeletesTheScreened
// stops the budget while a chunk is being screened. Every candidate is then
// either deleted (it was screened and cleared) or reported unexamined (it was
// not), none is lost between the two, and the deletes did happen.
func TestPruneClosedOrderTrackingRetentionDeadlineInsideAChunkDeletesTheScreened(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 3*orderTrackingRetentionChunk+minClosedOrderTrackingRetained, func(int) bool { return false })
	store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
	const screenedBeforeDeadline = orderTrackingRetentionChunk / 2
	var expired atomic.Bool
	store.afterRootReads = func(n int32) {
		if n >= screenedBeforeDeadline {
			expired.Store(true)
		}
	}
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
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, nil, budget)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.stop != orderTrackingRetentionStopDeadline {
		t.Fatalf("stop = %q, want %q", prune.stop, orderTrackingRetentionStopDeadline)
	}
	if prune.deleted < screenedBeforeDeadline || prune.deleted >= orderTrackingRetentionChunk {
		t.Fatalf("deleted = %d, want the screened part of one chunk (at least %d, under %d)", prune.deleted, screenedBeforeDeadline, orderTrackingRetentionChunk)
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
	prune, err := pruneClosedOrderTrackingRetention(store, now, retentionTestPolicy, nil, orderTrackingRetentionBudget{deadline: time.Now().Add(-time.Second)})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if prune.deleted != 0 || prune.unexamined != len(candidates) || prune.stop != orderTrackingRetentionStopDeadline || len(store.batches) != 0 {
		t.Fatalf("prune = %+v with %d batch(es), want nothing deleted and all %d unexamined", prune, len(store.batches), len(candidates))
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

			gate := runClosedOrderTrackingRetentionGate([]beads.Store{readable, unreadable}, now, retentionTestPolicy, nil, confirm, orderTrackingRetentionBudget{}, &stderr)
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
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	for _, confirm := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirm), func(t *testing.T) {
			t.Setenv("GC_BULK_DELETE_CONFIRM_THRESHOLD", "1000")
			seed, candidates, _ := seedRetentionBacklog(now, []string{"alpha"}, 30+minClosedOrderTrackingRetained, func(int) bool { return false })
			store := &retentionProbeStore{MemStore: beads.NewMemStoreFrom(1000, seed, nil)}
			var stderr bytes.Buffer
			gate := runClosedOrderTrackingRetentionGate([]beads.Store{store}, now, retentionTestPolicy, nil, confirm, orderTrackingRetentionBudget{}, &stderr)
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
	gate := runClosedOrderTrackingRetentionGate([]beads.Store{store}, now, retentionTestPolicy, nil, false, orderTrackingRetentionBudget{}, &stderr)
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
	if _, err := runSweepTrackingCommand(t, "--time-budget", "-1s"); err == nil {
		t.Fatal("sweep-tracking --time-budget -1s succeeded, want it refused")
	}
}

// TestSweepOrderTrackingCommandQuietStillSaysTheBudgetStopped: the packaged
// order runs with --quiet, and a run its time budget cut short must still say
// so (on stderr), or a backlog that is not draining looks like a clean run.
func TestSweepOrderTrackingCommandQuietStillSaysTheBudgetStopped(t *testing.T) {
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

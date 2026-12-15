package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
	"github.com/gastownhall/gascity/internal/graphv2"
)

// These rows pin the done-workflow verdict for a workflow whose input convoy
// was repointed in flight. A workflow that plans its own work points
// gc.input_convoy_id at the convoy its drain step runs, while
// gc.var.convoy_id keeps the convoy it was launched on. When the drain
// finishes the repointed convoy is all terminal although the workflow is
// still running its later steps: only the launch convoy says whether the
// requested work is done. The cases A to D follow the reproduction cases of
// upstream issue 9325.

const (
	launchWorkerSeat   = "worker-1"
	launchRouteTarget  = "rig/worker"
	launchOtherLane    = "rig/other-lane"
	launchPoolSeat     = "rig/pool-seat-3"
	launchVarMetadata  = beadmeta.FormulaVarPrefix + graphv2.ConvoyIDVar
	launchSourceOpen   = "open"
	launchSourceClosed = "closed"
	launchSourceLane   = "handed_off"
	launchSourceSeat   = "held_by_seat"
	launchLotClosed    = "closed"
	launchLotOpen      = "open"
)

// launchFixture is a workflow root over a launch convoy (tracking the source
// work) and an implementation convoy (tracking the lots its drain runs).
type launchFixture struct {
	store   *beads.MemStore
	source  beads.Bead
	launch  beads.Bead
	impl    beads.Bead
	lots    []beads.Bead
	root    beads.Bead
	step    beads.Bead
	stamped beads.Bead
}

type launchOpts struct {
	source string
	lots   []string
	// repointed makes gc.input_convoy_id the implementation convoy; otherwise
	// it stays the launch convoy.
	repointed bool
	// launchVar is the gc.var.convoy_id the root carries: "launch" (the launch
	// convoy id), "input" (whatever gc.input_convoy_id is), or "" (absent).
	launchVar string
	// launchTracksNothing leaves the launch convoy without members.
	launchTracksNothing bool
	// drain adds the drain step of the workflow, expanded over the
	// implementation convoy.
	drain bool
}

func newLaunchFixture(t *testing.T, opts launchOpts) launchFixture {
	t.Helper()
	store := beads.NewMemStore()
	f := launchFixture{store: store}
	create := func(b beads.Bead) beads.Bead {
		t.Helper()
		got, err := store.Create(b)
		if err != nil {
			t.Fatalf("create %q: %v", b.Title, err)
		}
		return got
	}
	setStatus := func(id, status, assignee string) {
		t.Helper()
		u := beads.UpdateOpts{Status: strPtr(status)}
		if assignee != "" {
			u.Assignee = strPtr(assignee)
		}
		if err := store.Update(id, u); err != nil {
			t.Fatalf("update %s: %v", id, err)
		}
	}
	work := beadstest.Work(store)
	classes := convoy.MemberClasses{Convoy: work}
	track := func(convoyID, itemID string) {
		t.Helper()
		if err := convoy.TrackItemIn(classes, convoyID, itemID); err != nil {
			t.Fatalf("track %s in %s: %v", itemID, convoyID, err)
		}
	}

	f.source = create(beads.Bead{Title: "source work", Type: "task"})
	switch opts.source {
	case launchSourceClosed:
		if err := store.Close(f.source.ID); err != nil {
			t.Fatal(err)
		}
	case launchSourceLane:
		setStatus(f.source.ID, "open", launchOtherLane)
	case launchSourceSeat:
		setStatus(f.source.ID, "open", launchPoolSeat)
	}
	f.launch = create(beads.Bead{Title: "launch convoy", Type: "convoy"})
	if !opts.launchTracksNothing {
		track(f.launch.ID, f.source.ID)
	}
	f.impl = create(beads.Bead{Title: "implementation convoy", Type: "convoy"})
	for i, status := range opts.lots {
		lot := create(beads.Bead{Title: fmt.Sprintf("lot %d", i+1), Type: "task"})
		switch status {
		case launchLotClosed:
			if err := store.Close(lot.ID); err != nil {
				t.Fatal(err)
			}
		case launchSourceLane:
			setStatus(lot.ID, "open", launchOtherLane)
		case launchLotOpen:
		default:
			t.Fatalf("unknown lot status %q", status)
		}
		track(f.impl.ID, lot.ID)
		f.lots = append(f.lots, lot)
	}

	input := f.launch.ID
	if opts.repointed {
		input = f.impl.ID
	}
	rootMeta := map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
		beadmeta.InputConvoyIDMetadataKey:   input,
		beadmeta.RoutedToMetadataKey:        launchRouteTarget,
	}
	switch opts.launchVar {
	case "launch":
		rootMeta[launchVarMetadata] = f.launch.ID
	case "input":
		rootMeta[launchVarMetadata] = input
	}
	f.root = create(beads.Bead{Title: "workflow root", Type: "task", Metadata: rootMeta})
	f.step = create(beads.Bead{Title: "review", Type: "task", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: f.root.ID,
		beadmeta.RoutedToMetadataKey:   launchRouteTarget,
	}})
	f.stamped = create(beads.Bead{Title: "publish", Type: "task", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:    f.root.ID,
		beadmeta.InputConvoyIDMetadataKey: input,
		beadmeta.RoutedToMetadataKey:      launchRouteTarget,
	}})
	if opts.drain {
		create(beads.Bead{Title: "drain", Type: "task", Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey:          f.root.ID,
			beadmeta.KindMetadataKey:                beadmeta.KindDrain,
			beadmeta.DrainStateMetadataKey:          beadmeta.DrainStateExpanded,
			beadmeta.DrainParentConvoyIDMetadataKey: f.impl.ID,
			beadmeta.DrainCountMetadataKey:          fmt.Sprint(len(opts.lots)),
		}})
	}
	return f
}

// candidates are the three beads whose verdict must agree: the root, a step,
// and a step that carries the input convoy id beside its root id.
func (f launchFixture) candidates() map[string]beads.Bead {
	return map[string]beads.Bead{"root": f.root, "step": f.step, "stamped step": f.stamped}
}

func launchVerdictOn(t *testing.T, store beads.Store, candidate beads.Bead, ids []string) workflowInputVerdict {
	t.Helper()
	verdict, err := workflowInputDone(context.Background(), beadstest.Work(store), candidate, ids, nil)
	if err != nil {
		t.Fatalf("workflowInputDone(%s): %v", candidate.ID, err)
	}
	return verdict
}

func (f launchFixture) assertVerdict(t *testing.T, want workflowInputState) {
	t.Helper()
	for name, candidate := range f.candidates() {
		verdict := launchVerdictOn(t, f.store, candidate, []string{launchWorkerSeat})
		if verdict.State != want || verdict.RootID != f.root.ID {
			t.Errorf("%s: verdict = {root %q, state %v}, want {root %q, state %v}", name, verdict.RootID, verdict.State, f.root.ID, want)
		}
	}
}

func (f launchFixture) hookOps(t *testing.T, store beads.Store) hookClaimOps {
	t.Helper()
	return hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, ids []string, prove workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputDone(ctx, beadstest.Work(store), candidate, ids, prove)
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			return skipDoneWorkflow(store, verdict.RootID)
		},
	}
}

func launchHookOptions() hookClaimOptions {
	return hookClaimOptions{
		Assignee:           launchWorkerSeat,
		IdentityCandidates: []string{launchWorkerSeat},
		RouteTargets:       []string{launchRouteTarget},
	}
}

func (f launchFixture) assertAllOpen(t *testing.T) {
	t.Helper()
	for _, id := range []string{f.root.ID, f.step.ID, f.stamped.ID} {
		got, err := f.store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "closed" {
			t.Errorf("%s was closed (outcome=%q); the work the workflow was launched for is not done", id, got.Metadata[beadmeta.OutcomeMetadataKey])
		}
	}
}

func (f launchFixture) assertAllSkipped(t *testing.T) {
	t.Helper()
	for _, id := range []string{f.root.ID, f.step.ID, f.stamped.ID} {
		got, err := f.store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "closed" || got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
			t.Errorf("%s: status=%q outcome=%q, want closed/%s", id, got.Status, got.Metadata[beadmeta.OutcomeMetadataKey], beadmeta.OutcomeSkipped)
		}
		if got.Metadata["close_reason"] != hookSkipDoneWorkflowCloseReason {
			t.Errorf("%s close_reason = %q, want %q", id, got.Metadata["close_reason"], hookSkipDoneWorkflowCloseReason)
		}
	}
}

// launchReadFailStore fails every read whose subject is one convoy id (its
// children, its dependencies, the bead itself) and counts them.
type launchReadFailStore struct {
	beads.Store
	convoyID string
	reads    int
}

var errLaunchConvoyRead = errors.New("launch convoy store unavailable")

func (s *launchReadFailStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.ParentID == s.convoyID {
		s.reads++
		return nil, errLaunchConvoyRead
	}
	return s.Store.List(query)
}

func (s *launchReadFailStore) DepList(id, direction string) ([]beads.Dep, error) {
	if id == s.convoyID {
		s.reads++
		return nil, errLaunchConvoyRead
	}
	return s.Store.DepList(id, direction)
}

func (s *launchReadFailStore) Get(id string) (beads.Bead, error) {
	if id == s.convoyID {
		s.reads++
		return beads.Bead{}, errLaunchConvoyRead
	}
	return s.Store.Get(id)
}

// seatListCountingStore counts the listings of a workflow's steps, the read
// behind the workflow's own seats.
type seatListCountingStore struct {
	beads.Store
	rootID string
	lists  int
}

func (s *seatListCountingStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.Metadata[beadmeta.RootBeadIDMetadataKey] == s.rootID {
		s.lists++
	}
	return s.Store.List(query)
}

// Case A: the root was repointed at the implementation convoy, every lot is
// terminal, and the source work it was launched for is still open. The
// workflow is still running its later steps and is served, for the root, a
// step and a step stamped with the input convoy id alike.
func TestWorkflowInputDoneServesRepointedRootWhileLaunchWorkOpen(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceOpen, lots: []string{launchLotClosed, launchLotClosed},
		repointed: true, launchVar: "launch",
	})
	f.assertVerdict(t, workflowInputPending)
}

// Case D: case A once the workflow's own drain step ran the implementation
// convoy to its end.
func TestWorkflowInputDoneServesRepointedRootWithDrainTrace(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceOpen, lots: []string{launchLotClosed, launchLotClosed},
		repointed: true, launchVar: "launch", drain: true,
	})
	f.assertVerdict(t, workflowInputPending)
}

// Cases A and D through the claim path with the production verdict and
// retirement: the candidate is kept, nothing is closed, and no retirement is
// reported.
func TestDoHookClaimServesNextStepOfRepointedRoot(t *testing.T) {
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("drain trace=%t", drain), func(t *testing.T) {
			f := newLaunchFixture(t, launchOpts{
				source: launchSourceOpen, lots: []string{launchLotClosed, launchLotClosed},
				repointed: true, launchVar: "launch", drain: drain,
			})
			var stderr bytes.Buffer
			kept := retireDoneWorkflowCandidates([]beads.Bead{f.step}, launchHookOptions(), f.hookOps(t, f.store), "/work", &stderr)
			if len(kept) != 1 || kept[0].ID != f.step.ID {
				t.Fatalf("kept = %v, want the step %s served (stderr=%q)", kept, f.step.ID, stderr.String())
			}
			if strings.Contains(stderr.String(), "skipped") {
				t.Errorf("stderr reports a retirement: %q", stderr.String())
			}
			f.assertAllOpen(t)
		})
	}
}

// Case A2: the repointed convoy still has an open lot. The workflow is served
// as before, and the launch convoy is never read.
func TestWorkflowInputDoneRepointedRootWithOpenLotStaysPending(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceOpen, lots: []string{launchLotClosed, launchLotOpen},
		repointed: true, launchVar: "launch",
	})
	counting := &membershipCountingStore{Store: f.store, convoyID: f.launch.ID}
	for name, candidate := range f.candidates() {
		verdict := launchVerdictOn(t, counting, candidate, []string{launchWorkerSeat})
		if verdict.State != workflowInputPending {
			t.Errorf("%s: state = %v, want pending", name, verdict.State)
		}
	}
	if counting.childLists != 0 || counting.deps != 0 {
		t.Errorf("launch convoy membership read (children=%d, deps=%d) although the input convoy was still pending", counting.childLists, counting.deps)
	}
}

// Case B: a root that was not repointed keeps today's verdict while its source
// work is open, whether it carries no launch variable or one equal to its
// input. The launch convoy is not read a second time: the input convoy is it.
func TestWorkflowInputDoneNotRepointedRootServedWhileSourceOpen(t *testing.T) {
	for _, launchVar := range []string{"", "input"} {
		t.Run(fmt.Sprintf("launch var=%q", launchVar), func(t *testing.T) {
			f := newLaunchFixture(t, launchOpts{source: launchSourceOpen, launchVar: launchVar})
			f.assertVerdict(t, workflowInputPending)
		})
	}
}

// Case C: a root that was not repointed, whose source work is closed, is
// retired as it has always been: root and open steps close skipped with the
// retirement reason.
func TestDoHookClaimRetiresNotRepointedRootWithClosedSource(t *testing.T) {
	for _, launchVar := range []string{"", "input"} {
		t.Run(fmt.Sprintf("launch var=%q", launchVar), func(t *testing.T) {
			f := newLaunchFixture(t, launchOpts{source: launchSourceClosed, launchVar: launchVar})
			var stderr bytes.Buffer
			kept := retireDoneWorkflowCandidates([]beads.Bead{f.step}, launchHookOptions(), f.hookOps(t, f.store), "/work", &stderr)
			if len(kept) != 0 {
				t.Fatalf("kept = %v, want the candidate retired (stderr=%q)", kept, stderr.String())
			}
			f.assertAllSkipped(t)
		})
	}
}

// A repointed root whose launch work is closed is retired too: the requested
// work is done, and the later steps have nothing left to do.
func TestDoHookClaimRetiresRepointedRootWithClosedLaunchSource(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceClosed, lots: []string{launchLotClosed, launchLotClosed},
		repointed: true, launchVar: "launch", drain: true,
	})
	var stderr bytes.Buffer
	kept := retireDoneWorkflowCandidates([]beads.Bead{f.step}, launchHookOptions(), f.hookOps(t, f.store), "/work", &stderr)
	if len(kept) != 0 {
		t.Fatalf("kept = %v, want the candidate retired (stderr=%q)", kept, stderr.String())
	}
	f.assertAllSkipped(t)
}

// Launch work handed to another lane settles the launch convoy as it settles
// an input convoy: the workflow is complete.
func TestWorkflowInputDoneRepointedRootHandedOffLaunchSource(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceLane, lots: []string{launchLotClosed},
		repointed: true, launchVar: "launch",
	})
	f.assertVerdict(t, workflowInputComplete)
}

// Launch work held by a seat that ran a step of this workflow was never
// handed off: the workflow is served. The seat listing is read once for both
// convoys, although the lot handed to another lane needs it too.
func TestWorkflowInputDoneRepointedRootLaunchSourceHeldBySeat(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceSeat, lots: []string{launchSourceLane},
		repointed: true, launchVar: "launch",
	})
	if _, err := f.store.Create(beads.Bead{Title: "earlier step", Assignee: launchPoolSeat, Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: f.root.ID,
	}}); err != nil {
		t.Fatal(err)
	}
	counting := &seatListCountingStore{Store: f.store, rootID: f.root.ID}
	verdict := launchVerdictOn(t, counting, f.root, []string{launchWorkerSeat})
	if verdict.State != workflowInputPending {
		t.Fatalf("state = %v, want pending: the launch work is held by a seat of the workflow", verdict.State)
	}
	if counting.lists != 1 {
		t.Errorf("workflow steps listed %d times, want the seats read once for both convoys", counting.lists)
	}
}

// A repointed root with no launch variable cannot be told from a root planned
// on its own input: its verdict is today's. Absence of evidence never keeps a
// workflow alive.
func TestWorkflowInputDoneRepointedRootWithoutLaunchVar(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceOpen, lots: []string{launchLotClosed},
		repointed: true,
	})
	f.assertVerdict(t, workflowInputComplete)
}

// A launch convoy that is missing, empty, or whose members are all unresolved
// is no evidence of live work: the verdict stays complete.
func TestWorkflowInputDoneRepointedRootLaunchConvoyMissingOrEmpty(t *testing.T) {
	t.Run("convoy id the store does not hold", func(t *testing.T) {
		f := newLaunchFixture(t, launchOpts{
			source: launchSourceOpen, lots: []string{launchLotClosed},
			repointed: true, launchVar: "launch",
		})
		if err := f.store.SetMetadata(f.root.ID, launchVarMetadata, "gc-missing"); err != nil {
			t.Fatal(err)
		}
		root, err := f.store.Get(f.root.ID)
		if err != nil {
			t.Fatal(err)
		}
		if verdict := launchVerdictOn(t, f.store, root, nil); verdict.State != workflowInputComplete {
			t.Errorf("state = %v, want complete", verdict.State)
		}
	})
	t.Run("convoy without members", func(t *testing.T) {
		f := newLaunchFixture(t, launchOpts{
			source: launchSourceOpen, lots: []string{launchLotClosed},
			repointed: true, launchVar: "launch", launchTracksNothing: true,
		})
		f.assertVerdict(t, workflowInputComplete)
	})
	t.Run("members that cannot be resolved", func(t *testing.T) {
		f := newLaunchFixture(t, launchOpts{
			source: launchSourceOpen, lots: []string{launchLotClosed},
			repointed: true, launchVar: "launch", launchTracksNothing: true,
		})
		if err := f.store.DepAdd(f.launch.ID, "gc-ghost", convoy.TrackingDepType); err != nil {
			t.Fatal(err)
		}
		f.assertVerdict(t, workflowInputComplete)
	})
}

// A failure to read the launch convoy is an error, not a verdict: the claim
// path keeps the candidate and names the convoy, and nothing is retired.
func TestDoHookClaimKeepsCandidateWhenLaunchConvoyReadFails(t *testing.T) {
	f := newLaunchFixture(t, launchOpts{
		source: launchSourceOpen, lots: []string{launchLotClosed},
		repointed: true, launchVar: "launch",
	})
	failing := &launchReadFailStore{Store: f.store, convoyID: f.launch.ID}
	ops := f.hookOps(t, failing)
	retired := false
	ops.RetireWorkflow = func(context.Context, string, []string, workflowInputVerdict) error {
		retired = true
		return nil
	}

	_, err := workflowInputDone(context.Background(), beadstest.Work(failing), f.step, []string{launchWorkerSeat}, nil)
	if !errors.Is(err, errLaunchConvoyRead) || !strings.Contains(err.Error(), f.launch.ID) {
		t.Fatalf("workflowInputDone error = %v, want the launch convoy read failure naming %s", err, f.launch.ID)
	}

	var stderr bytes.Buffer
	kept := retireDoneWorkflowCandidates([]beads.Bead{f.step}, launchHookOptions(), ops, "/work", &stderr)
	if len(kept) != 1 {
		t.Fatalf("kept = %v, want the candidate kept on a read failure", kept)
	}
	if retired {
		t.Error("RetireWorkflow called although the launch convoy could not be read")
	}
	if !strings.Contains(stderr.String(), f.launch.ID) {
		t.Errorf("stderr = %q, want it to name the launch convoy %s", stderr.String(), f.launch.ID)
	}
	f.assertAllOpen(t)
}

// Every path that is pending before the launch convoy matters never reads it:
// a root with no input convoy, an open unassigned lot, a lot assigned to this
// seat, a lot held by a seat of the workflow. The launch convoy store fails
// every read, and none of these verdicts errors.
func TestWorkflowInputDonePendingPathsNeverReadLaunchConvoy(t *testing.T) {
	seatStep := func(t *testing.T, f launchFixture) {
		t.Helper()
		if _, err := f.store.Create(beads.Bead{Title: "earlier step", Assignee: launchPoolSeat, Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey: f.root.ID,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		opts  launchOpts
		setup func(t *testing.T, f launchFixture)
	}{
		{name: "open unassigned lot", opts: launchOpts{source: launchSourceOpen, lots: []string{launchLotOpen}, repointed: true, launchVar: "launch"}},
		{
			name: "lot assigned to this seat", opts: launchOpts{source: launchSourceOpen, lots: []string{launchLotClosed}, repointed: true, launchVar: "launch"},
			setup: func(t *testing.T, f launchFixture) {
				if err := f.store.Update(f.lots[0].ID, beads.UpdateOpts{Status: strPtr("open"), Assignee: strPtr(launchWorkerSeat)}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "lot held by a seat of the workflow", opts: launchOpts{source: launchSourceOpen, lots: []string{launchLotClosed}, repointed: true, launchVar: "launch"},
			setup: func(t *testing.T, f launchFixture) {
				if err := f.store.Update(f.lots[0].ID, beads.UpdateOpts{Status: strPtr("open"), Assignee: strPtr(launchPoolSeat)}); err != nil {
					t.Fatal(err)
				}
				seatStep(t, f)
			},
		},
		{name: "input convoy without members", opts: launchOpts{source: launchSourceOpen, repointed: true, launchVar: "launch"}},
		{
			name: "root without input convoy", opts: launchOpts{source: launchSourceOpen, lots: []string{launchLotClosed}, repointed: true, launchVar: "launch"},
			setup: func(t *testing.T, f launchFixture) {
				if err := f.store.SetMetadata(f.root.ID, beadmeta.InputConvoyIDMetadataKey, ""); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLaunchFixture(t, tc.opts)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			failing := &launchReadFailStore{Store: f.store, convoyID: f.launch.ID}
			for _, id := range []string{f.root.ID, f.step.ID} {
				candidate, err := f.store.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				verdict, err := workflowInputDone(context.Background(), beadstest.Work(failing), candidate, []string{launchWorkerSeat}, nil)
				if err != nil {
					t.Fatalf("workflowInputDone(%s): %v", id, err)
				}
				if verdict.State == workflowInputComplete {
					t.Fatalf("workflowInputDone(%s) = complete, want pending", id)
				}
			}
			if failing.reads != 0 {
				t.Errorf("launch convoy read %d times on a verdict decided before it", failing.reads)
			}
		})
	}
}

// repointedSplitFixture is newDoneWorkflowSplitFixture with its root repointed
// the way a workflow that plans its own work does: the root, in the binding,
// takes an implementation convoy of closed lots (in the work store) as its
// input, and keeps the convoy tracking the source work as its launch convoy.
func repointedSplitFixture(t *testing.T, sourceClosed bool) doneWorkflowSplitFixture {
	t.Helper()
	f := newDoneWorkflowSplitFixture(t, sourceClosed)
	impl, err := f.work.Create(beads.Bead{Title: "implementation convoy", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		lot, err := f.work.Create(beads.Bead{Title: fmt.Sprintf("lot %d", i), Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.work.Close(lot.ID); err != nil {
			t.Fatal(err)
		}
		if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(f.work)}, impl.ID, lot.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.binding.SetMetadata(f.root.ID, launchVarMetadata, f.convoyID); err != nil {
		t.Fatal(err)
	}
	if err := f.binding.SetMetadata(f.root.ID, beadmeta.InputConvoyIDMetadataKey, impl.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

// A binding-resident workflow repointed at an implementation convoy whose lots
// are all closed is served while the source work its launch convoy tracks is
// open: the launch convoy is read from the work store, the root from the
// binding.
func TestClassRoutedHookServesRepointedBindingResidentWorkflow(t *testing.T) {
	f := repointedSplitFixture(t, false)
	ops := classRoutedHookClaimOps(f.baseOps(t), f.route)

	kept, stderr := f.retire(t, ops, f.step)
	if len(kept) != 1 {
		t.Fatalf("candidate %s dropped (stderr=%q); the work the workflow was launched for is still open", f.step.ID, stderr)
	}
	f.assertOpen(t, f.root.ID, f.step.ID)
}

// The same split workflow is retired once its launch work is closed.
func TestClassRoutedHookRetiresRepointedBindingResidentWorkflowWithClosedSource(t *testing.T) {
	f := repointedSplitFixture(t, true)
	ops := classRoutedHookClaimOps(f.baseOps(t), f.route)

	kept, stderr := f.retire(t, ops, f.step)
	if len(kept) != 0 {
		t.Fatalf("candidate %s kept (stderr=%q); the launch work is closed and the workflow must be retired", f.step.ID, stderr)
	}
	f.assertSkipped(t, f.root.ID, f.step.ID)
}

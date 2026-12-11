package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
	"github.com/gastownhall/gascity/internal/dispatch"
)

// drainedInputFormula is a graph.v2 workflow shaped like one that plans its own
// work: a planning step, a drain step that runs the planned lots as separate
// item workflows, and a review step after the drain.
const drainedInputFormula = "drained-input"

const drainedInputFormulaBody = "formula = \"" + drainedInputFormula + "\"\nversion = 1\ncontract = \"graph.v2\"\ntype = \"workflow\"\n\n" +
	"[[steps]]\nid = \"plan-work\"\ntitle = \"Plan the work\"\n\n" +
	"[[steps]]\nid = \"drain\"\ntitle = \"Drain the lots\"\nneeds = [\"plan-work\"]\n\n" +
	"[steps.drain]\ncontext = \"separate\"\nformula = \"" + inheritStepFormula + "\"\n\n" +
	"[[steps]]\nid = \"review\"\ntitle = \"Review the lots\"\nneeds = [\"drain\"]\n"

// TestHookServesStepAfterOwnDrainOfRepointedInput is the ticket's scenario end
// to end over a store: a graph.v2 workflow is launched on a work bead with a
// real `gc sling --on`, its planning step repoints gc.input_convoy_id at the
// convoy of lots it planned, the control dispatcher expands the drain over
// those lots, and the lots are closed. The next `gc hook --claim` must serve
// the review step; retiring the workflow because "the input convoy is all
// terminal" would close the review and everything after it as skipped while
// the work bead the workflow was launched for is still open.
func TestHookServesStepAfterOwnDrainOfRepointedInput(t *testing.T) {
	store := beads.NewMemStore()
	source := mustCreateInheritBead(t, store, beads.Bead{Title: "source work", Type: "task"})
	cfg := inheritGraphCity(t, map[string]string{drainedInputFormula: drainedInputFormulaBody})
	deps, stdout, stderr := inheritStampDeps(cfg, store)

	// Launch on the source bead, which stays open for the whole run.
	if code := doSling(inheritOnFormulaOpts(source.ID, drainedInputFormula), deps, nil, stdout, stderr); code != 0 {
		t.Fatalf("launch doSling = %d; stderr: %s", code, stderr.String())
	}
	root := inheritOneBead(t, store, map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow, beadmeta.FormulaNameMetadataKey: drainedInputFormula})

	// The fixture pins the fact the fix relies on: on the real launch path the
	// root carries the launch convoy in gc.var.convoy_id, equal to its initial
	// input convoy. If this fails the fixture is wrong, not the fix.
	launchConvoyID := root.Metadata[launchVarMetadata]
	if launchConvoyID == "" || launchConvoyID != root.Metadata[beadmeta.InputConvoyIDMetadataKey] {
		t.Fatalf("launched root has %s=%q and %s=%q; want both set and equal",
			launchVarMetadata, launchConvoyID, beadmeta.InputConvoyIDMetadataKey, root.Metadata[beadmeta.InputConvoyIDMetadataKey])
	}

	// What the planning step does: a convoy tracking the planned lots, and the
	// root's input convoy pointed at it. The launch variable is not touched.
	classes := convoy.MemberClasses{Convoy: beadstest.Work(store)}
	impl := mustCreateInheritBead(t, store, beads.Bead{Title: "implementation convoy", Type: "convoy"})
	var lots []beads.Bead
	for _, title := range []string{"lot one", "lot two"} {
		lot := mustCreateInheritBead(t, store, beads.Bead{Title: title, Type: "task"})
		if err := convoy.TrackItemIn(classes, impl.ID, lot.ID); err != nil {
			t.Fatalf("tracking %s in %s: %v", lot.ID, impl.ID, err)
		}
		lots = append(lots, lot)
	}
	if err := store.SetMetadata(root.ID, beadmeta.InputConvoyIDMetadataKey, impl.ID); err != nil {
		t.Fatal(err)
	}
	plan := inheritRunStep(t, store, root.ID, "Plan the work")
	if err := store.SetMetadata(plan.ID, beadmeta.OutcomeMetadataKey, beadmeta.OutcomePass); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(plan.ID); err != nil {
		t.Fatal(err)
	}

	// The control dispatcher expands the drain over the repointed convoy.
	drain := inheritOneBead(t, store, map[string]string{beadmeta.KindMetadataKey: beadmeta.KindDrain, beadmeta.RootBeadIDMetadataKey: root.ID})
	if _, err := dispatch.ProcessControl(beadstest.Graph(store), drain, dispatch.ProcessOptions{
		Work:               beadstest.Work(store),
		FormulaSearchPaths: cfg.FormulaLayers.City,
	}); err != nil {
		t.Fatalf("ProcessControl(drain expand): %v", err)
	}
	drain, err := store.Get(drain.ID)
	if err != nil {
		t.Fatal(err)
	}
	if drain.Metadata[beadmeta.DrainStateMetadataKey] != beadmeta.DrainStateExpanded ||
		drain.Metadata[beadmeta.DrainParentConvoyIDMetadataKey] != impl.ID {
		t.Fatalf("drain state=%q parent=%q, want %s over %s",
			drain.Metadata[beadmeta.DrainStateMetadataKey], drain.Metadata[beadmeta.DrainParentConvoyIDMetadataKey],
			beadmeta.DrainStateExpanded, impl.ID)
	}

	// The drain's item workflows finish: every lot is closed.
	for _, lot := range lots {
		if err := store.Close(lot.ID); err != nil {
			t.Fatal(err)
		}
	}

	// The next claim sees the review step with the production verdict and
	// retirement seams over the store.
	review := inheritRunStep(t, store, root.ID, "Review the lots")
	routeTarget := review.Metadata[beadmeta.RoutedToMetadataKey]
	if routeTarget == "" {
		t.Fatalf("review step %s carries no %s; the claim fixture cannot serve it", review.ID, beadmeta.RoutedToMetadataKey)
	}
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, ids []string, prove workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputDone(ctx, beadstest.Work(store), candidate, ids, prove)
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			return skipDoneWorkflow(store, verdict.RootID)
		},
	}
	opts := hookClaimOptions{
		Assignee:           launchWorkerSeat,
		IdentityCandidates: []string{launchWorkerSeat},
		RouteTargets:       []string{routeTarget},
	}
	var hookStderr bytes.Buffer
	kept := retireDoneWorkflowCandidates([]beads.Bead{review}, opts, ops, "/work", &hookStderr)
	if len(kept) != 1 || kept[0].ID != review.ID {
		t.Fatalf("kept = %v, want the review step %s served (stderr=%q)", kept, review.ID, hookStderr.String())
	}
	if strings.Contains(hookStderr.String(), "skipped") {
		t.Errorf("stderr reports a retirement: %q", hookStderr.String())
	}
	for _, id := range []string{root.ID, review.ID, source.ID} {
		got, err := store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "closed" {
			t.Errorf("%s was closed (outcome=%q); the workflow is still running and its source work is open", id, got.Metadata[beadmeta.OutcomeMetadataKey])
		}
	}
}

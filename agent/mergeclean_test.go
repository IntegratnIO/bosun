package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/JamesAtIntegratnIO/bosun/gate"
	"github.com/JamesAtIntegratnIO/bosun/gateservice"
	"github.com/JamesAtIntegratnIO/bosun/gitprovider"
	"github.com/JamesAtIntegratnIO/bosun/llm"
)

const changedReport = "<!-- gitops-gate -->\n### Resources\n\n**Changed (1)**\n"

// mergeHarness is a held promotion on a green gate whose render changed, with
// merging switched on and a model that reads it as routine: the one shape that
// merges. Each test below takes one condition away.
func mergeHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.triage.Explain = true
	h.triage.MergeClean = true
	h.triage.Gate = fakeGate{&gateservice.Outcome{
		State:   gitprovider.CheckSuccess,
		Report:  changedReport,
		Verdict: &gate.Summary{NotCovered: []string{"gateway-api-crds-vcluster matches no cluster"}},
	}}
	h.model.Verdict = &llm.Verdict{
		Classification: llm.ClassNoAction,
		Summary:        "bumps its own image tag",
		Reasoning:      "One container image moved. Nothing else changed.",
	}
	return h
}

func runHeld(t *testing.T, h *harness, policy MergePolicy) {
	t.Helper()
	if err := h.triage.Run(context.Background(), Promotion{
		PRNumber: 42, Branch: "kargo/metallb", Files: []string{valuesPath}, AutoMerge: policy,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestACleanHeldPromotionIsMergedAtTheHeadItRead(t *testing.T) {
	h := mergeHarness(t)
	runHeld(t, h, MergeMinor)

	if len(h.git.Merges) != 1 {
		t.Fatalf("a clean read of a green gate should merge, merged %d", len(h.git.Merges))
	}
	m := h.git.Merges[0]
	if m.Number != 42 || m.HeadSHA != "c0ffee" || m.Method != "squash" {
		t.Errorf("merge must be pinned to the head that was read, got %+v", m)
	}
	if len(h.git.Posted) != 1 || !strings.Contains(h.git.Posted[0], "merged this") {
		t.Errorf("the explanation must say the agent merged it, got %v", h.git.Posted)
	}
	final := h.git.Statuses[len(h.git.Statuses)-1]
	if !strings.Contains(final.Description, "merged") {
		t.Errorf("the status should say it merged, got %q", final.Description)
	}
}

func TestNothingMergesUnlessTheOperatorTurnedItOn(t *testing.T) {
	h := mergeHarness(t)
	h.triage.MergeClean = false
	runHeld(t, h, MergeAlways)
	if len(h.git.Merges) != 0 {
		t.Fatalf("merging is off by default, merged %+v", h.git.Merges)
	}
	if len(h.git.Posted) != 1 || strings.Contains(h.git.Posted[0], "merged this") {
		t.Errorf("the explanation is unchanged when merging is off, got %v", h.git.Posted)
	}
}

func TestANeverPolicyIsNeverMerged(t *testing.T) {
	for _, policy := range []MergePolicy{MergeNever, ""} {
		h := mergeHarness(t)
		runHeld(t, h, policy)
		if len(h.git.Merges) != 0 {
			t.Errorf("policy %q must wait for a human, merged %+v", policy, h.git.Merges)
		}
	}
}

func TestAFlaggedGreenGateIsNotMerged(t *testing.T) {
	h := mergeHarness(t)
	h.model.Verdict = &llm.Verdict{
		Classification:   llm.ClassEscalate,
		Summary:          "crosses two major versions",
		EscalationReason: "a two-major-version jump",
	}
	runHeld(t, h, MergeAlways)
	if len(h.git.Merges) != 0 {
		t.Fatalf("a read that asked for a human must not merge, merged %+v", h.git.Merges)
	}
}

// An unchanged render is also what a target the gate does not render looks
// like, so it is no evidence that anything was read.
func TestAnUnchangedRenderIsNotMerged(t *testing.T) {
	h := mergeHarness(t)
	h.triage.Gate = fakeGate{&gateservice.Outcome{
		State:   gitprovider.CheckSuccess,
		Report:  "<!-- gitops-gate -->\n" + gate.NothingChanged + ".\n",
		Verdict: &gate.Summary{},
	}}
	runHeld(t, h, MergeAlways)
	if len(h.git.Merges) != 0 {
		t.Fatalf("an unchanged render must not merge, merged %+v", h.git.Merges)
	}
}

func TestABumpTheChartDiffCouldNotCoverIsNotMerged(t *testing.T) {
	h := mergeHarness(t)
	h.triage.Gate = fakeGate{&gateservice.Outcome{
		State:  gitprovider.CheckSuccess,
		Report: changedReport,
		Verdict: &gate.Summary{NotCovered: []string{
			"loki: could not pull 22.0.1, so loki's resource changes are NOT covered"}},
	}}
	runHeld(t, h, MergeAlways)
	if len(h.git.Merges) != 0 {
		t.Fatalf("an uncovered bump must not merge, merged %+v", h.git.Merges)
	}
}

func TestAModelOutageIsNotACleanRead(t *testing.T) {
	h := mergeHarness(t)
	h.model.Err = errors.New("connection refused")
	runHeld(t, h, MergeAlways)
	if len(h.git.Merges) != 0 {
		t.Fatalf("no read is not a clean read, merged %+v", h.git.Merges)
	}
}

// The host refusing (a head that moved, a ruleset) leaves the pull request
// where it would have been without this: open, for a human.
func TestARefusedMergeIsNotAFailedTriage(t *testing.T) {
	h := mergeHarness(t)
	h.git.MergeErr = errors.New("409 Head branch was modified")
	runHeld(t, h, MergeMinor)
	final := h.git.Statuses[len(h.git.Statuses)-1]
	if final.State != gitprovider.StateSuccess || !strings.Contains(final.Description, "refused") {
		t.Errorf("a refused merge should be said, not failed: %s %q", final.State, final.Description)
	}
}

// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"testing"
	"time"
)

// releasingGraph records whether ReleaseEdges was called.
type releasingGraph struct {
	classifyGraph
	released bool
}

func (g *releasingGraph) ReleaseEdges() { g.released = true }

// TestPlan_FinishedStepsAreCollectable checks that the plan doesn't keep
// finished steps alive: neither through the scheduling-only target table
// nor through the waits of a completed target, where a step that waits for
// more than one input used to stay after its first input was done.
func TestPlan_FinishedStepsAreCollectable(t *testing.T) {
	ctx := t.Context()
	// Target 0 means no target.
	const (
		tA Target = iota + 1
		tB
		tC
	)
	g := &releasingGraph{paths: map[Target]string{
		tA: "out/Default/a",
		tB: "out/Default/b",
		tC: "out/Default/c",
	}}
	sched := newScheduler(ctx, schedulerOption{
		NumTargets: 4,
		Path:       NewPath(t.TempDir(), "out/Default"),
	})

	newStep := func(id int, out Target, edge *Edge, nwaits int) *Step {
		s := NewStepForTest(id, fakeStepDef{actionName: "stamp"})
		s.outputs = []Target{out}
		s.nwaits = nwaits
		sched.plan.targets[out].step = s
		sched.plan.targets[out].edge = edge
		return s
	}
	a := newStep(1, tA, &Edge{Outputs: []Target{tA}}, 0)
	b := newStep(2, tB, &Edge{Inputs: []Target{tA}, Outputs: []Target{tB}}, 1)
	// c waits for both a and b.
	c := newStep(3, tC, &Edge{Inputs: []Target{tA, tB}, Outputs: []Target{tC}}, 2)
	sched.plan.targets[tA].waits = []*Step{b, c}
	sched.plan.targets[tB].waits = []*Step{c}
	sched.addStep(ctx, a, g, tA)
	sched.addStep(ctx, b, g, tB)
	sched.addStep(ctx, c, g, tC)
	if err := sched.finish(ctx, time.Now(), g); err != nil {
		t.Fatalf("sched.finish()=%v; want nil", err)
	}
	if !g.released {
		t.Errorf("finish didn't call graph.ReleaseEdges")
	}
	p := sched.plan

	// Run the steps in order. Each completion makes the next step ready.
	for i, want := range []int{1, 2, 3} {
		s, ok := <-p.q
		if !ok {
			t.Fatalf("step #%d: q closed; want step %d", i, want)
		}
		if s.idnum != want {
			t.Fatalf("step #%d: got step %d; want %d", i, s.idnum, want)
		}
		p.completeStep(ctx, s)
	}
	if _, ok := <-p.q; ok {
		t.Fatalf("q is not closed after all steps completed")
	}
	if p.targets != nil {
		t.Errorf("p.targets is not released after finish")
	}
	for out, ws := range p.waits {
		if len(ws) > 0 {
			t.Errorf("p.waits[%d]=%d steps; want none after all steps completed", out, len(ws))
		}
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// twoStageSet creates a StageSet of stage-a (ea-a) and stage-b (ea-b).
func twoStageSet(t *testing.T, ns, name string, mutate func(*stagesv1.StageSet)) *stagesv1.StageSet {
	t.Helper()
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: name,
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: time.Minute},
			Stages: []stagesv1.Stage{
				{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}},
				{Name: "stage-b", SourceRef: stagesv1.SourceReference{Name: "ea-b"}},
			},
		},
	}
	if mutate != nil {
		mutate(ss)
	}
	return ss
}

func wantInventory(t *testing.T, ns, ssName, stage string, want int) {
	t.Helper()
	if got := inventoryEntryCount(t, testClient(t), ns, ssName, stage); got != want {
		t.Fatalf("stage %s inventory holds %d entries, want %d", stage, got, want)
	}
}

// An object stage-a drops in a pass that fails at a later stage stays in
// stage-a's inventory, so the next pass that reaches the cross-stage prune
// deletes it instead of orphaning it.
func TestReconcile_LaterStageFailure_KeepsDroppedObjectForPrune(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"b.yaml": configMapManifest(ns, "cm-b"),
	})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	ss := twoStageSet(t, ns, "later-fail", nil)
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileOnce(t, c, ss)
	wantInventory(t, ns, ss.Name, "stage-a", 2)

	repointArtifact(t, c, ns, "ea-a", map[string]string{"a.yaml": configMapManifest(ns, "cm-a")})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)
	if got := readyReason(getStageSet(t, c, ns, ss.Name)); got != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", got, ReasonStageFailed)
	}
	if !cmExists(t, c, ns, "cm-b") {
		t.Fatal("cm-b must stay live while the pass stops before the prune")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 2)

	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	reconcileOnce(t, c, ss)
	if cmExists(t, c, ns, "cm-b") {
		t.Fatal("the completed pass must prune cm-b")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 1)
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/stageinv"
)

// storedNames lists the object names a stage's StageInventory records, read
// with the uncached test client.
func storedNames(t *testing.T, c client.Client, ss *stagesv1.StageSet, stage string) map[string]bool {
	t.Helper()
	refs, err := (&stageinv.Recorder{Client: c}).Stored(context.Background(), ss.Name, ss.Namespace, stage)
	if err != nil {
		t.Fatalf("read inventory of %s: %v", stage, err)
	}
	out := make(map[string]bool, len(refs))
	for _, ref := range refs {
		out[ref.Name] = true
	}
	return out
}

// rollbackPruneStageSet is the two-stage rollbackOnFailure StageSet the
// rollback prune tests drive: stage-a over ea-a, stage-b over ea-b.
func rollbackPruneStageSet(t *testing.T, c client.Client, ns, name string, mutate func(*stagesv1.StageSet)) *stagesv1.StageSet {
	t.Helper()
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: name,
		Spec: stagesv1.StageSetSpec{
			Interval:          metav1.Duration{Duration: time.Minute},
			RollbackOnFailure: true,
			Stages: []stagesv1.Stage{
				{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}},
				{Name: "stage-b", SourceRef: stagesv1.SourceReference{Name: "ea-b"}},
			},
		},
	}
	if mutate != nil {
		mutate(ss)
	}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	return ss
}

// An object the failed revision added to a stage that applied and wrote ahead
// is deleted by the rollback and leaves the stage inventory with it, so it is
// neither orphaned live nor left out of every inventory.
func TestReconcile_RollbackOnFailure_PrunesObjectsTheFailedRevisionAdded(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "shared", "v1")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	ss := rollbackPruneStageSet(t, c, ns, "rb-prune", nil)
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"cm.yaml":  cmValManifest(ns, "shared", "v2"),
		"new.yaml": configMapManifest(ns, "cm-new"),
	})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)

	if r := readyReason(getStageSet(t, c, ns, "rb-prune")); r != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", r, ReasonStageFailed)
	}
	if v := cmDataKey(t, c, ns, "shared"); v != "v1" {
		t.Fatalf("shared = %q, want v1", v)
	}
	if cmExists(t, c, ns, "cm-new") {
		t.Fatal("the object the failed revision added must be deleted by the rollback")
	}
	inv := storedNames(t, c, ss, "stage-a")
	if !inv["shared"] || inv["cm-new"] {
		t.Fatalf("stage-a inventory = %v, want shared without cm-new", inv)
	}
}

// A prune: false stage keeps what the failed revision added, exactly as the
// forward pass keeps what such a stage stops rendering.
func TestReconcile_RollbackOnFailure_PruneFalseKeepsAddedObjects(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "shared", "v1")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	off := false
	ss := rollbackPruneStageSet(t, c, ns, "rb-noprune", func(ss *stagesv1.StageSet) { ss.Spec.Stages[0].Prune = &off })
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"cm.yaml":  cmValManifest(ns, "shared", "v2"),
		"new.yaml": configMapManifest(ns, "cm-new"),
	})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)

	if !cmExists(t, c, ns, "cm-new") {
		t.Fatal("a prune: false stage must keep the object the failed revision added")
	}
	if inv := storedNames(t, c, ss, "stage-a"); !inv["shared"] || inv["cm-new"] {
		t.Fatalf("stage-a inventory = %v, want the restored refs only", inv)
	}
}

// An object the failed revision moved from stage-b to stage-a stays live: the
// restored stage-b claims it again.
func TestReconcile_RollbackOnFailure_KeepsObjectMovedBetweenStages(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "shared", "v1")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{
		"cm.yaml":    configMapManifest(ns, "obj-b"),
		"moved.yaml": configMapManifest(ns, "moved"),
	})
	ss := rollbackPruneStageSet(t, c, ns, "rb-moved", nil)
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"cm.yaml":    cmValManifest(ns, "shared", "v2"),
		"moved.yaml": configMapManifest(ns, "moved"),
	})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)

	var moved corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "moved"}, &moved); err != nil {
		t.Fatalf("the moved object must stay live: %v", err)
	}
	if got := moved.Labels[stagesv1.StageLabel]; got != "stage-b" {
		t.Errorf("moved %s = %q, want stage-b", stagesv1.StageLabel, got)
	}
	if inv := storedNames(t, c, ss, "stage-b"); !inv["moved"] {
		t.Fatalf("stage-b inventory = %v, want moved", inv)
	}
	if inv := storedNames(t, c, ss, "stage-a"); inv["moved"] {
		t.Fatalf("stage-a inventory = %v, want moved released to stage-b", inv)
	}
}

// A rollback that stops on a later stage leaves an earlier stage's added
// object recorded, so the next pass can still prune it.
func TestReconcile_RollbackOnFailure_InterruptedRollbackKeepsTracking(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	subst := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "vars"},
		Data:       map[string]string{"val": "one"},
	}
	if err := c.Create(context.Background(), subst); err != nil {
		t.Fatalf("create vars: %v", err)
	}
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "shared", "v1")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": cmValManifest(ns, "obj-b", "${val}")})
	ss := rollbackPruneStageSet(t, c, ns, "rb-interrupted", func(ss *stagesv1.StageSet) {
		ss.Spec.Stages[1].PostBuild = &stagesv1.PostBuild{SubstituteFrom: []stagesv1.SubstituteReference{{Kind: "ConfigMap", Name: "vars"}}}
	})
	reconcileOnce(t, c, ss)

	// The substitution input changes, so stage-b's last-good revision can no
	// longer be reproduced faithfully and its restore fails terminally.
	subst.Data["val"] = "two"
	if err := c.Update(context.Background(), subst); err != nil {
		t.Fatalf("update vars: %v", err)
	}
	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"cm.yaml":  cmValManifest(ns, "shared", "v2"),
		"new.yaml": configMapManifest(ns, "cm-new"),
	})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)

	if r := readyReason(getStageSet(t, c, ns, "rb-interrupted")); r != ReasonPreviousRevisionUnavailable {
		t.Fatalf("Ready reason = %q, want %q", r, ReasonPreviousRevisionUnavailable)
	}
	if !cmExists(t, c, ns, "cm-new") {
		t.Fatal("an interrupted rollback must not delete before every stage is restored")
	}
	if inv := storedNames(t, c, ss, "stage-a"); !inv["cm-new"] {
		t.Fatalf("stage-a inventory = %v, want cm-new still tracked", inv)
	}
}

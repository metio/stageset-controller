// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/inventory"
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

func deleteAndTeardown(t *testing.T, c client.Client, ss *stagesv1.StageSet) {
	t.Helper()
	if err := c.Delete(context.Background(), getStageSet(t, c, ss.Namespace, ss.Name)); err != nil {
		t.Fatalf("delete StageSet: %v", err)
	}
	reconcileOnce(t, c, ss)
}

// A pass that parks on a still-progressing later stage keeps the object
// stage-a dropped recorded, so deleting the StageSet tears it down.
func TestReconcile_ProgressHold_KeepsDroppedObjectUntilTeardown(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"b.yaml": configMapManifest(ns, "cm-b"),
	})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	ss := twoStageSet(t, ns, "progress-hold", func(ss *stagesv1.StageSet) {
		ss.Spec.Timeout = &metav1.Duration{Duration: time.Second}
	})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{"a.yaml": configMapManifest(ns, "cm-a")})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"dep.yaml": neverReadyManifest(ns, "server")})
	reconcileOnce(t, c, ss)
	if got := readyReason(getStageSet(t, c, ns, ss.Name)); got != ReasonStageProgressing {
		t.Fatalf("Ready reason = %q, want %q", got, ReasonStageProgressing)
	}
	if !cmExists(t, c, ns, "cm-b") {
		t.Fatal("cm-b must stay live while the pass holds before the prune")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 2)

	deleteAndTeardown(t, c, ss)
	if cmExists(t, c, ns, "cm-b") {
		t.Fatal("deleting the StageSet must tear down cm-b")
	}
}

// A whole-run rollback keeps the failed render's objects recorded next to the
// restored ones, so an object only the failed render applied is not orphaned.
func TestReconcile_RollbackOnFailure_KeepsFailedRenderObjects(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"b.yaml": configMapManifest(ns, "cm-b"),
	})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	ss := twoStageSet(t, ns, "rollback-union", func(ss *stagesv1.StageSet) {
		ss.Spec.RollbackOnFailure = true
	})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"c.yaml": configMapManifest(ns, "cm-c"),
	})
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_ = reconcileWith(t, c, ss, nil)
	if got := readyReason(getStageSet(t, c, ns, ss.Name)); got != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", got, ReasonStageFailed)
	}
	if !cmExists(t, c, ns, "cm-b") || !cmExists(t, c, ns, "cm-c") {
		t.Fatal("the rollback restores cm-b and leaves the failed render's cm-c live")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 3)

	deleteAndTeardown(t, c, ss)
	if cmExists(t, c, ns, "cm-c") {
		t.Fatal("deleting the StageSet must tear down cm-c")
	}
}

// An analysis rollback keeps the failed revision's objects recorded next to
// the restored snapshot.
func TestReconcile_AnalysisRollback_KeepsFailedRenderObjects(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "rbk", "v1")})
	an := analysisCheck("0.01")
	an.OnFailure = "Rollback"
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: "analysis-union",
		Spec: stagesv1.StageSetSpec{
			Interval:          metav1.Duration{Duration: time.Minute},
			RollbackOnFailure: true,
			Stages: []stagesv1.Stage{
				{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}, Promotion: &stagesv1.StagePromotion{Analysis: an}},
			},
		},
	}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	start := tm("2026-01-01T00:00:00Z").Time
	reconcileWithQuerier(t, c, ss, start, &fakeQuerier{value: 0.005})

	repointArtifact(t, c, ns, "ea-a", map[string]string{
		"cm.yaml":    cmValManifest(ns, "rbk", "v2"),
		"extra.yaml": configMapManifest(ns, "extra"),
	})
	reconcileWithQuerier(t, c, getStageSet(t, c, ns, ss.Name), start.Add(time.Minute), &fakeQuerier{value: 0.5})
	if v := cmDataKey(t, c, ns, "rbk"); v != "v1" {
		t.Fatalf("analysis rollback should revert rbk to v1, got %q", v)
	}
	if !cmExists(t, c, ns, "extra") {
		t.Fatal("the failed revision's object stays live after the revert")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 2)

	deleteAndTeardown(t, c, ss)
	if cmExists(t, c, ns, "extra") {
		t.Fatal("deleting the StageSet must tear down the failed revision's object")
	}
}

// A prune whose Delete fails keeps the union recorded, so the retry prunes
// the dropped object and narrows the inventory.
func TestReconcile_PruneDeleteError_KeepsUnionForRetry(t *testing.T) {
	base, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatalf("NewWithWatch: %v", err)
	}
	ns := newNamespace(t, base)
	servedArtifact(t, base, ns, "ea-a", "", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"b.yaml": configMapManifest(ns, "cm-b"),
	})
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: "prune-retry",
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: time.Minute},
			Stages:   []stagesv1.Stage{{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}}},
		},
	}
	if err := base.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileOnce(t, base, ss)

	failDelete := true
	c := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if failDelete && obj.GetName() == "cm-b" {
				failDelete = false
				return apierrors.NewServiceUnavailable("injected delete failure")
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	repointArtifact(t, base, ns, "ea-a", map[string]string{"a.yaml": configMapManifest(ns, "cm-a")})
	if err := reconcileWith(t, c, ss, nil); err == nil {
		t.Fatal("the pass whose prune Delete fails must return the error")
	}
	if failDelete {
		t.Fatal("the prune never tried to delete cm-b")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 2)

	reconcileOnce(t, base, ss)
	if cmExists(t, base, ns, "cm-b") {
		t.Fatal("the retry must prune cm-b")
	}
	wantInventory(t, ns, ss.Name, "stage-a", 1)
}

// An object a prune:false stage records survives deletion of the StageSet,
// even when a pass that moved it there stopped before the prune and the
// source stage still records it.
func TestReconcileDelete_SkipsObjectRecordedByPruneDisabledStage(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{
		"a.yaml": configMapManifest(ns, "cm-a"),
		"x.yaml": configMapManifest(ns, "cm-x"),
	})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"b.yaml": configMapManifest(ns, "cm-b")})
	servedArtifact(t, c, ns, "ea-c", "", map[string]string{"c.yaml": configMapManifest(ns, "cm-c")})
	keep := false
	ss := twoStageSet(t, ns, "keep-moved", func(ss *stagesv1.StageSet) {
		ss.Spec.Stages[1].Prune = &keep
	})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileOnce(t, c, ss)

	repointArtifact(t, c, ns, "ea-a", map[string]string{"a.yaml": configMapManifest(ns, "cm-a")})
	repointArtifact(t, c, ns, "ea-b", map[string]string{
		"b.yaml": configMapManifest(ns, "cm-b"),
		"x.yaml": configMapManifest(ns, "cm-x"),
	})
	repointArtifact(t, c, ns, "ea-c", map[string]string{"c.yaml": cmValManifest(ns, "Bad_Name", "x")})
	cur := getStageSet(t, c, ns, ss.Name)
	cur.Spec.Stages = append(cur.Spec.Stages, stagesv1.Stage{Name: "stage-c", SourceRef: stagesv1.SourceReference{Name: "ea-c"}})
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatalf("add stage-c: %v", err)
	}
	_ = reconcileWith(t, c, ss, nil)
	if got := readyReason(getStageSet(t, c, ns, ss.Name)); got != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", got, ReasonStageFailed)
	}

	deleteAndTeardown(t, c, ss)
	if cmExists(t, c, ns, "cm-a") {
		t.Fatal("cm-a of the pruning stage must be torn down")
	}
	if !cmExists(t, c, ns, "cm-x") || !cmExists(t, c, ns, "cm-b") {
		t.Fatal("objects the prune:false stage records must survive teardown")
	}
}

func TestSameRefIDs(t *testing.T) {
	a := inventory.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: "ns", Name: "a"}
	aOther := a
	aOther.Version = "v2"
	b := inventory.ObjectRef{Version: "v1", Kind: "ConfigMap", Namespace: "ns", Name: "b"}
	for _, tc := range []struct {
		name string
		x, y []inventory.ObjectRef
		want bool
	}{
		{"both empty", nil, nil, true},
		{"order ignored", []inventory.ObjectRef{a, b}, []inventory.ObjectRef{b, a}, true},
		{"duplicates ignored", []inventory.ObjectRef{a, a, b}, []inventory.ObjectRef{b, a}, true},
		{"version ignored", []inventory.ObjectRef{aOther}, []inventory.ObjectRef{a}, true},
		{"superset differs", []inventory.ObjectRef{a}, []inventory.ObjectRef{a, b}, false},
		{"subset differs", []inventory.ObjectRef{a, b}, []inventory.ObjectRef{a}, false},
		{"disjoint", []inventory.ObjectRef{a}, []inventory.ObjectRef{b}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameRefIDs(tc.x, tc.y); got != tc.want {
				t.Errorf("sameRefIDs = %v, want %v", got, tc.want)
			}
		})
	}
}

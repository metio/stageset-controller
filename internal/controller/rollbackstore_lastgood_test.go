// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/kustomize"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/artifact"
)

// keyPatch changes a ConfigMap's rendered value without touching the artifact,
// so two renders that differ share one artifact digest.
func keyPatch(ns, name, val string) []kustomize.Patch {
	return []kustomize.Patch{{
		Patch: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: " + ns + "\ndata:\n  key: " + val + "\n",
	}}
}

func storeReconciler(c client.Client, store RollbackStore, rec *capturingRecorder) *StageSetReconciler {
	return &StageSetReconciler{
		Client:        c,
		RESTMapper:    c.RESTMapper(),
		Recorder:      rec,
		Fetcher:       &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
		RollbackStore: store,
	}
}

func lastGoodStageSet(ns, name string, stages ...stagesv1.Stage) *stagesv1.StageSet {
	return &stagesv1.StageSet{
		Namespace: ns, Name: name,
		Spec: stagesv1.StageSetSpec{
			Interval:          metav1.Duration{Duration: time.Minute},
			RollbackOnFailure: true,
			Stages:            stages,
		},
	}
}

// applyGoodRun creates the StageSet and drives the run that establishes the
// last-good snapshot.
func applyGoodRun(t *testing.T, c client.Client, r *StageSetReconciler, ss *stagesv1.StageSet, cm string) *stagesv1.StageSet {
	t.Helper()
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	if _, err := driveReconcile(r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)}); err != nil {
		t.Fatalf("good run: %v", err)
	}
	got := getStageSet(t, c, ss.Namespace, ss.Name)
	if reason := readyReason(got); reason != ReasonReady {
		t.Fatalf("good run Ready reason = %q, want %q", reason, ReasonReady)
	}
	if v := cmDataKey(t, c, ss.Namespace, cm); v != "good" {
		t.Fatalf("good run should apply %s=good, got %q", cm, v)
	}
	return got
}

// assertStoredKey checks the stored render the last-applied snapshot names for
// a stage.
func assertStoredKey(t *testing.T, store *fakeRollbackStore, ss *stagesv1.StageSet, stage, want string) {
	t.Helper()
	for _, ref := range ss.Status.LastAppliedSnapshot {
		if ref.Stage != stage {
			continue
		}
		data, ok := store.data[rollbackKey(ss, stage, ref.Digest)]
		if !ok {
			t.Fatalf("no stored render for stage %q at %s", stage, ref.Digest)
		}
		objects, err := decodeObjects(data)
		if err != nil {
			t.Fatalf("decode stored render: %v", err)
		}
		if len(objects) != 1 {
			t.Fatalf("stored render holds %d objects, want 1", len(objects))
		}
		if got, _, _ := unstructured.NestedString(objects[0].Object, "data", "key"); got != want {
			t.Errorf("stored render of stage %q has key=%q, want %q", stage, got, want)
		}
		return
	}
	t.Fatalf("stage %q is not in lastAppliedSnapshot", stage)
}

// A run that fails verification with an unchanged artifact digest leaves the
// last-good render in the store, and rollback restores it.
func TestReconcile_RollbackStore_VerifyFailureKeepsLastGoodRender(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": cmValManifest(ns, "cfg", "base")})
	store := newFakeStore()
	r := storeReconciler(c, store, &capturingRecorder{})

	ss := applyGoodRun(t, c, r, lastGoodStageSet(ns, "lastgood-verify", stagesv1.Stage{
		Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea"}, Patches: keyPatch(ns, "cfg", "good"),
	}), "cfg")

	ss.Spec.Stages[0].Patches = keyPatch(ns, "cfg", "bad")
	ss.Spec.Stages[0].ReadyChecks = &stagesv1.ReadyChecks{Exprs: []stagesv1.CustomHealthCheck{{
		APIVersion: "v1", Kind: "ConfigMap", Current: "false", Failed: "kind == 'ConfigMap'",
	}}}
	if err := c.Update(context.Background(), ss); err != nil {
		t.Fatalf("update StageSet: %v", err)
	}
	_, _ = driveReconcile(r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})

	got := getStageSet(t, c, ns, ss.Name)
	if reason := readyReason(got); reason != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", reason, ReasonStageFailed)
	}
	if v := cmDataKey(t, c, ns, "cfg"); v != "good" {
		t.Errorf("rollback should restore the last-good render, got key=%q", v)
	}
	assertStoredKey(t, store, got, "stage-a", "good")
}

// A failure in a later stage leaves the renders of the stages that applied
// before it out of the store.
func TestReconcile_RollbackStore_LaterStageFailureKeepsEarlierLastGoodRender(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "cfg", "base")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
	store := newFakeStore()
	r := storeReconciler(c, store, &capturingRecorder{})

	ss := applyGoodRun(
		t, c, r, lastGoodStageSet(
			ns, "lastgood-later",
			stagesv1.Stage{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}, Patches: keyPatch(ns, "cfg", "good")},
			stagesv1.Stage{Name: "stage-b", SourceRef: stagesv1.SourceReference{Name: "ea-b"}},
		), "cfg",
	)

	ss.Spec.Stages[0].Patches = keyPatch(ns, "cfg", "bad")
	if err := c.Update(context.Background(), ss); err != nil {
		t.Fatalf("update StageSet: %v", err)
	}
	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
	_, _ = driveReconcile(r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)})

	got := getStageSet(t, c, ns, ss.Name)
	if reason := readyReason(got); reason != ReasonStageFailed {
		t.Fatalf("Ready reason = %q, want %q", reason, ReasonStageFailed)
	}
	if v := cmDataKey(t, c, ns, "cfg"); v != "good" {
		t.Errorf("rollback should restore the earlier stage's last-good render, got key=%q", v)
	}
	assertStoredKey(t, store, got, "stage-a", "good")
}

// A promotion gate's onFailure=Rollback restores the last-good render when the
// refused revision carries the same artifact digest.
func TestReconcile_RollbackStore_GateRollbackRestoresLastGoodRender(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	files := map[string]string{"cm.yaml": cmValManifest(ns, "cfg", "base")}
	servedArtifact(t, c, ns, "ea", "", files)
	store := newFakeStore()
	rec := &capturingRecorder{}
	r := storeReconciler(c, store, rec)

	ss := applyGoodRun(t, c, r, lastGoodStageSet(ns, "lastgood-gate", stagesv1.Stage{
		Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea"}, Patches: keyPatch(ns, "cfg", "good"),
		Promotion: &stagesv1.StagePromotion{RestartGate: &stagesv1.RestartGate{
			OnFailure: "Rollback",
			Checks: []stagesv1.RestartCheck{{
				Name:        "api",
				Selector:    metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
				MaxRestarts: 0,
			}},
		}},
	}), "cfg")

	// A promoted revision is not gated again, so the same content is published
	// under a new revision: the gate evaluates, the digest stays.
	repointArtifact(t, c, ns, "ea", files)
	breachingPod(t, c, ns, "api-crashy", 3)
	ss.Spec.Stages[0].Patches = keyPatch(ns, "cfg", "bad")
	if err := c.Update(context.Background(), ss); err != nil {
		t.Fatalf("update StageSet: %v", err)
	}
	if _, err := driveReconcile(r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)}); err != nil {
		t.Fatalf("gated run: %v", err)
	}

	if n := rec.countEvents(ReasonPromotionBlocked, "rolled back to revision"); n != 1 {
		t.Fatalf("the gate should roll the stage back exactly once, got %d events", n)
	}
	if v := cmDataKey(t, c, ns, "cfg"); v != "good" {
		t.Errorf("the gate's rollback should restore the last-good render, got key=%q", v)
	}
	assertStoredKey(t, store, getStageSet(t, c, ns, ss.Name), "stage-a", "good")
}

// A run held at a promotion gate has applied its objects but not succeeded, so
// it writes nothing to the store.
func TestReconcile_RollbackStore_HeldRunStoresNothing(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": cmValManifest(ns, "cfg", "v1")})
	store := newFakeStore()
	r := storeReconciler(c, store, &capturingRecorder{})

	ss := lastGoodStageSet(ns, "lastgood-held", stagesv1.Stage{
		Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea"},
		Promotion: &stagesv1.StagePromotion{RequireManualPromotion: true},
	})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	if _, err := driveReconcile(r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if v := cmDataKey(t, c, ns, "cfg"); v != "v1" {
		t.Fatalf("the held stage should have applied its objects, got key=%q", v)
	}
	if got := getStageSet(t, c, ns, ss.Name); len(got.Status.LastAppliedSnapshot) != 0 {
		t.Fatalf("a held run should record no snapshot, got %+v", got.Status.LastAppliedSnapshot)
	}
	if len(store.data) != 0 {
		t.Errorf("a held run should store no render, got %d", len(store.data))
	}
}

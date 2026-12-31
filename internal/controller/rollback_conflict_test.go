// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/apply"
	"github.com/metio/stageset-controller/internal/stageinv"
)

// rollbackVariants runs a test over both sources of a previous revision: the
// producer re-fetch and the rollback store.
func rollbackVariants(t *testing.T, run func(t *testing.T, store RollbackStore)) {
	t.Helper()
	t.Run("re-fetch", func(t *testing.T) { run(t, nil) })
	t.Run("store", func(t *testing.T) { run(t, newFakeStore()) })
}

// An object under a KeepExisting rule keeps its live state through a rollback,
// as it does through a forward apply.
func TestReconcile_RollbackOnFailure_KeepExistingSurvives(t *testing.T) {
	rollbackVariants(t, func(t *testing.T, store RollbackStore) {
		c := testClient(t)
		ns := newNamespace(t, c)
		servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": cmValManifest(ns, "cfg", "rendered")})
		servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
		ss := rollbackPruneStageSet(t, c, ns, "rb-keep", func(ss *stagesv1.StageSet) {
			ss.Spec.Stages[0].ConflictPolicy = &stagesv1.ConflictPolicy{Rules: []stagesv1.ConflictRule{{
				Target: stagesv1.ConflictTarget{Kind: "ConfigMap", Name: "cfg"}, Action: "KeepExisting",
			}}}
		})
		r := storeReconciler(c, store, &capturingRecorder{})
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)}
		if _, err := driveReconcile(r, req); err != nil {
			t.Fatalf("good run: %v", err)
		}

		var cm corev1.ConfigMap
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "cfg"}, &cm); err != nil {
			t.Fatalf("get cfg: %v", err)
		}
		cm.Data["key"] = "edited"
		if err := c.Update(context.Background(), &cm); err != nil {
			t.Fatalf("edit cfg: %v", err)
		}
		repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
		_, _ = driveReconcile(r, req)

		if reason := readyReason(getStageSet(t, c, ns, ss.Name)); reason != ReasonStageFailed {
			t.Fatalf("Ready reason = %q, want %q", reason, ReasonStageFailed)
		}
		if got := cmDataKey(t, c, ns, "cfg"); got != "edited" {
			t.Fatalf("rollback must leave a KeepExisting object alone, got key=%q", got)
		}
	})
}

// A Recreate rule gets a rollback past the same immutable-field conflict it got
// the failed revision past.
func TestReconcile_RollbackOnFailure_RecreatesImmutableObject(t *testing.T) {
	rollbackVariants(t, func(t *testing.T, store RollbackStore) {
		c := testClient(t)
		ns := newNamespace(t, c)
		servedArtifact(t, c, ns, "ea-a", "", map[string]string{"cm.yaml": immutableConfigMapManifest(ns, "cfg", "v1")})
		servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
		ss := rollbackPruneStageSet(t, c, ns, "rb-recreate", func(ss *stagesv1.StageSet) {
			ss.Spec.Stages[0].ConflictPolicy = &stagesv1.ConflictPolicy{
				Rules: []stagesv1.ConflictRule{recreateRule("ConfigMap", "", false)},
			}
		})
		r := storeReconciler(c, store, &capturingRecorder{})
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ss)}
		if _, err := driveReconcile(r, req); err != nil {
			t.Fatalf("good run: %v", err)
		}

		repointArtifact(t, c, ns, "ea-a", map[string]string{"cm.yaml": immutableConfigMapManifest(ns, "cfg", "v2")})
		repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
		_, _ = driveReconcile(r, req)

		if reason := readyReason(getStageSet(t, c, ns, ss.Name)); reason != ReasonStageFailed {
			t.Fatalf("Ready reason = %q, want %q", reason, ReasonStageFailed)
		}
		if got := cmDataKey(t, c, ns, "cfg"); got != "v1" {
			t.Fatalf("rollback should have recreated cfg at v1, got key=%q", got)
		}
	})
}

// storedRollback is a StageSet whose single stage has a last-good snapshot held
// by the rollback store, ready to be rolled back directly.
type storedRollback struct {
	r        *StageSetReconciler
	ss       *stagesv1.StageSet
	runtimes map[string]*stageRuntime
	recorder *stageinv.Recorder
}

// newStoredRollback stores objects as the snapshot of stage-a. A non-nil
// patchErr is what the target cluster answers every apply with.
func newStoredRollback(t *testing.T, c client.Client, ns string, patchErr error, policy *stagesv1.ConflictPolicy, objects ...*unstructured.Unstructured) storedRollback {
	t.Helper()
	ss := lastGoodStageSet(ns, "stored", stagesv1.Stage{
		Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea"}, ConflictPolicy: policy,
	})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	ref := stagesv1.StageArtifactRef{Stage: "stage-a", URL: "http://gone.invalid/x.tar.gz", Digest: "sha256:deadbeef", Revision: "r1"}
	ss.Status.LastAppliedSnapshot = []stagesv1.StageArtifactRef{ref}
	data, err := encodeObjects(objects)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	store := newFakeStore()
	store.data[rollbackKey(ss, ref.Stage, ref.Digest)] = data

	base, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatalf("NewWithWatch: %v", err)
	}
	target := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patchErr != nil {
				return patchErr
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	return storedRollback{
		r:  storeReconciler(c, store, &capturingRecorder{}),
		ss: ss,
		runtimes: map[string]*stageRuntime{"": {
			target: target, mapper: c.RESTMapper(),
			applier: apply.New(target, c.RESTMapper(), stagesv1.GroupVersion.Group),
		}},
		recorder: &stageinv.Recorder{Client: c},
	}
}

func (s storedRollback) attempt() (reason, msg string, err error) {
	return s.r.attemptRollback(context.Background(), s.ss, s.runtimes, s.r.Fetcher, s.recorder, rollbackScope{})
}

// An apiserver that is briefly unavailable during the re-apply is retried, not
// reported as a revision that cannot be restored.
func TestAttemptRollback_TransientApplyErrorBacksOff(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	s := newStoredRollback(t, c, ns, apierrors.NewServiceUnavailable("x"), nil, uConfigMap(ns, "restored"))

	reason, msg, err := s.attempt()
	if err == nil || reason != "" {
		t.Fatalf("a transient re-apply error must back off, got reason=%q msg=%q err=%v", reason, msg, err)
	}
	if !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("the returned error should unwrap to the apiserver error, got %v", err)
	}
}

// A re-apply the apiserver refuses for good stays terminal: the same objects get
// the same answer on every retry.
func TestAttemptRollback_TerminalApplyErrorIsUnavailable(t *testing.T) {
	for name, applyErr := range map[string]error{
		"forbidden": forbiddenErr(),
		"invalid":   apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "restored", nil),
	} {
		t.Run(name, func(t *testing.T) {
			c := testClient(t)
			ns := newNamespace(t, c)
			s := newStoredRollback(t, c, ns, applyErr, nil, uConfigMap(ns, "restored"))

			reason, _, err := s.attempt()
			if err != nil || reason != ReasonPreviousRevisionUnavailable {
				t.Fatalf("got reason=%q err=%v, want %q and no error", reason, err, ReasonPreviousRevisionUnavailable)
			}
		})
	}
}

func (s storedRollback) revertStage() (ok bool, why string, err error) {
	_, ok, why, err = s.r.rollbackStageToSnapshot(context.Background(), s.ss, &s.ss.Spec.Stages[0], 0,
		s.runtimes[""].applier, s.r.Fetcher, s.recorder, rollbackScope{})
	return ok, why, err
}

// A gate's rollback backs off on a transient re-apply error and holds, naming
// the obstacle, on one that retry cannot fix.
func TestRollbackStageToSnapshot_ClassifiesApplyError(t *testing.T) {
	c := testClient(t)

	ns := newNamespace(t, c)
	s := newStoredRollback(t, c, ns, apierrors.NewServiceUnavailable("x"), nil, uConfigMap(ns, "restored"))
	if ok, why, err := s.revertStage(); ok || !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("transient: got ok=%v why=%q err=%v, want the apiserver error", ok, why, err)
	}

	ns = newNamespace(t, c)
	s = newStoredRollback(t, c, ns, apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "restored", nil), nil, uConfigMap(ns, "restored"))
	ok, why, err := s.revertStage()
	if ok || err != nil || !strings.Contains(why, "re-applying the previous revision failed") {
		t.Fatalf("terminal: got ok=%v why=%q err=%v, want a hold naming the re-apply", ok, why, err)
	}
}

func uPVC(ns, name string, mode corev1.PersistentVolumeAccessMode, annotations map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"spec": map[string]any{
			"accessModes": []any{string(mode)},
			"resources":   map[string]any{"requests": map[string]any{"storage": "1Gi"}},
		},
	}}
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetAnnotations(annotations)
	return u
}

// A PVC the current policy would recreate without allowDataLoss makes both
// rollbacks refuse before anything is applied.
func TestRollback_RefusesPVCRecreateWithoutAllowDataLoss(t *testing.T) {
	c := testClient(t)
	policy := &stagesv1.ConflictPolicy{Rules: []stagesv1.ConflictRule{recreateRule("PersistentVolumeClaim", "", false)}}
	assertNotApplied := func(ns string) {
		t.Helper()
		err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "data"}, &corev1.PersistentVolumeClaim{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("a refused rollback must apply nothing, get PVC: %v", err)
		}
	}

	ns := newNamespace(t, c)
	s := newStoredRollback(t, c, ns, nil, policy, uPVC(ns, "data", corev1.ReadWriteOnce, nil))
	reason, msg, err := s.attempt()
	if err != nil || reason != ReasonPreviousRevisionUnavailable || !strings.Contains(msg, "conflict policy") {
		t.Fatalf("attemptRollback: got reason=%q msg=%q err=%v", reason, msg, err)
	}
	assertNotApplied(ns)

	ns = newNamespace(t, c)
	s = newStoredRollback(t, c, ns, nil, policy, uPVC(ns, "data", corev1.ReadWriteOnce, nil))
	ok, why, err := s.revertStage()
	if ok || err != nil || !strings.Contains(why, "conflict policy") {
		t.Fatalf("rollbackStageToSnapshot: got ok=%v why=%q err=%v", ok, why, err)
	}
	assertNotApplied(ns)
}

// A force token left in a stored snapshot is not an opt-in: the PVC falls to the
// stage's policy, and the live claim is not deleted.
func TestAttemptRollback_StaleForceTokenDoesNotRecreatePVC(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	live := uPVC(ns, "data", corev1.ReadOnlyMany, nil)
	if err := c.Create(context.Background(), live); err != nil {
		t.Fatalf("create PVC: %v", err)
	}
	s := newStoredRollback(t, c, ns, nil, nil,
		uPVC(ns, "data", corev1.ReadWriteOnce, map[string]string{"stages.metio.wtf/force": "0123456789abcdef"}))

	reason, msg, err := s.attempt()
	if err != nil || reason != ReasonPreviousRevisionUnavailable {
		t.Fatalf("got reason=%q msg=%q err=%v, want %q", reason, msg, err, ReasonPreviousRevisionUnavailable)
	}
	// envtest runs no controller that lifts the pvc-protection finalizer, so a
	// deleted claim would linger with a deletion timestamp.
	var got corev1.PersistentVolumeClaim
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "data"}, &got); err != nil {
		t.Fatalf("get PVC: %v", err)
	}
	if got.UID != live.GetUID() || got.DeletionTimestamp != nil {
		t.Fatalf("the live PVC must survive, got uid=%s (was %s) deletionTimestamp=%v", got.UID, live.GetUID(), got.DeletionTimestamp)
	}
}

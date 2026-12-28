// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

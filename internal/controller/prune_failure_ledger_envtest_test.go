// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/artifact"
)

// TestReconcile_PruneFailure_PersistsLedgers pins that a pass whose cross-stage
// prune fails persists what it completed before the prune: the migration
// ledger, the stage action ledger and a Ready=False condition naming the prune.
// Without that write the retry reads a status that has neither ledger nor the
// new version, and re-runs every destructive migration and action of the pass.
func TestReconcile_PruneFailure_PersistsLedgers(t *testing.T) {
	cfg := envtestConfig(t)
	scheme := testScheme(t)
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("NewWithWatch: %v", err)
	}
	ns := newNamespace(t, base)
	servedArtifact(t, base, ns, "ea", "", map[string]string{
		"keep.yaml":   configMapManifest(ns, "obj-keep"),
		"pruned.yaml": configMapManifest(ns, "obj-pruned"),
	})

	mkVictim := func(name string) {
		t.Helper()
		if err := base.Create(context.Background(), &corev1.ConfigMap{Namespace: ns, Name: name}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	mkVictim("migration-victim")
	mkVictim("action-victim")

	// The prune of obj-pruned is refused; every other delete (the migration's
	// and the action's) goes through.
	var failPrune bool
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if failPrune && obj.GetNamespace() == ns && obj.GetName() == "obj-pruned" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), nil)
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	deleteAction := func(name, target string) stagesv1.Action {
		return stagesv1.Action{
			Name: name,
			Delete: &stagesv1.DeleteAction{Target: fluxmeta.NamespacedObjectKindReference{
				APIVersion: "v1", Kind: "ConfigMap", Name: target, Namespace: ns,
			}},
		}
	}
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: "prune-ledger",
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: time.Minute},
			Version:  &stagesv1.VersionSource{Value: "1.0.0"},
			Migrations: []stagesv1.Migration{{
				Name:    "drop-legacy",
				To:      "2.0.0",
				Stage:   "stage-a",
				Actions: []stagesv1.Action{deleteAction("delete-legacy", "migration-victim")},
			}},
			Stages: []stagesv1.Stage{{
				Name:      "stage-a",
				SourceRef: stagesv1.SourceReference{Name: "ea"},
				Actions:   &stagesv1.StageActions{Post: []stagesv1.Action{deleteAction("drop-action-victim", "action-victim")}},
			}},
		},
	}
	if err := base.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	newReconciler := func() *StageSetReconciler {
		return &StageSetReconciler{
			Client:     cl,
			RESTMapper: base.RESTMapper(),
			Fetcher:    &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
		}
	}
	req := ctrl.Request{Namespace: ns, Name: "prune-ledger"}

	// Pass 1: baseline at 1.0.0. The post-action runs, no migration runs.
	if _, err := driveReconcile(newReconciler(), req); err != nil {
		t.Fatalf("baseline reconcile: %v", err)
	}
	if got := readyReason(getStageSet(t, base, ns, "prune-ledger")); got != ReasonReady {
		t.Fatalf("baseline Ready reason = %q, want %q", got, ReasonReady)
	}
	if !cmExists(t, base, ns, "obj-pruned") || !cmExists(t, base, ns, "migration-victim") {
		t.Fatal("baseline must apply obj-pruned and run no migration")
	}

	// A new revision drops obj-pruned (so the post-action runs again for it) and
	// a version bump arms the migration.
	mkVictim("action-victim")
	repointArtifact(t, base, ns, "ea", map[string]string{"keep.yaml": configMapManifest(ns, "obj-keep")})
	cur := getStageSet(t, base, ns, "prune-ledger")
	cur.Spec.Version = &stagesv1.VersionSource{Value: "2.0.0"}
	if err := base.Update(context.Background(), cur); err != nil {
		t.Fatalf("bump version: %v", err)
	}

	// Pass 2: the migration and the post-action run, then the prune is refused.
	failPrune = true
	if _, rerr := newReconciler().Reconcile(context.Background(), req); rerr == nil {
		t.Fatal("a failed prune must surface an error")
	}
	if cmExists(t, base, ns, "migration-victim") || cmExists(t, base, ns, "action-victim") {
		t.Fatal("the migration and the post-action should have run before the prune failed")
	}
	if !cmExists(t, base, ns, "obj-pruned") {
		t.Fatal("the injected failure should have kept obj-pruned")
	}

	mid := getStageSet(t, base, ns, "prune-ledger")
	if !slices.ContainsFunc(mid.Status.ExecutedMigrations, func(k string) bool { return strings.HasPrefix(k, "drop-legacy") }) {
		t.Fatalf("the completed migration must persist in status.executedMigrations across a failed prune, got %v", mid.Status.ExecutedMigrations)
	}
	sa := stageStatusFor(mid, "stage-a")
	if sa == nil || !slices.Contains(sa.ExecutedActions, "drop-action-victim") {
		t.Fatalf("stage-a's action ledger must persist across a failed prune, got %+v", sa)
	}
	ready := apimeta.FindStatusCondition(mid.Status.Conditions, ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != ReasonPruneFailed {
		t.Fatalf("Ready must be False/%s after a failed prune, got %+v", ReasonPruneFailed, ready)
	}
	if mid.Status.Version == "2.0.0" {
		t.Fatal("a failed prune must not advance status.version")
	}

	// The retry runs with the same failure injected: the persisted ledgers keep
	// the migration and the action from running a second time.
	mkVictim("migration-victim")
	mkVictim("action-victim")
	_, _ = newReconciler().Reconcile(context.Background(), req)
	if !cmExists(t, base, ns, "migration-victim") {
		t.Fatal("the retry re-ran the destructive migration despite the persisted ledger")
	}
	if !cmExists(t, base, ns, "action-victim") {
		t.Fatal("the retry re-ran the post-action despite the persisted ledger")
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/actions"
	"github.com/metio/stageset-controller/internal/artifact"
)

// firstHitServer counts requests and runs onFirst inside the first one. An
// action pointed at it therefore has onFirst happen after the reconcile loaded
// the StageLedger and before the action's completion is recorded.
func firstHitServer(t *testing.T, hits *int32, onFirst func(context.Context) error) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(hits, 1) == 1 {
			if err := onFirst(context.Background()); err != nil {
				t.Errorf("concurrent StageLedger write: %v", err)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// createLedger creates a StageLedger and records the given completions on it.
func createLedger(t *testing.T, c client.Client, ns, name string, completions ...stagesv1.LedgerCompletion) *stagesv1.StageLedger {
	t.Helper()
	ledger := &stagesv1.StageLedger{Namespace: ns, Name: name}
	if err := c.Create(context.Background(), ledger); err != nil {
		t.Fatalf("create StageLedger: %v", err)
	}
	if len(completions) > 0 {
		ledger.Status.CompletedActions = completions
		if err := c.Status().Update(context.Background(), ledger); err != nil {
			t.Fatalf("seed StageLedger status: %v", err)
		}
	}
	return ledger
}

// Another writer touching the StageLedger while a Lifetime action runs must not
// cost the action its completion: the side effect has happened, so losing the
// record would run it a second time. The concurrent write is an annotation,
// since a spec.baseline entry for the action would itself suppress the re-run.
func TestActionScope_LifetimeCompletionSurvivesConcurrentLedgerWrite(t *testing.T) {
	const bump = "test.stages.metio.wtf/bump"
	c := testClient(t)
	ns := newNamespace(t, c)
	var hits int32
	endpoint := firstHitServer(t, &hits, func(ctx context.Context) error {
		var ledger stagesv1.StageLedger
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "boot"}, &ledger); err != nil {
			return err
		}
		metav1.SetMetaDataAnnotation(&ledger.ObjectMeta, bump, "1")
		return c.Update(ctx, &ledger)
	})
	hosts := []string{actionHost(t, endpoint)}

	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj")})
	ss := lifetimeStageSet(ns, "boot", endpoint)
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}

	if err := reconcileWith(t, c, ss, hosts); err != nil {
		t.Errorf("reconcile 1: %v", err)
	}
	ledger := getLedger(t, c, ns, "boot")
	if !slices.ContainsFunc(ledger.Status.CompletedActions, func(lc stagesv1.LedgerCompletion) bool {
		return lc.Stage == "app" && lc.Action == "install-database" && lc.Origin == stagesv1.OriginExecuted
	}) {
		t.Errorf("Executed completion not recorded after a concurrent ledger write: %+v", ledger.Status.CompletedActions)
	}
	if ledger.Annotations[bump] != "1" {
		t.Errorf("the concurrent writer's annotation was lost: %v", ledger.Annotations)
	}
	if n := getStageSet(t, c, ns, "boot").Status.ActionFailureCount; n != 0 {
		t.Errorf("actionFailureCount = %d, want 0: the action succeeded", n)
	}

	if err := reconcileWith(t, c, ss, hosts); err != nil {
		t.Errorf("reconcile 2: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("Lifetime action ran %d times, want 1", n)
	}
}

// Recording a completion must build on the ledger's current list. A completion
// forgotten with `stagesetctl reset-ledger` while an action runs stays
// forgotten; writing back the list read at the start of the run would revive it.
func TestActionScope_LifetimeCompletionKeepsConcurrentReset(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	var hits int32
	endpoint := firstHitServer(t, &hits, func(ctx context.Context) error {
		var ledger stagesv1.StageLedger
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "boot"}, &ledger); err != nil {
			return err
		}
		ledger.Status.CompletedActions = slices.DeleteFunc(ledger.Status.CompletedActions, func(lc stagesv1.LedgerCompletion) bool {
			return lc.Action == "legacy"
		})
		return c.Status().Update(ctx, &ledger)
	})
	hosts := []string{actionHost(t, endpoint)}

	createLedger(t, c, ns, "boot", stagesv1.LedgerCompletion{
		Stage: "app", Action: "legacy", Origin: stagesv1.OriginExecuted, CompletedAt: metav1.Now(),
	})
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj")})
	ss := lifetimeStageSet(ns, "boot", endpoint)
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}

	if err := reconcileWith(t, c, ss, hosts); err != nil {
		t.Errorf("reconcile 1: %v", err)
	}
	ledger := getLedger(t, c, ns, "boot")
	if !ledger.IsCompleted("app", "install-database") {
		t.Errorf("completion not recorded after a concurrent reset: %+v", ledger.Status.CompletedActions)
	}
	if ledger.IsCompleted("app", "legacy") {
		t.Errorf("the concurrently reset completion came back: %+v", ledger.Status.CompletedActions)
	}

	if err := reconcileWith(t, c, ss, hosts); err != nil {
		t.Errorf("reconcile 2: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("Lifetime action ran %d times, want 1", n)
	}
}

// staleLedgerClient stands in for an informer cache that has not yet delivered
// a StageLedger write: a Get of the named ledger returns a fixed older copy,
// every other call goes to the apiserver.
type staleLedgerClient struct {
	client.Client
	key   types.NamespacedName
	stale *stagesv1.StageLedger
}

func (s *staleLedgerClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if ledger, ok := obj.(*stagesv1.StageLedger); ok && key == s.key {
		s.stale.DeepCopyInto(ledger)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

// The Lifetime gate must read the StageLedger past the cache: a reconcile that
// starts before the informer delivers the previous run's completion would
// otherwise run the action again.
func TestActionScope_LifetimeStaleLedgerCacheDoesNotRerun(t *testing.T) {
	ctx := context.Background()
	c := testClient(t)
	ns := newNamespace(t, c)
	var hits int32
	endpoint := countingServer(t, http.StatusOK, &hits)

	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj")})
	snapshot := createLedger(t, c, ns, "boot")
	ss := lifetimeStageSet(ns, "boot", endpoint)
	if err := c.Create(ctx, ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	key := types.NamespacedName{Namespace: ns, Name: "boot"}
	reconcile := func(cl client.Client) error {
		_, err := driveReconcile(&StageSetReconciler{
			Client:             cl,
			APIReader:          c,
			RESTMapper:         c.RESTMapper(),
			Fetcher:            &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
			AllowedActionHosts: []string{actionHost(t, endpoint)},
			ActionIPValidator:  actions.PermissiveIP,
		}, ctrl.Request{NamespacedName: key})
		return err
	}

	if err := reconcile(c); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("Lifetime action should run once on first install, ran %d", n)
	}

	if err := reconcile(&staleLedgerClient{Client: c, key: key, stale: snapshot}); err != nil {
		t.Errorf("reconcile with a stale ledger cache: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("a stale cached StageLedger re-ran the Lifetime action: ran %d times, want 1", n)
	}
	if ledger := getLedger(t, c, ns, "boot"); !ledger.IsCompleted("app", "install-database") {
		t.Errorf("completion missing from the StageLedger: %+v", ledger.Status.CompletedActions)
	}
}

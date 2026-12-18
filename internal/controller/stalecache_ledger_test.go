// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/actions"
	"github.com/metio/stageset-controller/internal/artifact"
)

// staleStageSetClient stands in for an informer cache that has not yet
// delivered the previous run's status patch: a Get of the named StageSet
// returns a fixed older copy, every other call goes to the apiserver.
type staleStageSetClient struct {
	client.Client
	key   types.NamespacedName
	stale *stagesv1.StageSet
}

func (s *staleStageSetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if ss, ok := obj.(*stagesv1.StageSet); ok && key == s.key {
		s.stale.DeepCopyInto(ss)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

// A reconcile queued while a run wrote its inventory starts before the cache
// holds that run's status patch. It must read the StageSet past the cache, so
// the action ledger the run persisted keeps revision-scoped actions from
// firing a second time.
func TestReconcile_StaleCacheDoesNotRerunActions(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	var hits int32
	endpoint := countingServer(t, http.StatusOK, &hits)

	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj")})
	ss := &stagesv1.StageSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "stale"},
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: time.Minute},
			Stages: []stagesv1.Stage{{
				Name:      "stage-a",
				SourceRef: stagesv1.SourceReference{Name: "ea"},
				Actions:   &stagesv1.StageActions{Post: []stagesv1.Action{{Name: "notify", HTTP: &stagesv1.HTTPAction{URL: endpoint}}}},
			}},
		},
	}
	ctx := context.Background()
	if err := c.Create(ctx, ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	key := types.NamespacedName{Namespace: ns, Name: "stale"}
	newReconciler := func(cl client.Client) *StageSetReconciler {
		return &StageSetReconciler{
			Client:             cl,
			APIReader:          c,
			RESTMapper:         c.RESTMapper(),
			Fetcher:            &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
			AllowedActionHosts: []string{actionHost(t, endpoint)},
			ActionIPValidator:  actions.PermissiveIP,
		}
	}

	if _, err := newReconciler(c).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	var before stagesv1.StageSet
	if err := c.Get(ctx, key, &before); err != nil {
		t.Fatalf("snapshot StageSet: %v", err)
	}
	if _, err := newReconciler(c).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("apply reconcile: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("post action should fire once on the applying run, fired %d times", n)
	}

	stale := &staleStageSetClient{Client: c, key: key, stale: &before}
	if _, err := newReconciler(stale).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("queued reconcile: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("a reconcile reading a stale cached StageSet re-ran the post action: fired %d times", n)
	}
}

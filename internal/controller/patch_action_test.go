// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/actions"
)

// The API server supports no strategic-merge patch for custom resources; only a
// real one answers with the 415 that the merge type has to handle.
func TestPatchAction_MergeOnCustomResource(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	target := &stagesv1.StageSet{}
	target.Namespace, target.Name = ns, "patched"
	target.Spec = stagesv1.StageSetSpec{
		Interval: metav1.Duration{Duration: time.Minute},
		Stages:   []stagesv1.Stage{{Name: "s", SourceRef: stagesv1.SourceReference{Name: "x"}}},
	}
	if err := c.Create(context.Background(), target); err != nil {
		t.Fatalf("create target: %v", err)
	}

	e := &actions.Executor{Client: c}
	err := e.Run(context.Background(), ns, []stagesv1.Action{{Name: "label", Patch: &stagesv1.PatchAction{
		Target: stagesv1.PatchTarget{APIVersion: "stages.metio.wtf/v1", Kind: "StageSet", Name: "patched"},
		Type:   "merge",
		Patch:  `{"metadata":{"labels":{"a":"b"}}}`,
	}}}, nil, nil)
	if err != nil {
		t.Fatalf("a merge patch on a custom resource must succeed: %v", err)
	}
	got := &stagesv1.StageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(target), got); err != nil {
		t.Fatalf("get target: %v", err)
	}
	if got.Labels["a"] != "b" {
		t.Fatalf("labels = %v, want a=b", got.Labels)
	}
}

// APIService is absent from client-go's scheme, yet the API server merges its
// lists by key. A JSON merge patch would drop the finalizer already there.
func TestPatchAction_MergeKeepsStrategicSemanticsOnAPIService(t *testing.T) {
	c := testClient(t)
	ctx := context.Background()
	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1",
		"kind":       "APIService",
		"metadata": map[string]any{
			"name":       "v1.patch-action.example.com",
			"finalizers": []any{"example.com/existing"},
		},
		"spec": map[string]any{
			"group": "patch-action.example.com", "version": "v1",
			"groupPriorityMinimum": int64(1000), "versionPriority": int64(10),
			"insecureSkipTLSVerify": true,
			"service":               map[string]any{"namespace": "default", "name": "absent"},
		},
	}}
	if err := c.Create(ctx, svc); err != nil {
		t.Fatalf("create APIService: %v", err)
	}
	// The suite shares one API server, so the object must not outlive the test.
	t.Cleanup(func() {
		clear := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`))
		if err := c.Patch(ctx, svc, clear); err != nil {
			t.Errorf("clear finalizers: %v", err)
		}
		if err := c.Delete(ctx, svc); client.IgnoreNotFound(err) != nil {
			t.Errorf("delete APIService: %v", err)
		}
	})

	e := &actions.Executor{Client: c}
	err := e.Run(ctx, "default", []stagesv1.Action{{Name: "finalize", Patch: &stagesv1.PatchAction{
		Target: stagesv1.PatchTarget{APIVersion: "apiregistration.k8s.io/v1", Kind: "APIService", Name: svc.GetName()},
		Patch:  `{"metadata":{"finalizers":["example.com/added"]}}`,
	}}}, nil, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		t.Fatalf("get APIService: %v", err)
	}
	for _, want := range []string{"example.com/existing", "example.com/added"} {
		if !slices.Contains(svc.GetFinalizers(), want) {
			t.Fatalf("finalizers = %v, want %s among them", svc.GetFinalizers(), want)
		}
	}
}

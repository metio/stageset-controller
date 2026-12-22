// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package apply_test

import (
	"context"
	"fmt"
	"testing"

	ssaerrors "github.com/fluxcd/pkg/ssa/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/metio/stageset-controller/internal/apply"
)

func pendingConfigMap(ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "settings", "namespace": ns},
		"data":     map[string]any{"k": "v"},
	}}
}

func widgetCRD(group string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "widgets." + group},
		"spec": map[string]any{
			"group": group,
			"names": map[string]any{"kind": "Widget", "plural": "widgets", "singular": "widget", "listKind": "WidgetList"},
			"scope": "Namespaced",
			"versions": []any{
				map[string]any{
					"name": "v1", "served": true, "storage": true,
					"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				},
				map[string]any{
					"name": "v2", "served": true, "storage": false,
					"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				},
			},
		},
	}}
}

func widget(group, version, ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": group + "/" + version, "kind": "Widget",
		"metadata": map[string]any{"name": "w", "namespace": ns},
	}}
}

func noMatch(group, version, kind string) error {
	return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: group, Kind: kind}, SearchedVersions: []string{version}}
}

func TestPendingScope_Covers(t *testing.T) {
	var scope apply.PendingScope
	scope.Add([]*unstructured.Unstructured{namespaceObj("newns"), widgetCRD("pending.example.com")})

	nsNotFound := apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "newns")
	cases := []struct {
		name string
		obj  *unstructured.Unstructured
		err  error
		want bool
	}{
		{"nil error", pendingConfigMap("newns"), nil, false},
		{"namespace pending", pendingConfigMap("newns"), nsNotFound, true},
		{"namespace pending, dry-run wrapped", pendingConfigMap("newns"), ssaerrors.NewDryRunErr(nsNotFound, pendingConfigMap("newns")), true},
		{"namespace pending, fmt wrapped", pendingConfigMap("newns"), fmt.Errorf("diff: %w", nsNotFound), true},
		{"namespace not pending", pendingConfigMap("other"), apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "other"), false},
		{"error names another namespace", pendingConfigMap("other"), nsNotFound, false},
		{"NotFound of another resource", pendingConfigMap("newns"), apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, "newns"), false},
		{"Forbidden", pendingConfigMap("newns"), apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "settings", fmt.Errorf("denied")), false},
		{"kind pending", widget("pending.example.com", "v1", "default"), noMatch("pending.example.com", "v1", "Widget"), true},
		{"kind pending at another version", widget("pending.example.com", "v2", "default"), noMatch("pending.example.com", "v2", "Widget"), true},
		{"kind pending, dry-run wrapped", widget("pending.example.com", "v1", "default"), ssaerrors.NewDryRunErr(noMatch("pending.example.com", "v1", "Widget"), widget("pending.example.com", "v1", "default")), true},
		{"kind pending, fmt wrapped", widget("pending.example.com", "v1", "default"), fmt.Errorf("get: %w", noMatch("pending.example.com", "v1", "Widget")), true},
		{"version the CRD does not declare", widget("pending.example.com", "v3", "default"), noMatch("pending.example.com", "v3", "Widget"), false},
		{"kind not pending", widget("other.example.com", "v1", "default"), noMatch("other.example.com", "v1", "Widget"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scope.Covers(tc.obj, tc.err); got != tc.want {
				t.Errorf("Covers = %t, want %t", got, tc.want)
			}
		})
	}
	var empty apply.PendingScope
	if empty.Covers(pendingConfigMap("newns"), nsNotFound) {
		t.Error("the empty scope must cover nothing")
	}
}

func TestDiffPending_CoversPendingNamespaceAndKind(t *testing.T) {
	if testCfg == nil {
		t.Skip("envtest assets unavailable")
	}
	a, _ := applierFor(t)
	ctx := context.Background()
	objects := []*unstructured.Unstructured{
		pendingConfigMap("diffpending-ns"),
		widget("diffpending.example.com", "v1", "default"),
		namespaceObj("diffpending-ns"),
		widgetCRD("diffpending.example.com"),
	}
	var scope apply.PendingScope
	scope.Add(objects)
	entries, err := a.DiffPending(ctx, "ss", "default", objects, apply.ConflictHandling{}, scope)
	if err != nil {
		t.Fatalf("DiffPending: %v", err)
	}
	if len(entries) != len(objects) {
		t.Fatalf("entries = %d, want %d", len(entries), len(objects))
	}
	for _, e := range entries {
		if e.Action != apply.DiffCreate || e.Merged == nil {
			t.Errorf("%s %s/%s: action %s, merged %v; want a create", e.GVK, e.Namespace, e.Name, e.Action, e.Merged != nil)
		}
	}
}

func TestDiffPending_OutOfScopeStillFails(t *testing.T) {
	if testCfg == nil {
		t.Skip("envtest assets unavailable")
	}
	a, _ := applierFor(t)
	ctx := context.Background()
	var scope apply.PendingScope
	scope.Add([]*unstructured.Unstructured{namespaceObj("diffpending-other")})
	if _, err := a.DiffPending(ctx, "ss", "default", []*unstructured.Unstructured{pendingConfigMap("diffpending-missing")}, apply.ConflictHandling{}, scope); err == nil {
		t.Error("a ConfigMap in a namespace the scope does not create must fail the diff")
	}
	if _, err := a.DiffPending(ctx, "ss", "default", []*unstructured.Unstructured{widget("diffpending-none.example.com", "v1", "default")}, apply.ConflictHandling{}, scope); err == nil {
		t.Error("a kind no rendered CRD declares must fail the diff")
	}
}

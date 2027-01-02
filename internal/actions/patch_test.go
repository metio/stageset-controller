// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

type sentPatch struct {
	patchType apitypes.PatchType
	body      string
}

// recordingExecutor records every patch request and answers it with answer. The
// cluster holds three ConfigMaps labelled app=web.
func recordingExecutor(sent *[]sentPatch, answer func(apitypes.PatchType) error) *Executor {
	var objs []client.Object
	for _, name := range []string{"a", "b", "c"} {
		cm := &corev1.ConfigMap{}
		cm.Namespace, cm.Name, cm.Labels = "ns", name, map[string]string{"app": "web"}
		objs = append(objs, cm)
	}
	c := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
			body, err := patch.Data(obj)
			if err != nil {
				return err
			}
			*sent = append(*sent, sentPatch{patch.Type(), string(body)})
			return answer(patch.Type())
		},
	}).Build()
	return &Executor{Client: c}
}

func unsupportedMediaType() error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Code: http.StatusUnsupportedMediaType, Reason: metav1.StatusReasonUnsupportedMediaType,
	}}
}

// customResource answers like the API server does for a custom resource.
func customResource(pt apitypes.PatchType) error {
	if pt == apitypes.StrategicMergePatchType {
		return unsupportedMediaType()
	}
	return nil
}

func runPatch(e *Executor, retries int32, p stagesv1.PatchAction) error {
	p.Target.APIVersion, p.Target.Kind = "v1", "ConfigMap"
	if p.Target.Selector == nil {
		p.Target.Name = "a"
	}
	return e.Run(context.Background(), "ns", []stagesv1.Action{{Name: "patch", Retries: &retries, Patch: &p}}, nil, nil)
}

func typesOf(sent []sentPatch) []apitypes.PatchType {
	out := make([]apitypes.PatchType, len(sent))
	for i := range sent {
		out[i] = sent[i].patchType
	}
	return out
}

func TestPatch_RequestSequence(t *testing.T) {
	t.Parallel()
	const (
		strategic = apitypes.StrategicMergePatchType
		merge     = apitypes.MergePatchType
		jsonPatch = apitypes.JSONPatchType
	)
	gr := schema.GroupResource{Resource: "configmaps"}
	always := func(err error) func(apitypes.PatchType) error {
		return func(apitypes.PatchType) error { return err }
	}
	conflict := apierrors.NewConflict(gr, "a", errors.New("changed"))
	tests := []struct {
		name      string
		patchType string
		answer    func(apitypes.PatchType) error
		want      []apitypes.PatchType
		wantErr   func(error) bool
	}{
		{"415 leads to one merge patch", "merge", customResource, []apitypes.PatchType{strategic, merge}, nil},
		{"the default type behaves like merge", "", customResource, []apitypes.PatchType{strategic, merge}, nil},
		{"success", "merge", always(nil), []apitypes.PatchType{strategic}, nil},
		{"404", "merge", always(apierrors.NewNotFound(gr, "a")), []apitypes.PatchType{strategic}, apierrors.IsNotFound},
		{"409", "merge", always(conflict), []apitypes.PatchType{strategic}, apierrors.IsConflict},
		{"422", "merge", always(apierrors.NewInvalid(schema.GroupKind{Kind: "ConfigMap"}, "a", nil)), []apitypes.PatchType{strategic}, apierrors.IsInvalid},
		{"415 on json6902", "json6902", always(unsupportedMediaType()), []apitypes.PatchType{jsonPatch}, apierrors.IsUnsupportedMediaType},
		{"error of the second request", "merge", func(pt apitypes.PatchType) error {
			if pt == merge {
				return conflict
			}
			return unsupportedMediaType()
		}, []apitypes.PatchType{strategic, merge}, apierrors.IsConflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const body = `{"data":{"k":"v"}}`
			var sent []sentPatch
			err := runPatch(recordingExecutor(&sent, tc.answer), 0, stagesv1.PatchAction{Type: tc.patchType, Patch: body})
			if tc.wantErr == nil && err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tc.wantErr != nil && !tc.wantErr(err) {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := typesOf(sent); !slices.Equal(got, tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
			for _, s := range sent {
				if s.body != body {
					t.Fatalf("%s body = %s, want %s", s.patchType, s.body, body)
				}
			}
		})
	}
}

func TestPatch_SelectorRemembersRefusal(t *testing.T) {
	t.Parallel()
	var sent []sentPatch
	err := runPatch(recordingExecutor(&sent, customResource), 0, stagesv1.PatchAction{
		Target: stagesv1.PatchTarget{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}},
		Patch:  `{"data":{"k":"v"}}`,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []apitypes.PatchType{
		apitypes.StrategicMergePatchType, apitypes.MergePatchType, apitypes.MergePatchType, apitypes.MergePatchType,
	}
	if got := typesOf(sent); !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
}

func TestPatch_DirectiveOnCustomResourceIsTerminal(t *testing.T) {
	t.Parallel()
	for directive, value := range map[string]string{
		"$patch":                              `"delete"`,
		"$retainKeys":                         `["type"]`,
		"$setElementOrder/containers":         `[{"name":"a"}]`,
		"$deleteFromPrimitiveList/finalizers": `["x"]`,
	} {
		for shape, body := range map[string]string{
			"in a map":  `{"spec":{"inner":{"` + directive + `":` + value + `}}}`,
			"in a list": `{"spec":{"items":[{"name":"a"},{"` + directive + `":` + value + `}]}}`,
		} {
			t.Run(directive+" "+shape, func(t *testing.T) {
				t.Parallel()
				var sent []sentPatch
				err := runPatch(recordingExecutor(&sent, customResource), 3, stagesv1.PatchAction{Patch: body})
				if !errors.Is(err, ErrPatchDirective) {
					t.Fatalf("err = %v, want ErrPatchDirective", err)
				}
				if !strings.Contains(err.Error(), directive) || !strings.Contains(err.Error(), "json6902") {
					t.Fatalf("message must name the directive and json6902: %v", err)
				}
				if len(sent) != 1 {
					t.Fatalf("sent %d requests, want 1: a directive must not be retried", len(sent))
				}

				sent = nil
				accept := func(apitypes.PatchType) error { return nil }
				if err := runPatch(recordingExecutor(&sent, accept), 3, stagesv1.PatchAction{Patch: body}); err != nil {
					t.Fatalf("a kind with strategic-merge must accept the directive: %v", err)
				}
				if len(sent) != 1 {
					t.Fatalf("sent %d requests, want 1", len(sent))
				}
			})
		}
	}
}

func TestStrategicDirective(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		`{"b":{"$retainKeys":[]},"a":{"$patch":"replace"}}`: "$patch",
		`{"data":{"note":"$patch"}}`:                        "",
		`{"data":{"$other":"x"}}`:                           "",
		`{"$patch":`:                                        "",
		`"$patch"`:                                          "",
	} {
		if got := strategicDirective([]byte(body)); got != want {
			t.Errorf("strategicDirective(%s) = %q, want %q", body, got, want)
		}
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package imageverify

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// pinVerifier resolves ref to ref's name at a fixed digest, failing for refs in fail.
type pinVerifier struct {
	fail  map[string]bool
	calls []string
}

func (v *pinVerifier) Verify(_ context.Context, ref string, _ []stagesv1.VerificationAuthority, _ []stagesv1.AttestationRequirement) (string, error) {
	v.calls = append(v.calls, ref)
	if v.fail[ref] {
		return "", errors.New("no matching signature")
	}
	return refName(ref) + "@sha256:abc", nil
}

func policy(name string, images, skip []string) stagesv1.ImageVerificationPolicy {
	return stagesv1.ImageVerificationPolicy{Name: name, Spec: stagesv1.ImageVerificationPolicySpec{Images: images, Skip: skip}}
}

func TestVerifyAndPin_NoPolicies(t *testing.T) {
	v := &pinVerifier{}
	objects := []*unstructured.Unstructured{obj("Deployment", podTemplate([]any{container("app", "reg.io/app:1.0")}, nil))}
	if err := VerifyAndPin(context.Background(), v, nil, false, objects); err != nil {
		t.Fatalf("VerifyAndPin: %v", err)
	}
	if len(v.calls) != 0 {
		t.Errorf("no policy must mean no verification, got %v", v.calls)
	}
	if got := ExtractImages(objects); !reflect.DeepEqual(got, []string{"reg.io/app:1.0"}) {
		t.Errorf("images = %v, want unpinned", got)
	}
}

func TestVerifyAndPin_PinsEveryPodSpec(t *testing.T) {
	v := &pinVerifier{}
	pod := obj("Pod", map[string]any{
		"containers":          []any{container("app", "reg.io/pod:1")},
		"ephemeralContainers": []any{container("debug", "reg.io/debug:1")},
	})
	objects := []*unstructured.Unstructured{
		obj("Deployment", podTemplate([]any{container("app", "reg.io/app:1.0")}, []any{container("init", "reg.io/init:1")})),
		obj("CronJob", map[string]any{"jobTemplate": map[string]any{"spec": podTemplate([]any{container("job", "reg.io/job:3")}, nil)}}),
		pod,
	}
	if err := VerifyAndPin(context.Background(), v, []stagesv1.ImageVerificationPolicy{policy("p", []string{"reg.io/**"}, nil)}, false, objects); err != nil {
		t.Fatalf("VerifyAndPin: %v", err)
	}
	for _, img := range ExtractImages(objects) {
		if !strings.HasSuffix(img, "@sha256:abc") {
			t.Errorf("image %q was not pinned", img)
		}
	}
	if len(ExtractImages(objects)) != 5 {
		t.Errorf("images = %v, want five pinned", ExtractImages(objects))
	}
}

func TestVerifyAndPin_ErrorNamesPolicy(t *testing.T) {
	v := &pinVerifier{fail: map[string]bool{"reg.io/app:1.0": true}}
	objects := []*unstructured.Unstructured{obj("Deployment", podTemplate([]any{container("app", "reg.io/app:1.0")}, nil))}
	err := VerifyAndPin(context.Background(), v, []stagesv1.ImageVerificationPolicy{policy("strict", []string{"reg.io/**"}, nil)}, false, objects)
	if err == nil || !strings.Contains(err.Error(), `ImageVerificationPolicy "strict"`) || !strings.Contains(err.Error(), "no matching signature") {
		t.Fatalf("err = %v, want it to name the policy and the cause", err)
	}
}

func TestVerifyAndPin_RequireDeniesUngoverned(t *testing.T) {
	objects := []*unstructured.Unstructured{obj("Deployment", podTemplate([]any{container("app", "other.io/app:1.0")}, nil))}
	policies := []stagesv1.ImageVerificationPolicy{policy("p", []string{"reg.io/**"}, nil)}
	if err := VerifyAndPin(context.Background(), &pinVerifier{}, policies, false, objects); err != nil {
		t.Fatalf("without require an ungoverned image passes: %v", err)
	}
	err := VerifyAndPin(context.Background(), &pinVerifier{}, nil, true, objects)
	if err == nil || !strings.Contains(err.Error(), "matches no ImageVerificationPolicy") {
		t.Fatalf("err = %v, want the ungoverned image refused", err)
	}
}

func TestVerifyAndPin_SkippedOnlyPassesUnderRequire(t *testing.T) {
	v := &pinVerifier{}
	objects := []*unstructured.Unstructured{obj("Deployment", podTemplate([]any{container("app", "reg.io/vendored/app:1.0")}, nil))}
	policies := []stagesv1.ImageVerificationPolicy{policy("p", []string{"reg.io/**"}, []string{"reg.io/vendored/**"})}
	if err := VerifyAndPin(context.Background(), v, policies, true, objects); err != nil {
		t.Fatalf("a skipped image passes under require: %v", err)
	}
	if len(v.calls) != 0 {
		t.Errorf("a skipped image must not be verified, got %v", v.calls)
	}
}

func TestVerifyAndPin_SkipDoesNotDisarmAnotherPolicy(t *testing.T) {
	v := &pinVerifier{fail: map[string]bool{"reg.io/base/app:1.0": true}}
	objects := []*unstructured.Unstructured{obj("Deployment", podTemplate([]any{container("app", "reg.io/base/app:1.0")}, nil))}
	policies := []stagesv1.ImageVerificationPolicy{
		policy("broad", []string{"reg.io/**"}, []string{"reg.io/base/**"}),
		policy("strict", []string{"reg.io/base/**"}, nil),
	}
	err := VerifyAndPin(context.Background(), v, policies, false, objects)
	if err == nil || !strings.Contains(err.Error(), `"strict"`) {
		t.Fatalf("err = %v, want the strict policy to reject", err)
	}
}

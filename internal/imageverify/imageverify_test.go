// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package imageverify

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func obj(kind string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"kind": kind, "spec": spec}}
}

func podTemplate(containers, initContainers []any) map[string]any {
	ps := map[string]any{}
	if containers != nil {
		ps["containers"] = containers
	}
	if initContainers != nil {
		ps["initContainers"] = initContainers
	}
	return map[string]any{"template": map[string]any{"spec": ps}}
}

func container(name, image string) any { return map[string]any{"name": name, "image": image} }

func TestExtractImages(t *testing.T) {
	objects := []*unstructured.Unstructured{
		obj("Deployment", podTemplate(
			[]any{container("app", "reg.io/app:1.0"), container("proxy", "reg.io/proxy:2")},
			[]any{container("migrate", "reg.io/migrate:1.0")},
		)),
		// A duplicate image (app again) must dedupe.
		obj("StatefulSet", podTemplate([]any{container("app", "reg.io/app:1.0")}, nil)),
		obj("CronJob", map[string]any{"jobTemplate": map[string]any{"spec": podTemplate([]any{container("job", "reg.io/job:3")}, nil)}}),
		obj("Pod", map[string]any{"containers": []any{container("bare", "reg.io/bare:4")}}),
		obj("ConfigMap", map[string]any{"data": map[string]any{"x": "y"}}), // no pod spec
	}
	got := ExtractImages(objects)
	want := []string{"reg.io/app:1.0", "reg.io/bare:4", "reg.io/job:3", "reg.io/migrate:1.0", "reg.io/proxy:2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractImages = %v, want %v", got, want)
	}
}

func TestPinImages(t *testing.T) {
	d := obj("Deployment", podTemplate(
		[]any{container("app", "reg.io/app:1.0")},
		[]any{container("migrate", "reg.io/migrate:1.0")},
	))
	cj := obj("CronJob", map[string]any{"jobTemplate": map[string]any{"spec": podTemplate([]any{container("job", "reg.io/job:3")}, nil)}})
	objects := []*unstructured.Unstructured{d, cj}
	pins := map[string]string{
		"reg.io/app:1.0":     "reg.io/app@sha256:aaa",
		"reg.io/migrate:1.0": "reg.io/migrate@sha256:bbb",
		"reg.io/job:3":       "reg.io/job@sha256:ccc",
		// An unrelated pin must be ignored.
		"reg.io/absent:9": "reg.io/absent@sha256:zzz",
	}
	if err := PinImages(objects, pins); err != nil {
		t.Fatalf("PinImages: %v", err)
	}
	got := ExtractImages(objects)
	want := []string{"reg.io/app@sha256:aaa", "reg.io/job@sha256:ccc", "reg.io/migrate@sha256:bbb"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after PinImages ExtractImages = %v, want %v", got, want)
	}
}

func TestRefName(t *testing.T) {
	tests := map[string]string{
		"reg.io/app:1.2":                   "reg.io/app",
		"reg.io/app@sha256:abc":            "reg.io/app",
		"reg.io/app:1.2@sha256:abc":        "reg.io/app",
		"localhost:5000/app:1.2":           "localhost:5000/app", // registry port kept
		"localhost:5000/app":               "localhost:5000/app",
		"reg.io/team/app":                  "reg.io/team/app",
		"gcr.io/distroless/static:nonroot": "gcr.io/distroless/static",
	}
	for in, want := range tests {
		if got := refName(in); got != want {
			t.Errorf("refName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		pattern, s string
		want       bool
	}{
		{"reg.io/**", "reg.io/team/app", true},
		{"reg.io/*", "reg.io/app", true},
		{"reg.io/*", "reg.io/team/app", false}, // single * doesn't cross '/'
		{"reg.io/**", "reg.io/app", true},
		{"gcr.io/distroless/**", "gcr.io/distroless/static", true},
		{"reg.io/app", "reg.io/app", true},
		{"reg.io/app", "reg.io/other", false},
	}
	for _, tc := range tests {
		if got := globMatch(tc.pattern, tc.s); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", tc.pattern, tc.s, got, tc.want)
		}
	}
}

func TestMatch(t *testing.T) {
	pol := func(name string, images, skip []string) stagesv1.ImageVerificationPolicy {
		return stagesv1.ImageVerificationPolicy{
			Spec: stagesv1.ImageVerificationPolicySpec{Images: images, Skip: skip},
		}
	}
	policies := []stagesv1.ImageVerificationPolicy{
		pol("infra", []string{"reg.io/**"}, []string{"reg.io/base/**"}),
		pol("apps", []string{"reg.io/apps/**"}, nil),
	}

	t.Run("matches governing policies", func(t *testing.T) {
		matched, skipped := Match(policies, "reg.io/apps/web:1.0")
		if skipped || len(matched) != 2 {
			t.Fatalf("expected both policies to govern, got %d matched, skipped=%v", len(matched), skipped)
		}
	})
	t.Run("skip exempts", func(t *testing.T) {
		matched, skipped := Match(policies, "reg.io/base/distroless:1")
		if !skipped {
			t.Fatal("a Skip-matched image should be reported skipped")
		}
		if len(matched) != 0 {
			t.Fatalf("a skipped image should match no policy for enforcement, got %d", len(matched))
		}
	})
	t.Run("no policy governs", func(t *testing.T) {
		matched, skipped := Match(policies, "other.io/app:1")
		if skipped || len(matched) != 0 {
			t.Fatalf("an unrelated image matches nothing, got %d matched, skipped=%v", len(matched), skipped)
		}
	})
	// Skip is scoped to the policy that declares it. A second policy covering the
	// same image still governs it, so adding a narrow exemption to one policy
	// cannot disarm another.
	t.Run("skip does not exempt an image another policy governs", func(t *testing.T) {
		withStrict := append(append([]stagesv1.ImageVerificationPolicy{}, policies...),
			pol("strict-base", []string{"reg.io/base/**"}, nil))
		matched, skipped := Match(withStrict, "reg.io/base/distroless:1")
		if !skipped {
			t.Fatal("the skipping policy should still report the exemption")
		}
		if len(matched) != 1 {
			t.Fatalf("the non-skipping policy must still govern the image, got %d matched", len(matched))
		}
	})
}

func TestExtractImages_ReplicationController(t *testing.T) {
	rc := obj("ReplicationController", podTemplate(
		[]any{container("app", "evil.io/rc:1")},
		[]any{container("init", "reg.io/init:1")},
	))
	got := ExtractImages([]*unstructured.Unstructured{rc})
	want := []string{"evil.io/rc:1", "reg.io/init:1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractImages = %v, want %v", got, want)
	}
}

func podTemplateObject(path ...string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"kind": "PodTemplate"}}
	_ = unstructured.SetNestedSlice(o.Object, []any{container("app", "evil.io/pt:1")}, append(path, "containers")...)
	return o
}

func TestExtractImages_PodTemplate(t *testing.T) {
	got := ExtractImages([]*unstructured.Unstructured{podTemplateObject("template", "spec")})
	if want := []string{"evil.io/pt:1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractImages = %v, want %v", got, want)
	}
	// A PodTemplate's pod spec sits at top-level template.spec, not under spec.
	if got := ExtractImages([]*unstructured.Unstructured{podTemplateObject("spec", "template", "spec")}); len(got) != 0 {
		t.Fatalf("ExtractImages of spec.template.spec PodTemplate = %v, want none", got)
	}
}

func imageVolume(name string, image any) any {
	return map[string]any{"name": name, "image": image}
}

func volumeFixtures() []any {
	return []any{
		imageVolume("payload", map[string]any{"reference": "evil.io/payload:latest", "pullPolicy": "Always"}),
		map[string]any{"name": "cfg", "configMap": map[string]any{"name": "cfg"}},
		imageVolume("str", "evil.io/str:1"),
		imageVolume("num", map[string]any{"reference": int64(42)}),
		imageVolume("empty", map[string]any{"reference": ""}),
	}
}

func TestExtractImages_ImageVolume(t *testing.T) {
	d := obj("Deployment", podTemplate([]any{container("app", "reg.io/app:1")}, nil))
	_ = unstructured.SetNestedSlice(d.Object, volumeFixtures(), "spec", "template", "spec", "volumes")
	p := obj("Pod", map[string]any{"containers": []any{container("bare", "reg.io/bare:1")}, "volumes": volumeFixtures()})
	got := ExtractImages([]*unstructured.Unstructured{d, p})
	want := []string{"evil.io/payload:latest", "reg.io/app:1", "reg.io/bare:1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractImages = %v, want %v", got, want)
	}
}

func TestPinImages_ReplicationControllerPodTemplateAndVolumes(t *testing.T) {
	rc := obj("ReplicationController", podTemplate([]any{container("app", "reg.io/rc:1")}, nil))
	pt := podTemplateObject("template", "spec")
	pod := obj("Pod", map[string]any{
		"containers": []any{container("bare", "reg.io/bare:1")},
		"volumes": []any{
			imageVolume("payload", map[string]any{"reference": "reg.io/vol:1", "pullPolicy": "IfNotPresent"}),
			imageVolume("other", map[string]any{"reference": "reg.io/other:1"}),
		},
	})
	pins := map[string]string{
		"reg.io/rc:1":  "reg.io/rc@sha256:aaa",
		"evil.io/pt:1": "evil.io/pt@sha256:bbb",
		"reg.io/vol:1": "reg.io/vol@sha256:ccc",
	}
	if err := PinImages([]*unstructured.Unstructured{rc, pt, pod}, pins); err != nil {
		t.Fatalf("PinImages: %v", err)
	}
	got := ExtractImages([]*unstructured.Unstructured{rc, pt, pod})
	want := []string{"evil.io/pt@sha256:bbb", "reg.io/bare:1", "reg.io/other:1", "reg.io/rc@sha256:aaa", "reg.io/vol@sha256:ccc"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after PinImages ExtractImages = %v, want %v", got, want)
	}
	vols, _, _ := unstructured.NestedSlice(pod.Object, "spec", "volumes")
	v := vols[0].(map[string]any)
	img := v["image"].(map[string]any)
	if v["name"] != "payload" || img["pullPolicy"] != "IfNotPresent" {
		t.Fatalf("pinned volume lost its other fields: %v", v)
	}
}

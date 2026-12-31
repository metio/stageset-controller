// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package apply

import (
	"maps"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func TestStripConflictMarkers(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want map[string]string }{
		"no annotations":         {nil, nil},
		"keep-existing":          {map[string]string{keepExistingAnnotation: keepExistingValue}, nil},
		"minted force token":     {map[string]string{forceAnnotation: "0123456789abcdef"}, nil},
		"user opt-in":            {map[string]string{forceAnnotation: "enabled"}, map[string]string{forceAnnotation: "enabled"}},
		"15 hex characters":      {map[string]string{forceAnnotation: "0123456789abcde"}, map[string]string{forceAnnotation: "0123456789abcde"}},
		"17 hex characters":      {map[string]string{forceAnnotation: "0123456789abcdef0"}, map[string]string{forceAnnotation: "0123456789abcdef0"}},
		"uppercase hex":          {map[string]string{forceAnnotation: "0123456789ABCDEF"}, map[string]string{forceAnnotation: "0123456789ABCDEF"}},
		"other annotations stay": {map[string]string{forceAnnotation: "0123456789abcdef", keepExistingAnnotation: "true", "a": "b"}, map[string]string{"a": "b"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := uobj("v1", "ConfigMap", "cm")
			if tc.in != nil {
				obj.SetAnnotations(tc.in)
			}
			StripConflictMarkers([]*unstructured.Unstructured{obj})
			if got := obj.GetAnnotations(); !maps.Equal(got, tc.want) {
				t.Fatalf("annotations = %v, want %v", got, tc.want)
			}
			if _, found, _ := unstructured.NestedMap(obj.Object, "metadata", "annotations"); found != (tc.want != nil) {
				t.Fatalf("annotations map present = %v, want %v", found, tc.want != nil)
			}
		})
	}
}

// Every token an apply can mint is recognized when it is read back.
func TestIsMintedForceToken_RecognizesMintedTokens(t *testing.T) {
	t.Parallel()
	for range 100 {
		if tok := NewForceToken(); !isMintedForceToken(tok) {
			t.Fatalf("minted token %q not recognized", tok)
		}
	}
}

// Once stripped, an object stamped by an earlier apply follows the stage's
// policy instead of reading as an explicit opt-in.
func TestStripConflictMarkers_ResolvesUnderPolicyAgain(t *testing.T) {
	t.Parallel()
	objects := []*unstructured.Unstructured{uobj("v1", "PersistentVolumeClaim", "data")}
	if _, err := ResolveConflictHandling(objects, &stagesv1.Stage{Force: true}, NewForceToken()); err != nil {
		t.Fatalf("stamp: %v", err)
	}
	StripConflictMarkers(objects)
	ch, err := ResolveConflictHandling(objects, &stagesv1.Stage{}, NewForceToken())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(ch.ForceSelector) != 0 {
		t.Fatalf("a Fail default must force nothing, got %v", ch.ForceSelector)
	}
}

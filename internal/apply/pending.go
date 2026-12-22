// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package apply

import (
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// PendingScope names the namespaces and custom-resource kinds a preview's render
// creates, so a dry run of an object that depends on one of them reads as a create.
// A dry run persists nothing, so the apiserver cannot know that the Namespace or
// CRD rendered next to an object would exist by the time the object is applied.
// The zero value covers nothing.
type PendingScope struct {
	namespaces map[string]bool
	kinds      map[schema.GroupVersionKind]bool
}

// Add records the Namespaces and the kinds of the CustomResourceDefinitions among
// objects: a CRD contributes its spec.group and spec.names.kind at each of its
// spec.versions.
func (s *PendingScope) Add(objects []*unstructured.Unstructured) {
	for _, o := range objects {
		gvk := o.GroupVersionKind()
		switch {
		case gvk.Group == "" && gvk.Kind == "Namespace":
			if s.namespaces == nil {
				s.namespaces = map[string]bool{}
			}
			s.namespaces[o.GetName()] = true
		case gvk.Group == "apiextensions.k8s.io" && gvk.Kind == "CustomResourceDefinition":
			group, _, _ := unstructured.NestedString(o.Object, "spec", "group")
			kind, _, _ := unstructured.NestedString(o.Object, "spec", "names", "kind")
			versions, _, _ := unstructured.NestedSlice(o.Object, "spec", "versions")
			if group == "" || kind == "" {
				continue
			}
			for _, v := range versions {
				m, ok := v.(map[string]any)
				if !ok {
					continue
				}
				name, _ := m["name"].(string)
				if name == "" {
					continue
				}
				if s.kinds == nil {
					s.kinds = map[schema.GroupVersionKind]bool{}
				}
				s.kinds[schema.GroupVersionKind{Group: group, Version: name, Kind: kind}] = true
			}
		}
	}
}

// Covers reports whether err, returned for obj, says only that obj's namespace or
// kind does not exist yet while the scope creates it: a NotFound naming the
// namespace obj lives in, or a no-match for obj's own group/version/kind. Every
// other error, including a NotFound of anything else, is not covered.
func (s PendingScope) Covers(obj *unstructured.Unstructured, err error) bool {
	if err == nil {
		return false
	}
	if meta.IsNoMatchError(err) {
		return s.kinds[obj.GroupVersionKind()]
	}
	if !apierrors.IsNotFound(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	d := status.Status().Details
	if d == nil || d.Kind != "namespaces" {
		return false
	}
	ns := obj.GetNamespace()
	return ns != "" && d.Name == ns && s.namespaces[ns]
}

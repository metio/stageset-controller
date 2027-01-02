// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apitypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// patchSender returns the function that sends p's body to one object.
//
// A merge patch goes out as strategic-merge, and as a JSON merge patch once the
// API server has answered 415 Unsupported Media Type, as it does for custom
// resources. Asking the server keeps the strategic semantics for every kind that
// has them: client-go's scheme lacks kinds that do, such as APIService and
// CustomResourceDefinition. The returned function remembers the answer, so a
// selector patch is refused at most once.
func (e *Executor) patchSender(p *stagesv1.PatchAction) func(context.Context, client.Object) error {
	body := []byte(p.Patch)
	patchType := apitypes.StrategicMergePatchType
	if p.Type == "json6902" {
		patchType = apitypes.JSONPatchType
	}
	return func(ctx context.Context, obj client.Object) error {
		err := e.Client.Patch(ctx, obj, client.RawPatch(patchType, body))
		if patchType != apitypes.StrategicMergePatchType || !apierrors.IsUnsupportedMediaType(err) {
			return err
		}
		// A JSON merge patch would write a directive into the object as data.
		if directive := strategicDirective(body); directive != "" {
			return fmt.Errorf("%w: %q has no meaning in a JSON merge patch; use type: json6902", ErrPatchDirective, directive)
		}
		patchType = apitypes.MergePatchType
		return e.Client.Patch(ctx, obj, client.RawPatch(patchType, body))
	}
}

// strategicDirective returns the first object key in body, at any depth, that is
// a strategic-merge directive, or "" when there is none. Keys are visited in
// sorted order so the resulting status message is stable across reconciles. A
// body that is not JSON holds no directive; the API server refuses it.
func strategicDirective(body []byte) string {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return ""
	}
	return findDirective(doc)
}

func findDirective(node any) string {
	switch n := node.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(n)) {
			if key == "$patch" || key == "$retainKeys" ||
				strings.HasPrefix(key, "$setElementOrder/") || strings.HasPrefix(key, "$deleteFromPrimitiveList/") {
				return key
			}
			if found := findDirective(n[key]); found != "" {
				return found
			}
		}
	case []any:
		for _, item := range n {
			if found := findDirective(item); found != "" {
				return found
			}
		}
	}
	return ""
}

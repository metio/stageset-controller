// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/imageverify"
)

const eventReasonImageVerificationSkipped = "ImageVerificationSkipped"

// verifyStageImages runs the image-verification gate over the objects a stage
// rendered, before the stage applies them.
func (r *StageSetReconciler) verifyStageImages(ctx context.Context, ss *stagesv1.StageSet, stage string, objects []*unstructured.Unstructured) error {
	return r.verifyImages(ctx, ss, fmt.Sprintf("stage %q", stage), objects)
}

// actionImageGate runs the image-verification gate over the objects a job or apply
// action rendered. It carries the StageSet rather than a stage because one executor
// per ServiceAccount serves every stage of a reconcile.
type actionImageGate struct {
	r  *StageSetReconciler
	ss *stagesv1.StageSet
}

// VerifyImages implements actions.ImageGate.
func (g *actionImageGate) VerifyImages(ctx context.Context, action string, objects []*unstructured.Unstructured) error {
	return g.r.verifyImages(ctx, g.ss, fmt.Sprintf("action %q", action), objects)
}

// verifyImages is the image-verification gate: before rendered objects are applied,
// it verifies every container image they reference against the cluster
// ImageVerificationPolicies and pins each verified image to its digest (so a tag
// can't be swapped before apply). A verification failure — or, under
// --require-image-verification, an image no policy governs — returns an error, so
// failStage holds the stage under ReasonImageUnverified before anything is applied.
// The break-glass annotation bypasses the gate for one reconcile and emits a Warning
// event naming the subject, so a deliberate override is recorded rather than silent.
func (r *StageSetReconciler) verifyImages(ctx context.Context, ss *stagesv1.StageSet, subject string, objects []*unstructured.Unstructured) error {
	if r.ImageVerifier == nil {
		return nil // gate disabled: no verifier wired
	}
	if reason := ss.Annotations[imageverify.SkipAnnotation]; reason != "" {
		r.event(ss, corev1.EventTypeWarning, eventReasonImageVerificationSkipped,
			fmt.Sprintf("image verification skipped for %s by break-glass annotation: %s", subject, reason))
		return nil
	}

	policies, err := r.listImagePolicies(ctx)
	if err != nil {
		return err
	}
	return imageverify.VerifyAndPin(ctx, r.ImageVerifier, policies, r.RequireImageVerification, objects)
}

// listImagePolicies reads the cluster ImageVerificationPolicies uncached — they are
// few and change rarely, and an uncached read avoids a cluster-wide informer.
func (r *StageSetReconciler) listImagePolicies(ctx context.Context) ([]stagesv1.ImageVerificationPolicy, error) {
	var list stagesv1.ImageVerificationPolicyList
	if err := r.graphReader().List(ctx, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

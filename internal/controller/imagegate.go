// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/actions"
	"github.com/metio/stageset-controller/internal/artifact"
	"github.com/metio/stageset-controller/internal/imageverify"
)

const eventReasonImageVerificationSkipped = "ImageVerificationSkipped"

// verifyStageImages runs the image-verification gate over the objects a stage
// rendered, before the stage applies them. bypassed skips it; the caller
// decides that from the artifact the objects were rendered from.
func (r *StageSetReconciler) verifyStageImages(ctx context.Context, ss *stagesv1.StageSet, stage string, bypassed bool, objects []*unstructured.Unstructured) error {
	return r.verifyImages(ctx, ss, fmt.Sprintf("stage %q", stage), bypassed, objects)
}

// actionImageGate runs the image-verification gate over the objects a job or apply
// action rendered. One executor per ServiceAccount serves every stage of a reconcile,
// so its own gate verifies; stageRuntime.executorFor supplies the one that carries a
// stage's bypass decision.
type actionImageGate struct {
	r        *StageSetReconciler
	ss       *stagesv1.StageSet
	bypassed bool
}

// VerifyImages implements actions.ImageGate.
func (g *actionImageGate) VerifyImages(ctx context.Context, action string, objects []*unstructured.Unstructured) error {
	return g.r.verifyImages(ctx, g.ss, fmt.Sprintf("action %q", action), g.bypassed, objects)
}

// verifyImages is the image-verification gate: before rendered objects are applied,
// it verifies every container image they reference against the cluster
// ImageVerificationPolicies and pins each verified image to its digest (so a tag
// can't be swapped before apply). A verification failure — or, under
// --require-image-verification, an image no policy governs — returns an error, so
// failStage holds the stage under ReasonImageUnverified before anything is applied.
// bypassed is the caller's decision that the break-glass annotation covers the
// artifact behind the objects; it skips the gate and emits a Warning event naming the
// subject, so a deliberate override is recorded rather than silent. A refusal under an
// annotation whose value covers other artifacts says so.
func (r *StageSetReconciler) verifyImages(ctx context.Context, ss *stagesv1.StageSet, subject string, bypassed bool, objects []*unstructured.Unstructured) error {
	if r.ImageVerifier == nil {
		return nil // gate disabled: no verifier wired
	}
	if bypassed {
		r.event(ss, corev1.EventTypeWarning, eventReasonImageVerificationSkipped,
			fmt.Sprintf("image verification skipped for %s by break-glass annotation: %s", subject, ss.Annotations[imageverify.SkipAnnotation]))
		return nil
	}

	policies, err := r.listImagePolicies(ctx)
	if err != nil {
		return err
	}
	return imageverify.ExplainSpentBypass(ss, imageverify.VerifyAndPin(ctx, r.ImageVerifier, policies, r.RequireImageVerification, objects))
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

// recordImageBypass binds a break-glass value the controller has not recorded yet
// to the artifacts this run pinned, and persists the record before any stage
// applies, so a crash mid-run cannot rebind the value to newer artifacts. It must
// run after every hold and early return that precedes the stage loop: a run that
// applies nothing leaves the value unused.
//
// It patches this one field and not the whole status, because ss.Status already
// holds one-shot tokens this pass has consumed (budget-override, reset-scope).
// Persisting those before the work they stand for would lose them in a crash.
func (r *StageSetReconciler) recordImageBypass(ctx context.Context, ss *stagesv1.StageSet, resolved []artifact.ResolvedArtifact) error {
	if r.ImageVerifier == nil || !imageverify.BypassPending(ss) {
		return nil
	}
	record := &stagesv1.ImageVerificationBypass{
		Reason: ss.Annotations[imageverify.SkipAnnotation],
		Stages: make([]stagesv1.BypassedStageArtifact, 0, len(ss.Spec.Stages)),
	}
	for i := range ss.Spec.Stages {
		record.Stages = append(record.Stages, stagesv1.BypassedStageArtifact{
			Stage: ss.Spec.Stages[i].Name, Digest: resolved[i].Digest, Revision: resolved[i].Revision,
		})
	}
	base := ss.DeepCopy()
	next := base.DeepCopy()
	next.Status.ImageVerificationBypass = record
	if err := r.Status().Patch(ctx, next, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record the image-verification bypass: %w", err)
	}
	ss.Status.ImageVerificationBypass = record
	return nil
}

// executorFor returns the runtime's executor with gate in place of its own, so the
// actions of one stage follow that stage's bypass decision while other stages
// sharing the runtime keep theirs.
func (rt *stageRuntime) executorFor(gate actions.ImageGate) *actions.Executor {
	executor := *rt.executor
	executor.ImageGate = gate
	return &executor
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/apply"
	"github.com/metio/stageset-controller/internal/artifact"
	"github.com/metio/stageset-controller/internal/inventory"
	"github.com/metio/stageset-controller/internal/metrics"
	"github.com/metio/stageset-controller/internal/metricsource"
	"github.com/metio/stageset-controller/internal/stageinv"
)

// analysisVerdict is one promotion-analysis evaluation: the per-check results,
// whether any check's value breached its threshold, and whether any source was
// unreadable. gatePromotion turns it into a phase + failure count.
type analysisVerdict struct {
	result    *stagesv1.AnalysisResult
	breached  bool
	sourceErr bool
}

// evaluatePromotionAnalysis queries every check of a stage's promotion analysis
// once and reports the verdict. A check whose source can't be read counts as a
// source error (routed by onSourceError); a readable value outside its threshold
// counts as a breach. It does not decide the hold — gatePromotion does, applying
// failureLimit and the dryRun/onFailure/onSourceError policy.
func (r *StageSetReconciler) evaluatePromotionAnalysis(ctx context.Context, ss *stagesv1.StageSet, stage *stagesv1.Stage) analysisVerdict {
	an := stage.Promotion.Analysis
	res := &stagesv1.AnalysisResult{Time: &metav1.Time{Time: r.now()}}
	v := analysisVerdict{result: res}
	allOK := true
	for i := range an.Checks {
		c := &an.Checks[i]
		cr := stagesv1.AnalysisCheckResult{Name: c.Name}
		value, err := r.MetricQuerier.Query(ctx, ss.Namespace, ss.Spec.ServiceAccountName, c.Source)
		switch {
		case err != nil:
			metrics.MetricSourceErrorsTotal.WithLabelValues(ss.Namespace, ss.Name).Inc()
			cr.Error = err.Error()
			v.sourceErr = true
			allOK = false
		default:
			cr.Value = strconv.FormatFloat(value, 'f', -1, 64)
			ok, terr := metricsource.ThresholdSatisfied(c.Threshold, value)
			if terr != nil {
				// A malformed threshold normally fails admission; treat the
				// fallback as a breach so a bad rule never silently promotes.
				cr.Error = terr.Error()
				v.breached = true
				allOK = false
			} else {
				cr.OK = ok
				if !ok {
					v.breached = true
					allOK = false
				}
			}
		}
		res.Checks = append(res.Checks, cr)
	}
	res.Passed = allOK
	return v
}

// fastTrackAfter is the minimum soak before early promotion is considered.
func fastTrackAfter(ft *stagesv1.FastTrack) time.Duration {
	if ft.After != nil {
		return ft.After.Duration
	}
	return 0
}

// evaluateFastTrack reports whether a stage's fast-track metric currently allows
// early promotion (value <= max). It is best-effort acceleration: a source error
// or a missing/over-threshold value simply means "don't fast-track" (fall back to
// the full soak), never a hold — so the gate stays fail-safe toward the soak.
func (r *StageSetReconciler) evaluateFastTrack(ctx context.Context, ss *stagesv1.StageSet, stage *stagesv1.Stage) bool {
	ft := stage.Promotion.FastTrack
	max, err := metricsource.ParseScalar(ft.Max)
	if err != nil {
		return false
	}
	value, err := r.MetricQuerier.Query(ctx, ss.Namespace, ss.Spec.ServiceAccountName, ft.Source)
	if err != nil {
		return false
	}
	return value <= max
}

// analysisInterval is the re-evaluation cadence while an analysis holds.
func (r *StageSetReconciler) analysisInterval(ss *stagesv1.StageSet, an *stagesv1.PromotionAnalysis) time.Duration {
	if an != nil && an.Interval != nil && an.Interval.Duration > 0 {
		return an.Interval.Duration
	}
	return r.retryInterval(ss)
}

// abortCapable reports whether the stage's promotion config can produce an
// onFailure=Rollback abort: the analysis (non-dryRun), the restart gate, or the
// event gate — each at gate level or via a per-check override. rollbackAborted
// gates its park on the config still being present, so removing every rollback
// config from the spec un-parks the stage.
func abortCapable(p *stagesv1.StagePromotion) bool {
	if p == nil {
		return false
	}
	if p.Analysis != nil && p.Analysis.OnFailure == "Rollback" && !p.Analysis.DryRun {
		return true
	}
	if g := p.RestartGate; g != nil {
		if g.OnFailure == "Rollback" {
			return true
		}
		for i := range g.Checks {
			if g.Checks[i].OnFailure == "Rollback" {
				return true
			}
		}
	}
	if g := p.EventGate; g != nil {
		if g.OnFailure == "Rollback" {
			return true
		}
		for i := range g.Checks {
			if g.Checks[i].OnFailure == "Rollback" {
				return true
			}
		}
	}
	return false
}

// rollbackAborted reports whether a stage is parked reverted by a prior
// onFailure=Rollback for the currently pinned revision — so the stage loop skips
// re-applying (and re-failing) that revision. The abort can come from any
// rollback-capable gate: the promotion analysis, a restart check, or an event
// check — all stamp PromotionState.AbortedRevision when they revert, and all
// must park equally, or the aborted revision is re-applied (and can even
// promote once the replacement pods' restart counters read clean) on the next
// reconcile. An applicable manual promote token clears the abort (handled by not
// skipping, so the gate's break-glass fires); so does a revision change or
// removing the rollback config.
func rollbackAborted(ss *stagesv1.StageSet, stage *stagesv1.Stage, prior stagesv1.StageStatus, revision string) bool {
	if !abortCapable(stage.Promotion) {
		return false
	}
	st := prior.PromotionState
	if st == nil || st.Phase != stagesv1.PromotionBlocked || st.AbortedRevision != revision {
		return false
	}
	// An applicable promote token un-aborts the stage; one bound to another
	// revision leaves it parked.
	return judgePromoteToken(ss, stage, prior, revision, time.Time{}).apply == ""
}

// rollbackStageToSnapshot reverts a single stage to its last-good revision from
// status.lastAppliedSnapshot, reusing the rollback render+apply helper. It is
// scoped to this stage only — earlier promoted stages are untouched. It deletes
// what the failing revision added to the stage unless another spec stage claims
// it or the stage has prune: false, and records the restored refs. The returned
// revision is the last-good one now live, for the stage status.
//
// When the revert cannot happen, ok is false and why explains it in operator
// terms — no snapshot was recorded, the revision is no longer fetchable, its
// images no longer verify, the conflict policy or the apiserver refuses the
// re-apply — so the caller's event names the actual obstacle instead of guessing
// at the most common one.
func (r *StageSetReconciler) rollbackStageToSnapshot(ctx context.Context, ss *stagesv1.StageSet, stage *stagesv1.Stage, position int, applier *apply.Applier, fetcher *artifact.Fetcher, recorder *stageinv.Recorder, scope rollbackScope) (revision string, ok bool, why string, err error) {
	var ref *stagesv1.StageArtifactRef
	for i := range ss.Status.LastAppliedSnapshot {
		if ss.Status.LastAppliedSnapshot[i].Stage == stage.Name {
			ref = &ss.Status.LastAppliedSnapshot[i]
			break
		}
	}
	if ref == nil {
		return "", false, "no last-good revision is available to roll back to (enable spec.rollbackOnFailure)", nil
	}
	dec, derr := r.buildDecryptor(ctx, ss)
	if derr != nil {
		return "", false, "", derr
	}
	objects, rbReason, rbMsg, rbErr := r.rollbackStageObjects(ctx, ss, stage, *ref, scope.bypassed(ss, *ref), fetcher, dec)
	if rbErr != nil {
		return "", false, "", rbErr
	}
	if rbReason != "" {
		// The snapshot is unusable — unfetchable, unreproducible, or carrying an
		// image that no longer verifies. Can't revert; the caller holds instead.
		return "", false, rbMsg, nil
	}
	apply.StampStageLabel(objects, stagesv1.StageLabel, stage.Name)
	conflicts, cerr := apply.ResolveConflictHandling(objects, stage, apply.NewForceToken())
	if cerr != nil {
		return "", false, fmt.Sprintf("conflict policy: %v", cerr), nil
	}
	if _, aerr := applier.Apply(ctx, ss.Name, ss.Namespace, objects, conflicts); aerr != nil {
		if isTerminalRollbackApplyError(aerr) {
			return "", false, fmt.Sprintf("re-applying the previous revision failed: %v", aerr), nil
		}
		return "", false, "", aerr
	}
	refs := make([]inventory.ObjectRef, 0, len(objects))
	for _, o := range objects {
		refs = append(refs, stageinv.RefOf(o))
	}
	// Track the union before deleting, as attemptRollback does, then delete what
	// the failing revision added that no other spec stage claims, and narrow the
	// inventory to the restored refs.
	if werr := recorder.Write(ctx, ss, stage.Name, position, unionRefs(refs, scope.tracked(stage.Name))); werr != nil {
		return "", false, "", werr
	}
	if scope.deferPrune {
		return ref.Revision, true, "", nil
	}
	if prune := rollbackPrunes(ss, scope, map[string][]inventory.ObjectRef{stage.Name: refs}, stage.Name)[stage.Name]; len(prune) > 0 {
		if _, derr := applier.Delete(ctx, ss.Name, ss.Namespace, stageinv.Objects(prune)); derr != nil {
			return "", false, "", derr
		}
	}
	if werr := recorder.Write(ctx, ss, stage.Name, position, refs); werr != nil {
		return "", false, "", werr
	}
	return ref.Revision, true, "", nil
}

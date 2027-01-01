// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/apply"
	"github.com/metio/stageset-controller/internal/artifact"
	"github.com/metio/stageset-controller/internal/build"
	"github.com/metio/stageset-controller/internal/decryptor"
	"github.com/metio/stageset-controller/internal/imageverify"
	"github.com/metio/stageset-controller/internal/inventory"
	"github.com/metio/stageset-controller/internal/rollbackstore"
	"github.com/metio/stageset-controller/internal/stageinv"
)

// substitutionDigest fingerprints a stage's resolved postBuild substitution map
// so rollback can tell whether the inputs are still the ones that produced the
// last good apply, WITHOUT storing the (possibly secret) values themselves. An
// empty map yields the empty string, which disables the rollback check (nothing
// to verify). Keys are sorted and each pair is length-prefixed so distinct maps
// can't collide on the concatenation.
func substitutionDigest(vars map[string]string) string {
	if len(vars) == 0 {
		return ""
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(vars[k]), vars[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RollbackStore is the opt-in external store (e.g. S3/OCI) for the rendered
// output of successful runs. It makes rollback bit-exact and independent of
// producer retention: the controller pushes each stage's rendered objects once
// every stage of the run has applied and verified, and pulls them back on
// rollback instead of re-fetching the producer artifact. The store never holds
// the render of a run that failed or is still held. Nil disables it (rollback
// falls back to re-fetch + re-render). The interface is bytes-only so backends
// stay free of the Kubernetes API.
type RollbackStore interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) (data []byte, found bool, err error)
}

// rollbackKey addresses a stage's rendered output by artifact digest, so the
// same content de-duplicates and the key is stable across reconciles. The format
// is the store's addressing contract (rollbackstore.Key), shared with the MCP
// diff_revisions reader.
func rollbackKey(ss *stagesv1.StageSet, stage, digest string) string {
	return rollbackstore.Key(ss.Namespace, ss.Name, stage, digest)
}

func encodeObjects(objects []*unstructured.Unstructured) ([]byte, error) {
	raw := make([]map[string]any, len(objects))
	for i, o := range objects {
		raw[i] = o.Object
	}
	return json.Marshal(raw)
}

func decodeObjects(data []byte) ([]*unstructured.Unstructured, error) {
	var raw []map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := make([]*unstructured.Unstructured, len(raw))
	for i, m := range raw {
		out[i] = &unstructured.Unstructured{Object: m}
	}
	return out, nil
}

// renderedStage is one stage's encoded render, held until the run it belongs to
// has succeeded.
type renderedStage struct {
	stage, digest string
	data          []byte
}

// encodeRendered captures a stage's rendered output: labelled and digest-pinned,
// but without the conflict markers, which belong to one apply. It must be called
// before ResolveConflictHandling stamps them. An encoding failure is evented, not
// fatal, and reports false: rollback can still fall back to re-fetch.
func (r *StageSetReconciler) encodeRendered(ss *stagesv1.StageSet, stage, digest string, objects []*unstructured.Unstructured) (renderedStage, bool) {
	data, err := encodeObjects(objects)
	if err != nil {
		r.event(ss, corev1.EventTypeWarning, "RollbackStoreFailed", fmt.Sprintf("encoding stage %q for the rollback store failed: %v", stage, err))
		return renderedStage{}, false
	}
	return renderedStage{stage: stage, digest: digest, data: data}, true
}

// storeRendered pushes a successful run's rendered output to the external store.
// It must only be called once every stage of the run has applied, verified and
// promoted: the key carries the artifact digest, while the render also depends on
// patches, substitution values and image pins, so writing the render of an
// unfinished run could replace the last-good one under the same key. A store
// failure is evented, not fatal — the run already succeeded, and rollback can
// still fall back to re-fetch.
func (r *StageSetReconciler) storeRendered(ctx context.Context, ss *stagesv1.StageSet, renders []renderedStage) {
	for _, rendered := range renders {
		if err := r.RollbackStore.Put(ctx, rollbackKey(ss, rendered.stage, rendered.digest), rendered.data); err != nil {
			r.event(ss, corev1.EventTypeWarning, "RollbackStoreFailed", fmt.Sprintf("storing stage %q in the rollback store failed: %v", rendered.stage, err))
		}
	}
}

// snapshotStages records the per-stage artifact pointers of a successful run.
// It stores only coordinates (URL + digest + revision) — a pointer to the
// producer's immutable, revision-addressed content — never the rendered output,
// so status stays small (no Helm-style release-size limit) and carries no
// substituteFrom secret values.
// subDigests carries the per-stage substitution fingerprint (aligned by stage
// index) of the same successful run, so rollback can detect a substituteFrom
// source that changed in the rollback window.
func snapshotStages(ss *stagesv1.StageSet, resolved []artifact.ResolvedArtifact, subDigests []string) []stagesv1.StageArtifactRef {
	out := make([]stagesv1.StageArtifactRef, 0, len(ss.Spec.Stages))
	for i := range ss.Spec.Stages {
		ra := resolved[i]
		out = append(out, stagesv1.StageArtifactRef{
			Stage: ss.Spec.Stages[i].Name, URL: ra.URL, Digest: ra.Digest, Revision: ra.Revision,
			SubstitutionDigest: subDigests[i],
		})
	}
	return out
}

// rollbackScope carries what this pass knows a stage tracks: the inventory read
// at the start of the pass and the refs the forward loop wrote ahead for it. A
// rollback records their union with the restored refs before it deletes
// anything, so a rollback that stops part-way leaves the inventory
// over-approximate, never short, and the next pass prunes the surplus.
// The union is held in memory because StageInventory is read through the
// informer cache, which can miss the write-ahead of this very pass.
type rollbackScope struct {
	previous     map[string]stageinv.StageRecord
	writtenAhead map[string][]inventory.ObjectRef
	// deferPrune is set when an inventory was reconstructed this pass: the
	// rollback then deletes nothing, as the forward pass does.
	deferPrune bool
	// pinnedDigests maps each stage to the artifact digest this run pinned.
	pinnedDigests map[string]string
}

// bypassed reports whether restoring ref skips image verification: the artifact
// being restored is one the break-glass annotation covers, or this run's own
// artifact of the stage is, so a bypassed run can also be undone.
func (s rollbackScope) bypassed(ss *stagesv1.StageSet, ref stagesv1.StageArtifactRef) bool {
	return imageverify.BypassCovers(ss, ref.Stage, ref.Digest) ||
		imageverify.BypassCovers(ss, ref.Stage, s.pinnedDigests[ref.Stage])
}

// bypassedStage is bypassed for the snapshot artifact of one stage.
func (s rollbackScope) bypassedStage(ss *stagesv1.StageSet, stage string) bool {
	for _, ref := range ss.Status.LastAppliedSnapshot {
		if ref.Stage == stage {
			return s.bypassed(ss, ref)
		}
	}
	return false
}

// bypassedAll reports whether a rollback to the last-applied snapshot restores
// something and skips image verification for every stage it restores.
func (s rollbackScope) bypassedAll(ss *stagesv1.StageSet) bool {
	inSpec := make(map[string]bool, len(ss.Spec.Stages))
	for i := range ss.Spec.Stages {
		inSpec[ss.Spec.Stages[i].Name] = true
	}
	restores := false
	for _, ref := range ss.Status.LastAppliedSnapshot {
		if !inSpec[ref.Stage] {
			continue
		}
		if !s.bypassed(ss, ref) {
			return false
		}
		restores = true
	}
	return restores
}

// tracked is every ref the stage may have live after this pass's forward loop.
func (s rollbackScope) tracked(stage string) []inventory.ObjectRef {
	return unionRefs(s.previous[stage].Refs, s.writtenAhead[stage])
}

// rollbackPrunes is the per-stage delete set of a rollback: what a restored
// stage tracks but no longer renders, minus anything another spec stage claims,
// so an object the failed revision moved between stages is kept. A spec stage
// the rollback did not restore claims everything it tracks. Stages with prune:
// false delete nothing, and a deferred scope plans nothing. A non-empty only
// restricts the plan to that one restored stage.
func rollbackPrunes(ss *stagesv1.StageSet, scope rollbackScope, restored map[string][]inventory.ObjectRef, only string) map[string][]inventory.ObjectRef {
	if scope.deferPrune {
		return nil
	}
	var previous, desired []inventory.StageRecord
	for i := range ss.Spec.Stages {
		name := ss.Spec.Stages[i].Name
		refs, isRestored := restored[name]
		if !isRestored {
			desired = append(desired, inventory.StageRecord{Name: name, Position: i, Entries: scope.tracked(name)})
			continue
		}
		desired = append(desired, inventory.StageRecord{Name: name, Position: i, Entries: refs})
		if only == "" || only == name {
			previous = append(previous, inventory.StageRecord{Name: name, Position: i, Entries: scope.tracked(name)})
		}
	}
	plan := inventory.ComputePlan(previous, desired)
	prunes := stagePruneByName(ss)
	out := make(map[string][]inventory.ObjectRef, len(plan.PrunePerStage))
	for name, refs := range plan.PrunePerStage {
		if !prunes[name] || len(refs) == 0 {
			continue
		}
		out[name] = refs
	}
	return out
}

// attemptRollback restores the last-good revisions recorded in
// status.lastAppliedSnapshot: re-fetch each (digest-verified), re-render under
// the CURRENT spec (its path, patches, and a live re-read of postBuild
// substitution), and re-apply in forward order under the stage's current
// conflict policy, as the forward path does. Each restored stage first
// records the union of what it restored and what it tracked; once every stage is
// restored, the objects the failed revision added are deleted under each
// stage's identity (see rollbackPrunes) and each inventory is narrowed to the
// restored refs. Snapshot stages no longer in the spec are left to the next
// forward pass's teardown. A
// revision the producer has garbage-collected makes rollback terminal
// PreviousRevisionUnavailable; an empty reason means restored (or there was
// nothing to restore). When an external RollbackStore holds the run, its
// bit-exact copy is used instead of re-fetching.
// The error return carries a TRANSIENT failure (rollback-store outage,
// apiserver blip on re-apply) so the caller backs off and retries rather than
// reporting a terminal PreviousRevisionUnavailable for something that can heal.
// A genuinely terminal rollback failure comes back as (reason, msg, nil); for
// the re-apply that is a conflict policy that refuses to recreate a PVC/PV, or
// an error isTerminalRollbackApplyError names.
func (r *StageSetReconciler) attemptRollback(ctx context.Context, ss *stagesv1.StageSet, runtimes map[string]*stageRuntime, fetcher *artifact.Fetcher, recorder *stageinv.Recorder, scope rollbackScope) (reason, msg string, err error) {
	snap := ss.Status.LastAppliedSnapshot
	if len(snap) == 0 {
		return "", "", nil // no snapshot (e.g. the first run failed): nothing to roll back to
	}
	// Re-fetch rollback rebuilds the source, so it must decrypt the same way the
	// forward path does. The store path holds already-rendered objects and skips
	// this.
	dec, derr := r.buildDecryptor(ctx, ss)
	if derr != nil {
		// A transient cloud-KMS throttle while configuring decryption should back
		// off, not report a terminal PreviousRevisionUnavailable.
		if isTransientDecryptError(derr) {
			return "", "", fmt.Errorf("rollback decryptor (transient): %w", derr)
		}
		return ReasonPreviousRevisionUnavailable, fmt.Sprintf("cannot roll back: configuring decryption failed (%v)", derr), nil
	}
	stages := make(map[string]*stagesv1.Stage, len(ss.Spec.Stages))
	positions := make(map[string]int, len(ss.Spec.Stages))
	for i := range ss.Spec.Stages {
		stages[ss.Spec.Stages[i].Name] = &ss.Spec.Stages[i]
		positions[ss.Spec.Stages[i].Name] = i
	}
	restored := make(map[string][]inventory.ObjectRef, len(snap))
	for _, ref := range snap {
		stage, ok := stages[ref.Stage]
		if !ok {
			continue // stage removed from the spec: not restored, pruned normally
		}
		objects, rbReason, rbMsg, rbErr := r.rollbackStageObjects(ctx, ss, stage, ref, scope.bypassed(ss, ref), fetcher, dec)
		if rbErr != nil {
			return "", "", rbErr
		}
		if rbReason != "" {
			return rbReason, rbMsg, nil
		}
		// Stamp the per-stage discovery label, mirroring the forward apply. The
		// store-backed objects already carry it (stamped before they were stored)
		// so this is idempotent there, but the re-fetch path rebuilds objects via
		// build.Build without it — without this stamp a re-fetch rollback leaves
		// the rolled-back objects unselectable by stages.metio.wtf/stage until the
		// next normal reconcile re-stamps them.
		apply.StampStageLabel(objects, stagesv1.StageLabel, ref.Stage)
		// Re-apply under the stage's effective ServiceAccount — the same identity
		// the forward path applied it with — so a per-stage SA governs its rollback
		// too. A token-mint hiccup here is transient: back off and retry.
		rt, rtErr := r.stageRuntime(ctx, ss, effectiveServiceAccount(ss, stage), fetcher, runtimes)
		if rtErr != nil {
			return "", "", fmt.Errorf("rollback stage %q: connect to target cluster: %w", ref.Stage, rtErr)
		}
		conflicts, cerr := apply.ResolveConflictHandling(objects, stage, apply.NewForceToken())
		if cerr != nil {
			return ReasonPreviousRevisionUnavailable,
				fmt.Sprintf("cannot roll back stage %q: conflict policy: %v", ref.Stage, cerr), nil
		}
		if _, aerr := rt.applier.Apply(ctx, ss.Name, ss.Namespace, objects, conflicts); aerr != nil {
			if !isTerminalRollbackApplyError(aerr) {
				return "", "", fmt.Errorf("rollback stage %q: re-apply previous revision: %w", ref.Stage, aerr)
			}
			return ReasonPreviousRevisionUnavailable,
				fmt.Sprintf("cannot roll back stage %q: re-applying the previous revision failed (%v)", ref.Stage, aerr), nil
		}
		// Record the restored refs together with everything the stage tracked
		// before any delete, so a later stage's terminal or transient failure
		// still leaves the failed revision's objects in the inventory for the next
		// pass to prune. A failure here is transient (retry the whole rollback).
		refs := make([]inventory.ObjectRef, 0, len(objects))
		for _, o := range objects {
			refs = append(refs, stageinv.RefOf(o))
		}
		restored[ref.Stage] = refs
		if werr := recorder.Write(ctx, ss, ref.Stage, positions[ref.Stage], unionRefs(refs, scope.tracked(ref.Stage))); werr != nil {
			return "", "", fmt.Errorf("rollback: record restored inventory for stage %q: %w", ref.Stage, werr)
		}
	}
	if scope.deferPrune {
		// A reconstructed inventory is best-effort: keep the union recorded and
		// let the next pass prune against an authoritative one.
		return "", "", nil
	}
	if stage, err := r.pruneStages(ctx, ss, rollbackPrunes(ss, scope, restored, ""), nil, fetcher, runtimes); err != nil {
		return "", "", fmt.Errorf("rollback: prune the failed revision's objects of stage %q: %w", stage, err)
	}
	for _, ref := range snap {
		refs, ok := restored[ref.Stage]
		if !ok {
			continue
		}
		if werr := recorder.Write(ctx, ss, ref.Stage, positions[ref.Stage], refs); werr != nil {
			return "", "", fmt.Errorf("rollback: record restored inventory for stage %q: %w", ref.Stage, werr)
		}
	}
	return "", "", nil
}

// rollbackStageObjects re-fetches the recorded revision (digest-verified) and
// re-renders it under the current spec. bypassed skips the image-verification gate
// (see rollbackScope.bypassed).
//
// The error return is reserved for a TRANSIENT rollback-store outage: a failed
// Get is surfaced (not swallowed) so the reconcile backs off and retries rather
// than silently falling through to a producer re-fetch — which, when the
// producer has GC'd the revision, would land a bogus terminal
// PreviousRevisionUnavailable. A clean store miss (found=false) and a CORRUPT
// snapshot (decode failure) are both non-transient: they fall through to the
// producer re-fetch after eventing the corruption, since the store can't serve
// this revision but the producer still might.
func (r *StageSetReconciler) rollbackStageObjects(ctx context.Context, ss *stagesv1.StageSet, stage *stagesv1.Stage, ref stagesv1.StageArtifactRef, bypassed bool, fetcher *artifact.Fetcher, dec *decryptor.Decryptor) ([]*unstructured.Unstructured, string, string, error) {
	// Bit-exact, GC-independent path: the external store holds the rendered
	// output from when this revision was last applied.
	if r.RollbackStore != nil {
		data, found, err := r.RollbackStore.Get(ctx, rollbackKey(ss, ref.Stage, ref.Digest))
		switch {
		case err != nil:
			// Transient store outage. Surface it so the reconcile backs off
			// instead of falling through to a producer re-fetch that could
			// mislabel a recoverable failure as terminal.
			r.event(ss, corev1.EventTypeWarning, "RollbackStoreFailed",
				fmt.Sprintf("reading stage %q from the rollback store failed: %v", ref.Stage, err))
			return nil, "", "", fmt.Errorf("rollback store get stage %q: %w", ref.Stage, err)
		case found:
			objects, derr := decodeObjects(data)
			if derr == nil {
				// A stored render can carry the markers of the apply it was
				// captured from.
				apply.StripConflictMarkers(objects)
				return r.verifiedRollbackObjects(ctx, ss, ref.Stage, bypassed, objects)
			}
			// Corrupt snapshot: the bytes are unusable. Event it and fall
			// through to the producer re-fetch — the producer may still hold
			// the revision even though the store's copy is unreadable.
			r.event(ss, corev1.EventTypeWarning, "RollbackStoreFailed",
				fmt.Sprintf("decoding stage %q from the rollback store failed (corrupt snapshot); falling back to producer re-fetch: %v", ref.Stage, derr))
		}
		// found=false (clean miss): fall through to producer re-fetch.
	}
	files, ferr := fetcher.Fetch(ctx, ref.URL, ref.Digest, "")
	if ferr != nil {
		return nil, ReasonPreviousRevisionUnavailable,
			fmt.Sprintf("cannot roll back: revision %s for stage %q is no longer fetchable (%v)", ref.Revision, ref.Stage, ferr), nil
	}
	files, ferr = decryptFiles(dec, files)
	if ferr != nil {
		// A transient cloud-KMS throttle is surfaced as an error so the reconcile
		// backs off and retries, rather than mislabeling a recoverable throttle as
		// terminal PreviousRevisionUnavailable. Auth / key-policy denials stay
		// terminal.
		if isTransientDecryptError(ferr) {
			return nil, "", "", fmt.Errorf("rollback decrypt stage %q (transient): %w", ref.Stage, ferr)
		}
		return nil, ReasonPreviousRevisionUnavailable,
			fmt.Sprintf("cannot roll back stage %q: decrypting the previous revision failed (%v)", ref.Stage, ferr), nil
	}
	vars, verr := r.resolvePostBuildVars(ctx, ss, stage.PostBuild)
	if verr != nil {
		return nil, ReasonPreviousRevisionUnavailable,
			fmt.Sprintf("cannot roll back stage %q: resolving postBuild variables failed (%v)", ref.Stage, verr), nil
	}
	// Faithful-or-fail: if the substitution inputs changed since the recorded
	// run, re-rendering the old artifact would NOT reproduce the previous state.
	// Refuse rather than silently apply a different result. An empty snapshot
	// digest (pre-upgrade snapshot, or no substitution) skips the check.
	if ref.SubstitutionDigest != "" && substitutionDigest(vars) != ref.SubstitutionDigest {
		return nil, ReasonPreviousRevisionUnavailable,
			fmt.Sprintf("cannot roll back stage %q: its postBuild substitution inputs changed since the last good apply, so the previous rendered state can no longer be reproduced — fix forward instead", ref.Stage), nil
	}
	objects, berr := build.Build(files, build.Options{Path: stage.Path, Patches: stage.Patches}, vars)
	if berr != nil {
		return nil, ReasonPreviousRevisionUnavailable,
			fmt.Sprintf("cannot roll back stage %q: rebuilding the previous revision failed (%v)", ref.Stage, berr), nil
	}
	return r.verifiedRollbackObjects(ctx, ss, ref.Stage, bypassed, objects)
}

// verifiedRollbackObjects runs the image-verification gate over the objects a
// rollback is about to apply, and digest-pins them, exactly as the forward apply
// does. Without it a revert is a way around the gate: the producer re-fetch path
// rebuilds from the artifact, so the images arrive as whatever tags the manifests
// carry — unverified, unpinned, and under --require-image-verification not even
// governed by a policy the forward apply would have demanded.
//
// The store-backed path is checked too. Those objects were pinned when they were
// stored, so they normally pass unchanged, but a policy that has tightened since
// then must still be honored — the question is whether the image may run NOW, not
// whether it could when the snapshot was taken.
//
// bypassed is rollbackScope.bypassed for the restored stage: the break-glass
// annotation covers either the artifact being restored or the one it replaces. The
// second case keeps a bypassed run undoable during the outage that caused the bypass.
//
// A failure is terminal for the rollback (ReasonImageUnverified): re-running the
// same verification against the same digests gets the same answer, so the stage
// holds at its failed state rather than reverting to something unverified.
func (r *StageSetReconciler) verifiedRollbackObjects(ctx context.Context, ss *stagesv1.StageSet, stage string, bypassed bool, objects []*unstructured.Unstructured) ([]*unstructured.Unstructured, string, string, error) {
	if err := r.verifyStageImages(ctx, ss, stage, bypassed, objects); err != nil {
		return nil, ReasonImageUnverified,
			fmt.Sprintf("cannot roll back stage %q: its previous revision references an image that fails verification now (%v)", stage, err), nil
	}
	return objects, "", "", nil
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/artifact"
	"github.com/metio/stageset-controller/internal/imageverify"
)

// setSkipAnnotation sets the break-glass annotation to value, or removes it when
// value is empty.
func setSkipAnnotation(t *testing.T, c client.Client, ns, name, value string) {
	t.Helper()
	ss := getStageSet(t, c, ns, name)
	if ss.Annotations == nil {
		ss.Annotations = map[string]string{}
	}
	if value == "" {
		delete(ss.Annotations, imageverify.SkipAnnotation)
	} else {
		ss.Annotations[imageverify.SkipAnnotation] = value
	}
	if err := c.Update(context.Background(), ss); err != nil {
		t.Fatalf("set the skip annotation to %q: %v", value, err)
	}
}

func readyMessage(ss *stagesv1.StageSet) string {
	c := apimeta.FindStatusCondition(ss.Status.Conditions, ConditionReady)
	if c == nil {
		return ""
	}
	return c.Message
}

func wantReason(t *testing.T, c client.Client, ns, name, want string) *stagesv1.StageSet {
	t.Helper()
	ss := getStageSet(t, c, ns, name)
	if r := readyReason(ss); r != want {
		t.Fatalf("Ready reason = %q, want %q (message: %s)", r, want, readyMessage(ss))
	}
	return ss
}

func wantImage(t *testing.T, c client.Client, ns, name, want string) {
	t.Helper()
	if img, ok := deployedImage(t, c, ns, name); !ok || img != want {
		t.Fatalf("Deployment %q image = %q (exists %v), want %q", name, img, ok, want)
	}
}

// refImageVerifier accepts only the listed images, pinning each to pinnedRef, and
// records every image it was asked about.
type refImageVerifier struct {
	accept []string
	refs   []string
}

func (v *refImageVerifier) Verify(_ context.Context, ref string, _ []stagesv1.VerificationAuthority, _ []stagesv1.AttestationRequirement) (string, error) {
	v.refs = append(v.refs, ref)
	if slices.Contains(v.accept, ref) {
		return pinnedRef(ref), nil
	}
	return "", errors.New("no signature")
}

func pinnedRef(ref string) string {
	return ref[:strings.LastIndex(ref, ":")] + "@sha256:" + strings.Repeat("a", 64)
}

func noWaitStage(name, eaName string) stagesv1.Stage {
	return stagesv1.Stage{
		Name:        name,
		SourceRef:   stagesv1.SourceReference{Name: eaName},
		ReadyChecks: &stagesv1.ReadyChecks{DisableWait: true},
	}
}

func bypassStageSet(ns, name string, stages ...stagesv1.Stage) *stagesv1.StageSet {
	return &stagesv1.StageSet{
		Namespace: ns, Name: name,
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			Stages:   stages,
		},
	}
}

// reconcileBypass drives one reconcile. A failed stage may be returned for backoff,
// so callers assert the outcome through the Ready condition and the cluster.
func reconcileBypass(t *testing.T, c client.Client, ss *stagesv1.StageSet, v imageverify.Verifier, rec *capturingRecorder) {
	t.Helper()
	r := &StageSetReconciler{
		Client:        c,
		RESTMapper:    c.RESTMapper(),
		Fetcher:       &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
		ImageVerifier: v,
	}
	if rec != nil {
		r.Recorder = rec
	}
	if _, err := driveReconcile(r, ctrl.Request{Namespace: ss.Namespace, Name: ss.Name}); err != nil {
		t.Logf("Reconcile: %v", err)
	}
}

// markDeploymentAvailable writes the status a deployment controller would, which
// envtest does not run.
func markDeploymentAvailable(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	var d appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &d); err != nil {
		t.Fatalf("get Deployment %q: %v", name, err)
	}
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation,
		Replicas:           1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
		},
	}
	if err := c.Status().Update(context.Background(), &d); err != nil {
		t.Fatalf("update Deployment %q status: %v", name, err)
	}
}

// A break-glass value covers the artifact it was first used for. The next
// artifact is verified again although the annotation is still in place.
func TestReconcile_ImageVerification_BreakGlassEndsWithNewArtifact(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-end-pol", "regbpend.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpend.io/app:1.0")})
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	setSkipAnnotation(t, c, ns, "app", "INC-1")

	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonReady)
	wantImage(t, c, ns, "app", "regbpend.io/app:1.0")

	repointArtifact(t, c, ns, "ea", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpend.io/app:2.0")})
	reconcileWithImageVerifier(t, c, ss, v, false)

	got := wantReason(t, c, ns, "app", ReasonImageUnverified)
	wantImage(t, c, ns, "app", "regbpend.io/app:1.0")
	if msg := readyMessage(got); !strings.Contains(msg, "already used for other artifacts") {
		t.Errorf("the message should say the break-glass value is spent: %s", msg)
	}
}

// The bypass is bound to the content, so a source that publishes new content under
// an unchanged revision does not stay covered.
func TestReconcile_ImageVerification_BreakGlassSameRevisionNewDigest(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-digest-pol", "regbpdigest.io/**")
	revision := servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpdigest.io/app:1.0")})
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	setSkipAnnotation(t, c, ns, "app", "INC-1")

	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonReady)

	repointArtifactAt(t, c, ns, "ea", revision, makeTarGz(t, map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpdigest.io/app:2.0")}))
	reconcileWithImageVerifier(t, c, ss, v, false)

	wantReason(t, c, ns, "app", ReasonImageUnverified)
	wantImage(t, c, ns, "app", "regbpdigest.io/app:1.0")
}

// Every reconcile re-applies the current artifact, so a covered one must stay
// covered or the running stage would fail at the next interval.
func TestReconcile_ImageVerification_BreakGlassKeepsCoveredArtifact(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-keep-pol", "regbpkeep.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpkeep.io/app:1.0")})
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	setSkipAnnotation(t, c, ns, "app", "INC-1")

	v := &fakeImageVerifier{err: errors.New("no signature")}
	for range 3 {
		reconcileWithImageVerifier(t, c, ss, v, false)
		wantReason(t, c, ns, "app", ReasonReady)
	}
	if v.calls != 0 {
		t.Errorf("a covered artifact was verified %d times, want 0", v.calls)
	}
}

// A stage reached in a later reconcile than the one that recorded the value belongs
// to the same run and is covered.
func TestReconcile_ImageVerification_BreakGlassCoversLaterStage(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-later-pol", "regbplater.io/**")
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "first", "regbplater.io/first:1.0")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "second", "regbplater.io/second:1.0")})
	ss := bypassStageSet(ns, "app",
		stagesv1.Stage{Name: "stage-a", SourceRef: stagesv1.SourceReference{Name: "ea-a"}, Timeout: &metav1.Duration{Duration: time.Second}},
		noWaitStage("stage-b", "ea-b"))
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}

	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonStageProgressing)
	if _, ok := deployedImage(t, c, ns, "second"); ok {
		t.Fatal("stage-b must not apply while stage-a is still becoming ready")
	}

	markDeploymentAvailable(t, c, ns, "first")
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonReady)
	wantImage(t, c, ns, "second", "regbplater.io/second:1.0")
	if v.calls != 0 {
		t.Errorf("the covered run verified %d images, want 0", v.calls)
	}
}

// Another artifact takes another value, and only the last value is recorded.
func TestReconcile_ImageVerification_BreakGlassNewValue(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-value-pol", "regbpvalue.io/**")
	image := func(tag string) map[string]string {
		return map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpvalue.io/app:"+tag)}
	}
	servedArtifact(t, c, ns, "ea", "", image("1.0"))
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	v := &fakeImageVerifier{err: errors.New("no signature")}

	setSkipAnnotation(t, c, ns, "app", "INC-1")
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonReady)

	for _, step := range []struct{ tag, value string }{
		{"2.0", "INC-2"},
		{"3.0", "INC-1"}, // used before INC-2, so it counts as new again
	} {
		revision := repointArtifact(t, c, ns, "ea", image(step.tag))
		reconcileWithImageVerifier(t, c, ss, v, false)
		wantReason(t, c, ns, "app", ReasonImageUnverified)

		setSkipAnnotation(t, c, ns, "app", step.value)
		reconcileWithImageVerifier(t, c, ss, v, false)
		got := wantReason(t, c, ns, "app", ReasonReady)
		wantImage(t, c, ns, "app", "regbpvalue.io/app:"+step.tag)

		record := got.Status.ImageVerificationBypass
		if record == nil || record.Reason != step.value || len(record.Stages) != 1 ||
			record.Stages[0].Stage != "stage-a" || record.Stages[0].Revision != revision || !strings.HasSuffix(revision, record.Stages[0].Digest) {
			t.Fatalf("recorded bypass = %+v, want value %q for %s", record, step.value, revision)
		}
	}
}

// A new artifact of one stage is refused without failing the stages whose artifact
// did not change.
func TestReconcile_ImageVerification_BreakGlassIsPerStage(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-stage-pol", "regbpstage.io/**")
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "first", "regbpstage.io/first:1.0")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "second", "regbpstage.io/second:1.0")})
	ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea-a"), noWaitStage("stage-b", "ea-b"))
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	v := &refImageVerifier{}
	reconcileBypass(t, c, ss, v, nil)
	wantReason(t, c, ns, "app", ReasonReady)

	repointArtifact(t, c, ns, "ea-b", map[string]string{"deploy.yaml": deploymentManifest(ns, "second", "regbpstage.io/second:2.0")})
	reconcileBypass(t, c, ss, v, nil)
	wantReason(t, c, ns, "app", ReasonImageUnverified)
	wantImage(t, c, ns, "second", "regbpstage.io/second:1.0")
	if want := []string{"regbpstage.io/second:2.0"}; !slices.Equal(v.refs, want) {
		t.Errorf("verified %v, want only the changed stage's image %v", v.refs, want)
	}
}

// A run held for approval applies nothing, so it leaves the value for the run that
// does, whatever artifact that one pins.
func TestReconcile_ImageVerification_BreakGlassNotSpentWhileHeld(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-held-pol", "regbpheld.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpheld.io/app:1.0")})
	ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea"))
	ss.Spec.Version = &stagesv1.VersionSource{Value: "1.0.0", ApprovalMode: stagesv1.ApprovalAlways}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileBypass(t, c, ss, &refImageVerifier{accept: []string{"regbpheld.io/app:1.0"}}, nil)
	wantReason(t, c, ns, "app", ReasonReady)

	cur := getStageSet(t, c, ns, "app")
	cur.Spec.Version.Value = "2.0.0"
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatalf("bump the version: %v", err)
	}
	setSkipAnnotation(t, c, ns, "app", "INC-1")
	v := &refImageVerifier{}
	reconcileBypass(t, c, ss, v, nil)
	if held := wantReason(t, c, ns, "app", ReasonAwaitingApproval); held.Status.ImageVerificationBypass != nil {
		t.Fatalf("a held run recorded the value: %+v", held.Status.ImageVerificationBypass)
	}

	repointArtifact(t, c, ns, "ea", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpheld.io/app:2.0")})
	cur = getStageSet(t, c, ns, "app")
	cur.Annotations[approvedVersionAnnotation] = "2.0.0"
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatalf("approve: %v", err)
	}
	reconcileBypass(t, c, ss, v, nil)
	wantReason(t, c, ns, "app", ReasonReady)
	wantImage(t, c, ns, "app", "regbpheld.io/app:2.0")
	if len(v.refs) != 0 {
		t.Errorf("verified %v, want nothing", v.refs)
	}
}

// The record is stored before the first write to the cluster, so a crash cannot
// rebind the value. The reset-scope token this pass consumed is not stored with it:
// its work has not run yet, and a crash would lose it.
func TestReconcile_ImageVerification_BreakGlassRecordPrecedesApply(t *testing.T) {
	base, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatalf("NewWithWatch: %v", err)
	}
	ns := newNamespace(t, base)
	var atApply *stagesv1.StageSet
	c := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if atApply == nil && obj.GetObjectKind().GroupVersionKind().Kind == "Deployment" {
				atApply = getStageSet(t, base, ns, "app")
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	imagePolicy(t, c, "bypass-order-pol", "regbporder.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbporder.io/app:1.0")})
	ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea"))
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1", resetScopeAnnotation: "reset-1"}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	reconcileBypass(t, c, ss, &refImageVerifier{}, nil)

	if atApply == nil {
		t.Fatal("no server-side apply of the Deployment was observed")
	}
	if b := atApply.Status.ImageVerificationBypass; b == nil || b.Reason != "INC-1" {
		t.Errorf("bypass recorded at the first apply = %+v, want INC-1", b)
	}
	if got := atApply.Status.LastHandledResetScope; got != "" {
		t.Errorf("lastHandledResetScope at the first apply = %q, want it unset", got)
	}
	if got := wantReason(t, c, ns, "app", ReasonReady).Status.LastHandledResetScope; got != "reset-1" {
		t.Errorf("lastHandledResetScope after the run = %q, want reset-1", got)
	}
}

func TestReconcile_ImageVerification_BreakGlassRemoved(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-removed-pol", "regbpremoved.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpremoved.io/app:1.0")})
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	setSkipAnnotation(t, c, ns, "app", "INC-1")
	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, false)
	wantReason(t, c, ns, "app", ReasonReady)

	setSkipAnnotation(t, c, ns, "app", "")
	reconcileWithImageVerifier(t, c, ss, v, false)
	if msg := readyMessage(wantReason(t, c, ns, "app", ReasonImageUnverified)); strings.Contains(msg, "already used") {
		t.Errorf("without the annotation the message must not mention a used value: %s", msg)
	}
}

func TestReconcile_ImageVerification_BreakGlassWithoutVerifierRecordsNothing(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj")})
	ss := newStageSetNoWait(t, c, ns, "app", stagesv1.SourceReference{Name: "ea"})
	setSkipAnnotation(t, c, ns, "app", "INC-1")
	reconcileOnce(t, c, ss)
	if got := wantReason(t, c, ns, "app", ReasonReady); got.Status.ImageVerificationBypass != nil {
		t.Errorf("recorded %+v although no verifier is wired", got.Status.ImageVerificationBypass)
	}
}

// Two stages roll back together: stage-a carries the image, stage-b breaks the run.
func TestReconcile_ImageVerification_BreakGlassRollback(t *testing.T) {
	const image = "regbprb.io/app:"
	type step struct {
		tag    string   // stage-a's image tag
		skip   string   // annotation value
		broken string   // makes stage-b's manifest invalid; distinct values are distinct artifacts
		accept []string // images that verify
	}
	c := testClient(t)
	imagePolicy(t, c, "bypass-rb-pol", "regbprb.io/**")
	for name, tc := range map[string]struct {
		steps     []step
		wantImage string
		refused   bool
	}{
		"a covered artifact is restored after a verified one fails": {
			steps: []step{
				{tag: "1.0", skip: "INC-1"},
				{tag: "2.0", skip: "INC-1", broken: "x", accept: []string{image + "2.0"}},
			},
			wantImage: image + "1.0",
		},
		"a bypassed run is undone while nothing verifies": {
			steps: []step{
				{tag: "1.0", accept: []string{image + "1.0"}},
				{tag: "2.0", skip: "INC-1", broken: "x"},
			},
			wantImage: image + "1.0",
		},
		"a value used by an earlier failed run does not cover a later rollback": {
			steps: []step{
				{tag: "1.0", accept: []string{image + "1.0"}},
				{tag: "2.0", skip: "INC-1", broken: "x"},
				{tag: "3.0", skip: "INC-1", broken: "y", accept: []string{image + "3.0"}},
			},
			wantImage: pinnedRef(image + "3.0"),
			refused:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ns := newNamespace(t, c)
			filesA := func(s step) map[string]string {
				return map[string]string{"deploy.yaml": deploymentManifest(ns, "app", image+s.tag)}
			}
			servedArtifact(t, c, ns, "ea-a", "", filesA(tc.steps[0]))
			servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": configMapManifest(ns, "obj-b")})
			ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea-a"), noWaitStage("stage-b", "ea-b"))
			ss.Spec.RollbackOnFailure = true
			if err := c.Create(context.Background(), ss); err != nil {
				t.Fatalf("create StageSet: %v", err)
			}
			rec := &capturingRecorder{}
			for i, s := range tc.steps {
				if i > 0 {
					repointArtifact(t, c, ns, "ea-a", filesA(s))
				}
				if s.broken != "" {
					repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", s.broken)})
				}
				setSkipAnnotation(t, c, ns, "app", s.skip)
				rec = &capturingRecorder{}
				reconcileBypass(t, c, ss, &refImageVerifier{accept: s.accept}, rec)
				if i == 0 {
					wantReason(t, c, ns, "app", ReasonReady)
				}
			}
			wantImage(t, c, ns, "app", tc.wantImage)
			if rolledBack := rec.has(eventReasonRolledBack); rolledBack == tc.refused {
				t.Errorf("rolled back = %v, want %v", rolledBack, !tc.refused)
			}
			if tc.refused {
				got := wantReason(t, c, ns, "app", ReasonImageUnverified)
				if msg := readyMessage(got); !strings.Contains(msg, "cannot roll back stage") {
					t.Errorf("the refusal should come from the rollback: %s", msg)
				}
			}
		})
	}
}

// A promotion gate reverts one stage to a covered artifact, and the onRollback
// actions follow that restore.
func TestReconcile_ImageVerification_BreakGlassGateRollback(t *testing.T) {
	counting, jobs := jobCountingClient(t)
	// The gate compares clients, and the interceptor's is not a comparable type.
	c := &struct{ client.Client }{counting}
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-gate-pol", "regbpgate.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpgate.io/app:1.0")})
	servedArtifact(t, c, ns, "ea-job", "", map[string]string{"job.yaml": jobManifest(ns, "cleanup", "regbpgate.io/cleanup:1.0")})
	stage := noWaitStage("stage-a", "ea")
	stage.Promotion = &stagesv1.StagePromotion{RestartGate: &stagesv1.RestartGate{
		OnFailure: "Rollback",
		Checks: []stagesv1.RestartCheck{{
			Name:     "api",
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		}},
	}}
	ss := bypassStageSet(ns, "app", stage)
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
	ss.Spec.RollbackOnFailure = true
	ss.Spec.OnRollback = []stagesv1.Action{jobAction("cleanup", "ea-job")}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	v := &refImageVerifier{accept: []string{"regbpgate.io/app:2.0"}}
	reconcileBypass(t, c, ss, v, nil)
	wantReason(t, c, ns, "app", ReasonReady)

	repointArtifact(t, c, ns, "ea", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpgate.io/app:2.0")})
	breachingPod(t, c, ns, "api-crashy", 3)
	reconcileBypass(t, c, ss, v, nil)

	wantImage(t, c, ns, "app", "regbpgate.io/app:1.0")
	if n := jobs.Load(); n != 1 {
		t.Errorf("onRollback created %d Jobs, want 1", n)
	}
}

// onRollback skips verification only when every restored stage did.
func TestReconcile_ImageVerification_BreakGlassOnRollbackFollowsRestore(t *testing.T) {
	for name, tc := range map[string]struct {
		verifiedStage bool // stage-b's last good artifact is newer than the recorded one
		wantJobs      int32
	}{
		"every stage covered": {wantJobs: 1},
		"one stage verified":  {verifiedStage: true, wantJobs: 0},
	} {
		t.Run(name, func(t *testing.T) {
			c, jobs := jobCountingClient(t)
			ns := newNamespace(t, c)
			registry := "regbponrb-" + ns + ".io"
			imagePolicy(t, c, "bypass-onrb-"+ns, registry+"/**")
			servedArtifact(t, c, ns, "ea-a", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", registry+"/app:1.0")})
			servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": cmValManifest(ns, "obj-b", "v1")})
			servedArtifact(t, c, ns, "ea-job", "", map[string]string{"job.yaml": jobManifest(ns, "cleanup", registry+"/cleanup:1.0")})
			ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea-a"), noWaitStage("stage-b", "ea-b"))
			ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
			ss.Spec.RollbackOnFailure = true
			ss.Spec.OnRollback = []stagesv1.Action{jobAction("cleanup", "ea-job")}
			if err := c.Create(context.Background(), ss); err != nil {
				t.Fatalf("create StageSet: %v", err)
			}
			v := &refImageVerifier{}
			reconcileBypass(t, c, ss, v, nil)
			wantReason(t, c, ns, "app", ReasonReady)
			if tc.verifiedStage {
				repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "obj-b", "v2")})
				reconcileBypass(t, c, ss, v, nil)
				wantReason(t, c, ns, "app", ReasonReady)
			}

			repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "Bad_Name", "x")})
			rec := &capturingRecorder{}
			reconcileBypass(t, c, ss, v, rec)
			if !rec.has(eventReasonRolledBack) {
				t.Fatal("the run should have rolled back")
			}
			if n := jobs.Load(); n != tc.wantJobs {
				t.Errorf("onRollback created %d Jobs, want %d", n, tc.wantJobs)
			}
		})
	}
}

// Stages sharing a ServiceAccount share an executor, but not a bypass.
func TestReconcile_ImageVerification_BreakGlassActionFollowsItsStage(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-act-pol", "regbpact.io/**")
	servedArtifact(t, c, ns, "ea-a", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "app", "regbpact.io/app:1.0")})
	servedArtifact(t, c, ns, "ea-b", "", map[string]string{"cm.yaml": cmValManifest(ns, "obj-b", "v1")})
	servedArtifact(t, c, ns, "ea-canary", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "canary", "regbpact.io/canary:1.0")})
	stageB := noWaitStage("stage-b", "ea-b")
	stageB.Actions = &stagesv1.StageActions{Pre: []stagesv1.Action{applyAction("canary", "ea-canary")}}
	ss := bypassStageSet(ns, "app", noWaitStage("stage-a", "ea-a"), stageB)
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	v := &refImageVerifier{}
	reconcileBypass(t, c, ss, v, nil)
	wantReason(t, c, ns, "app", ReasonReady)
	wantImage(t, c, ns, "canary", "regbpact.io/canary:1.0")

	repointArtifact(t, c, ns, "ea-b", map[string]string{"cm.yaml": cmValManifest(ns, "obj-b", "v2")})
	repointArtifact(t, c, ns, "ea-canary", map[string]string{"deploy.yaml": deploymentManifest(ns, "canary", "regbpact.io/canary:2.0")})
	reconcileBypass(t, c, ss, v, nil)

	wantReason(t, c, ns, "app", ReasonImageUnverified)
	wantImage(t, c, ns, "canary", "regbpact.io/canary:1.0")
	if v := cmDataKey(t, c, ns, "obj-b"); v != "v1" {
		t.Errorf("stage-b applied %q after its pre-action was refused", v)
	}
	if want := []string{"regbpact.io/canary:2.0"}; !slices.Equal(v.refs, want) {
		t.Errorf("verified %v, want only the action's image %v", v.refs, want)
	}
}

func TestReconcile_ImageVerification_BreakGlassCoversMigrationAction(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "bypass-mig-pol", "regbpmig.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "stage-obj")})
	servedArtifact(t, c, ns, "ea-mig", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "backfill", "regbpmig.io/backfill:1.0")})
	ss := versionedStageSet(ns, "app", "ea", "1.0.0", []stagesv1.Migration{{
		Name: "backfill", To: "2.0.0", Stage: "stage-a",
		Actions: []stagesv1.Action{applyAction("backfill", "ea-mig")},
	}})
	ss.Annotations = map[string]string{imageverify.SkipAnnotation: "INC-1"}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	v := &refImageVerifier{}
	reconcileBypass(t, c, ss, v, nil)
	setVersion(t, c, ns, "app", "2.0.0")
	reconcileBypass(t, c, ss, v, nil)

	wantReason(t, c, ns, "app", ReasonReady)
	wantImage(t, c, ns, "backfill", "regbpmig.io/backfill:1.0")
	if len(v.refs) != 0 {
		t.Errorf("verified %v, want nothing", v.refs)
	}
}

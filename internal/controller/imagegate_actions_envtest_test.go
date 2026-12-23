// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/artifact"
)

func jobManifest(ns, name, image string) string {
	return fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: %s
  namespace: %s
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: job
          image: %s
`, name, ns, image)
}

// jobCountingClient returns an envtest client that counts the Jobs created
// through it, so a Job that was created and garbage-collected again still shows.
func jobCountingClient(t *testing.T) (client.Client, *atomic.Int32) {
	t.Helper()
	base, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatalf("NewWithWatch: %v", err)
	}
	jobs := &atomic.Int32{}
	return interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Group == "batch" && gvk.Kind == "Job" {
				jobs.Add(1)
			}
			return cl.Create(ctx, obj, opts...)
		},
	}), jobs
}

// jobAction bounds the await: envtest runs no Job controller, so a created Job
// never completes.
func jobAction(name, eaName string) stagesv1.Action {
	return stagesv1.Action{
		Name:    name,
		Timeout: &metav1.Duration{Duration: 5 * time.Second},
		Job:     &stagesv1.JobAction{SourceRef: stagesv1.SourceReference{Name: eaName}},
	}
}

func applyAction(name, eaName string) stagesv1.Action {
	return stagesv1.Action{
		Name:  name,
		Apply: &stagesv1.ApplyAction{SourceRef: stagesv1.SourceReference{Name: eaName}},
	}
}

// preActionStageSet creates a StageSet whose stage renders only a ConfigMap, so
// the pre-action is the only thing carrying an image.
func preActionStageSet(t *testing.T, c client.Client, ns, name string, annotations map[string]string, action stagesv1.Action) *stagesv1.StageSet {
	t.Helper()
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "stage-obj")})
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: name, Annotations: annotations,
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			Stages: []stagesv1.Stage{{
				Name:      "stage-a",
				SourceRef: stagesv1.SourceReference{Name: "ea"},
				Actions:   &stagesv1.StageActions{Pre: []stagesv1.Action{action}},
			}},
		},
	}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	return ss
}

// TestReconcile_ImageVerification_GatesJobAction proves a job action whose image
// fails its policy holds the stage before the Job is created.
func TestReconcile_ImageVerification_GatesJobAction(t *testing.T) {
	c, jobs := jobCountingClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "act-job-pol", "regactjob.io/**")
	servedArtifact(t, c, ns, "ea-job", "", map[string]string{"job.yaml": jobManifest(ns, "migrate", "regactjob.io/migrate:1.0")})
	ss := preActionStageSet(t, c, ns, "app", nil, jobAction("migrate", "ea-job"))

	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifierIgnoringError(t, c, ss, v, false)

	if r := readyReason(getStageSet(t, c, ns, "app")); r != ReasonImageUnverified {
		t.Errorf("Ready reason = %q, want %q", r, ReasonImageUnverified)
	}
	if n := jobs.Load(); n != 0 {
		t.Errorf("created %d Jobs carrying an unverified image, want 0", n)
	}
	if v.calls == 0 {
		t.Error("the job action's image must be verified")
	}
	if cmExists(t, c, ns, "stage-obj") {
		t.Error("the stage must not apply after its pre-action was refused")
	}
}

// TestReconcile_ImageVerification_GatesApplyAction proves an apply action whose
// image fails its policy holds the stage before the Deployment is applied.
func TestReconcile_ImageVerification_GatesApplyAction(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "act-apply-pol", "regactapply.io/**")
	servedArtifact(t, c, ns, "ea-apply", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "canary", "regactapply.io/app:1.0")})
	ss := preActionStageSet(t, c, ns, "app", nil, applyAction("canary", "ea-apply"))

	reconcileWithImageVerifierIgnoringError(t, c, ss, &fakeImageVerifier{err: errors.New("no signature")}, false)

	if r := readyReason(getStageSet(t, c, ns, "app")); r != ReasonImageUnverified {
		t.Errorf("Ready reason = %q, want %q", r, ReasonImageUnverified)
	}
	if img, ok := deployedImage(t, c, ns, "canary"); ok {
		t.Errorf("the apply action deployed unverified image %q", img)
	}
}

// TestReconcile_ImageVerification_GatesMigrationJobAction proves a migration's
// job action passes the gate too, and that the refusal reads ImageUnverified
// rather than a retryable migration failure.
func TestReconcile_ImageVerification_GatesMigrationJobAction(t *testing.T) {
	c, jobs := jobCountingClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "act-mig-pol", "regactmig.io/**")
	servedArtifact(t, c, ns, "ea", "", map[string]string{"cm.yaml": configMapManifest(ns, "stage-obj")})
	servedArtifact(t, c, ns, "ea-job", "", map[string]string{"job.yaml": jobManifest(ns, "backfill", "regactmig.io/backfill:1.0")})
	ss := versionedStageSet(ns, "app", "ea", "1.0.0", []stagesv1.Migration{{
		Name: "backfill", To: "2.0.0", Stage: "stage-a",
		Actions: []stagesv1.Action{jobAction("backfill-job", "ea-job")},
	}})
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, false)

	cur := getStageSet(t, c, ns, "app")
	if cur.Status.Version != "1.0.0" {
		t.Fatalf("baseline status.version = %q, want 1.0.0", cur.Status.Version)
	}
	cur = setVersion(t, c, ns, "app", "2.0.0")
	reconcileWithImageVerifierIgnoringError(t, c, cur, v, false)

	got := getStageSet(t, c, ns, "app")
	if r := readyReason(got); r != ReasonImageUnverified {
		t.Errorf("Ready reason = %q, want %q", r, ReasonImageUnverified)
	}
	if n := jobs.Load(); n != 0 {
		t.Errorf("created %d Jobs carrying an unverified image, want 0", n)
	}
	if got.Status.Version != "1.0.0" {
		t.Errorf("status.version = %q, want it to stay 1.0.0", got.Status.Version)
	}
}

// TestReconcile_ImageVerification_PinsApplyAction proves a verified action image
// reaches the cluster pinned to the digest the verifier resolved.
func TestReconcile_ImageVerification_PinsApplyAction(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "act-pin-pol", "regactpin.io/**")
	servedArtifact(t, c, ns, "ea-apply", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "canary", "regactpin.io/app:1.0")})
	ss := preActionStageSet(t, c, ns, "app", nil, applyAction("canary", "ea-apply"))

	pinned := "regactpin.io/app@sha256:" + strings.Repeat("a", 64)
	reconcileWithImageVerifier(t, c, ss, &fakeImageVerifier{digest: pinned}, false)

	if r := readyReason(getStageSet(t, c, ns, "app")); r != ReasonReady {
		t.Errorf("Ready reason = %q, want %q", r, ReasonReady)
	}
	if img, ok := deployedImage(t, c, ns, "canary"); !ok || img != pinned {
		t.Errorf("applied image = %q (exists %v), want %q", img, ok, pinned)
	}
}

// TestReconcile_ImageVerification_BreakGlassCoversActions proves the break-glass
// annotation bypasses the gate for actions as it does for stages.
func TestReconcile_ImageVerification_BreakGlassCoversActions(t *testing.T) {
	c := testClient(t)
	ns := newNamespace(t, c)
	imagePolicy(t, c, "act-bg-pol", "regactbg.io/**")
	servedArtifact(t, c, ns, "ea-apply", "", map[string]string{"deploy.yaml": deploymentManifest(ns, "canary", "regactbg.io/app:1.0")})
	ss := preActionStageSet(t, c, ns, "app",
		map[string]string{"stages.metio.wtf/skip-image-verification": "pipeline outage, INC-1234"},
		applyAction("canary", "ea-apply"))

	v := &fakeImageVerifier{err: errors.New("no signature")}
	reconcileWithImageVerifier(t, c, ss, v, true)

	if r := readyReason(getStageSet(t, c, ns, "app")); r != ReasonReady {
		t.Errorf("Ready reason = %q, want %q", r, ReasonReady)
	}
	if v.calls != 0 {
		t.Errorf("break-glass must not verify; verifier was called %d times", v.calls)
	}
	if img, ok := deployedImage(t, c, ns, "canary"); !ok || img != "regactbg.io/app:1.0" {
		t.Errorf("applied image = %q (exists %v), want the unpinned tag", img, ok)
	}
}

// reconcileWithImageVerifierIgnoringError drives a reconcile that is expected to
// fail its stage. Whether that failure is returned for backoff depends on its
// reason, which the callers assert through the Ready condition instead.
func reconcileWithImageVerifierIgnoringError(t *testing.T, c client.Client, ss *stagesv1.StageSet, v *fakeImageVerifier, require bool) {
	t.Helper()
	r := &StageSetReconciler{
		Client:                   c,
		RESTMapper:               c.RESTMapper(),
		Fetcher:                  &artifact.Fetcher{HTTPClient: http.DefaultClient, URLValidator: artifact.PermissiveHTTPURL, IPValidator: artifact.PermissiveIP},
		ImageVerifier:            v,
		RequireImageVerification: require,
	}
	if _, err := driveReconcile(r, ctrl.Request{Namespace: ss.Namespace, Name: ss.Name}); err != nil {
		t.Logf("Reconcile: %v", err)
	}
}

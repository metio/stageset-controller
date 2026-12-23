// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/artifact"
)

const (
	gatedJob = `apiVersion: batch/v1
kind: Job
metadata:
  name: migrate
  namespace: ns
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: m
          image: reg.io/m:1.0
`
	pinnedImage = "reg.io/m@sha256:abc"
)

// stubGate records the actions it was asked about, then rejects with err or
// rewrites every container image to pin.
type stubGate struct {
	actions []string
	pin     string
	err     error
}

func (g *stubGate) VerifyImages(_ context.Context, action string, objects []*unstructured.Unstructured) error {
	g.actions = append(g.actions, action)
	if g.err != nil {
		return g.err
	}
	for _, o := range objects {
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		for _, c := range containers {
			c.(map[string]any)["image"] = g.pin
		}
		if err := unstructured.SetNestedSlice(o.Object, containers, "spec", "template", "spec", "containers"); err != nil {
			return err
		}
	}
	return nil
}

func firstImage(t *testing.T, o *unstructured.Unstructured) string {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) == 0 {
		t.Fatalf("object has no containers: %v", err)
	}
	image, _ := containers[0].(map[string]any)["image"].(string)
	return image
}

// gatedExecutor serves gatedJob as the ExternalArtifact "src" and hands every
// created object to onCreate, whose error becomes the Create result.
func gatedExecutor(t *testing.T, gate ImageGate, applier ManifestApplier, onCreate func(client.Object) error) *Executor {
	t.Helper()
	tarball := makeArtifactTarGz(t, map[string]string{"job.yaml": gatedJob})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball)
	}))
	t.Cleanup(srv.Close)
	c := fake.NewClientBuilder().
		WithScheme(eaScheme(t)).
		WithObjects(readyExternalArtifact(t, "ns", "src", srv.URL, sha256DigestOf(tarball))).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				return onCreate(obj)
			},
		}).
		Build()
	return &Executor{
		Client:    c,
		Resolver:  &artifact.Resolver{},
		Fetcher:   permissiveFetcher(),
		Applier:   applier,
		ImageGate: gate,
	}
}

func gatedJobAction() stagesv1.Action {
	retries := int32(2)
	return stagesv1.Action{
		Name:    "db-migrate",
		Retries: &retries,
		Job:     &stagesv1.JobAction{SourceRef: stagesv1.SourceReference{Name: "src"}},
	}
}

func gatedApplyAction() stagesv1.Action {
	return stagesv1.Action{
		Name:  "canary",
		Apply: &stagesv1.ApplyAction{SourceRef: stagesv1.SourceReference{Name: "src"}},
	}
}

// A refused job creates nothing, and the retry budget does not re-verify it.
func TestJob_ImageGateRejectsBeforeCreate(t *testing.T) {
	t.Parallel()
	cause := errors.New("no signature")
	gate := &stubGate{err: cause}
	creates := 0
	e := gatedExecutor(t, gate, nil, func(client.Object) error {
		creates++
		return nil
	})

	err := e.Run(context.Background(), "ns", []stagesv1.Action{gatedJobAction()}, nil, nil)
	if !errors.Is(err, ErrImageUnverified) || !errors.Is(err, cause) {
		t.Fatalf("err = %v, want ErrImageUnverified wrapping the gate's error", err)
	}
	if len(gate.actions) != 1 || gate.actions[0] != "db-migrate" {
		t.Errorf("gate calls = %v, want exactly one for db-migrate", gate.actions)
	}
	if creates != 0 {
		t.Errorf("created %d objects, want 0", creates)
	}
}

func TestJob_ImageGatePinsBeforeCreate(t *testing.T) {
	t.Parallel()
	var image string
	// Failing the Create ends the action without awaiting a Job no controller runs.
	stop := errors.New("stop after create")
	e := gatedExecutor(t, &stubGate{pin: pinnedImage}, nil, func(obj client.Object) error {
		image = firstImage(t, obj.(*unstructured.Unstructured))
		return stop
	})
	act := gatedJobAction()
	act.Retries = nil

	if err := e.Run(context.Background(), "ns", []stagesv1.Action{act}, nil, nil); !errors.Is(err, stop) {
		t.Fatalf("err = %v, want the Create error", err)
	}
	if image != pinnedImage {
		t.Errorf("created image = %q, want %q", image, pinnedImage)
	}
}

func TestApplyManifests_ImageGateRejectsBeforeApply(t *testing.T) {
	t.Parallel()
	ap := &stubApplier{}
	e := gatedExecutor(t, &stubGate{err: errors.New("no signature")}, ap, nil)

	err := e.Run(context.Background(), "ns", []stagesv1.Action{gatedApplyAction()}, nil, nil)
	if !errors.Is(err, ErrImageUnverified) {
		t.Fatalf("err = %v, want ErrImageUnverified", err)
	}
	if n := atomic.LoadInt32(&ap.called); n != 0 {
		t.Errorf("applier called %d times, want 0", n)
	}
}

func TestApplyManifests_ImageGatePinsBeforeApply(t *testing.T) {
	t.Parallel()
	ap := &stubApplier{}
	e := gatedExecutor(t, &stubGate{pin: pinnedImage}, ap, nil)

	if err := e.Run(context.Background(), "ns", []stagesv1.Action{gatedApplyAction()}, nil, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(ap.got) != 1 {
		t.Fatalf("applier received %d objects, want 1", len(ap.got))
	}
	if image := firstImage(t, ap.got[0]); image != pinnedImage {
		t.Errorf("applied image = %q, want %q", image, pinnedImage)
	}
}

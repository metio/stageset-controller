// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeVerifier resolves every image to a fixed digest, or fails with err.
type fakeVerifier struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (f *fakeVerifier) Verify(_ context.Context, ref string, _ []stagesv1.VerificationAuthority, _ []stagesv1.AttestationRequirement) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	name := ref
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		name = ref[:i]
	}
	return name + "@" + testDigest, nil
}

func (f *fakeVerifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func runCLIWithVerifier(t testing.TB, cfg *rest.Config, v *fakeVerifier, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	o := &options{
		streams:            genericiooptions.IOStreams{In: strings.NewReader(""), Out: &out, ErrOut: &errb},
		configFlags:        genericclioptions.NewConfigFlags(true),
		restConfigOverride: cfg,
		imageVerifier:      v,
	}
	code = run(context.Background(), o, args)
	return out.String(), errb.String(), code
}

// uniqueRegistry creates a cluster-scoped ImageVerificationPolicy over a registry
// only this test renders, since policies are shared across the envtest.
func uniqueRegistry(t *testing.T, c client.Client) string {
	t.Helper()
	n := namespaceCounter.next()
	reg := fmt.Sprintf("regcli-%d.example", n)
	p := &stagesv1.ImageVerificationPolicy{
		Name: fmt.Sprintf("regcli-%d", n),
		Spec: stagesv1.ImageVerificationPolicySpec{
			Images:      []string{reg + "/**"},
			Authorities: []stagesv1.VerificationAuthority{{Keyless: &stagesv1.KeylessAuthority{Issuer: "https://ci", Subject: "builder"}}},
		},
	}
	if err := c.Create(context.Background(), p); err != nil {
		t.Fatalf("create ImageVerificationPolicy: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), p) })
	return reg
}

func deploymentManifest(ns, name, image string) string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
spec:
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
    spec:
      containers:
        - name: app
          image: %s
`, name, ns, name, name, image)
}

func deploymentObj(t *testing.T, ns, name, image string) *unstructured.Unstructured {
	t.Helper()
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": name}},
				"spec": map[string]any{"containers": []any{
					map[string]any{"name": "app", "image": image},
				}},
			},
		},
	}}
}

// TestDiff_PinsGovernedImage: the live Deployment carries the digest the
// controller pinned, the render names the tag. A diff that pins as the
// controller does never shows the tag, and server-side it is clean; one that
// skips the gate reports a spurious change.
func TestDiff_PinsGovernedImage(t *testing.T) {
	for _, serverSide := range []bool{true, false} {
		t.Run(fmt.Sprintf("server-side-%t", serverSide), func(t *testing.T) {
			cfg := envtestConfig(t)
			c := testClient(t, cfg)
			reg := uniqueRegistry(t, c)
			ns := makeNamespace(t, c, "diffpin")
			ss := makeStageSet(t, c, ns, "app")
			applyAsReconcile(t, cfg, ss, "first", deploymentObj(t, ns, "web", reg+"/app@"+testDigest))
			dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", reg+"/app:1.0")})

			v := &fakeVerifier{}
			stdout, stderr, code := runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir,
				"--color", "never", fmt.Sprintf("--server-side=%t", serverSide))
			if strings.Contains(stdout, reg+"/app:1.0") {
				t.Errorf("the diff compares the unpinned tag:\n%s", stdout)
			}
			// The client-side diff reads server defaulting as drift on any Deployment,
			// so only the server-side diff can be clean.
			if serverSide && code != exitOK {
				t.Fatalf("diff exit = %d, want %d (stderr=%s)\n%s", code, exitOK, stderr, stdout)
			}
			if code == exitError {
				t.Fatalf("diff failed (stderr=%s)", stderr)
			}
			if v.count() == 0 {
				t.Error("the verifier was never called")
			}
		})
	}
}

func TestDiff_ImageVerificationFailureExits3(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	reg := uniqueRegistry(t, c)
	ns := makeNamespace(t, c, "diffpinfail")
	makeStageSet(t, c, ns, "app")
	dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", reg+"/app:1.0")})

	v := &fakeVerifier{err: errors.New("no matching signature")}
	_, stderr, code := runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never")
	if code != exitError {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
	if !strings.Contains(stderr, "ImageVerificationPolicy") || !strings.Contains(stderr, "no matching signature") {
		t.Errorf("stderr should name the policy and the verifier error: %s", stderr)
	}
}

func TestDiff_RequireImageVerificationDeniesUngoverned(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	ns := makeNamespace(t, c, "diffrequire")
	makeStageSet(t, c, ns, "app")
	image := fmt.Sprintf("ungoverned-%d.example/app:1.0", namespaceCounter.next())
	dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", image)})

	v := &fakeVerifier{}
	_, stderr, code := runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never", "--require-image-verification")
	if code != exitError {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
	if !strings.Contains(stderr, "matches no ImageVerificationPolicy") {
		t.Errorf("stderr should say the image is ungoverned: %s", stderr)
	}

	_, stderr, code = runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never")
	if code != exitDiff {
		t.Fatalf("diff without --require-image-verification exit = %d, want %d (stderr=%s)", code, exitDiff, stderr)
	}
	if v.count() != 0 {
		t.Errorf("an ungoverned image must not reach the verifier, got %d calls", v.count())
	}
}

func TestDiff_SkipAnnotationWarns(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	reg := uniqueRegistry(t, c)
	ns := makeNamespace(t, c, "diffskip")
	ss := makeStageSet(t, c, ns, "app")
	ss.Annotations = map[string]string{"stages.metio.wtf/skip-image-verification": "registry outage"}
	if err := c.Update(context.Background(), ss); err != nil {
		t.Fatalf("annotate StageSet: %v", err)
	}
	dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", reg+"/app:1.0")})

	v := &fakeVerifier{err: errors.New("must not be called")}
	_, stderr, code := runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never")
	if code != exitDiff {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitDiff, stderr)
	}
	if v.count() != 0 {
		t.Errorf("the break-glass annotation must bypass the verifier, got %d calls", v.count())
	}
	if !strings.Contains(stderr, "warning: image verification skipped") || !strings.Contains(stderr, "registry outage") {
		t.Errorf("stderr should carry the break-glass warning: %s", stderr)
	}
}

func TestApply_PinsGovernedImage(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	reg := uniqueRegistry(t, c)
	ns := makeNamespace(t, c, "applypin")
	makeStageSet(t, c, ns, "app")
	dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", reg+"/app:1.0")})

	v := &fakeVerifier{}
	if stdout, stderr, code := runCLIWithVerifier(t, cfg, v, "apply", "app", "-n", ns, "--source-dir", dir); code != exitOK {
		t.Fatalf("apply exit = %d (stderr=%s)\n%s", code, stderr, stdout)
	}
	var d appsv1.Deployment
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "web"}, &d); err != nil {
		t.Fatalf("get Deployment: %v", err)
	}
	if got, want := d.Spec.Template.Spec.Containers[0].Image, reg+"/app@"+testDigest; got != want {
		t.Errorf("applied image = %q, want %q", got, want)
	}
	if stdout, stderr, code := runCLIWithVerifier(t, cfg, v, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never"); code != exitOK {
		t.Errorf("diff after apply exit = %d, want %d (stderr=%s)\n%s", code, exitOK, stderr, stdout)
	}
}

func TestApply_RefusesUnverifiedImage(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	reg := uniqueRegistry(t, c)
	ns := makeNamespace(t, c, "applyrefuse")
	makeStageSet(t, c, ns, "app")
	dir := writeSourceTree(t, map[string]string{"d.yaml": deploymentManifest(ns, "web", reg+"/app:1.0")})

	v := &fakeVerifier{err: errors.New("no matching signature")}
	if _, stderr, code := runCLIWithVerifier(t, cfg, v, "apply", "app", "-n", ns, "--source-dir", dir); code != exitError {
		t.Fatalf("apply exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
	var d appsv1.Deployment
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "web"}, &d)
	if !apierrors.IsNotFound(err) {
		t.Errorf("a refused stage must write nothing; Get = %v", err)
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func namespaceManifest(name string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", name)
}

// crdManifests renders a namespaced CRD of a group unique to n and one custom
// resource of it in ns.
func crdManifests(n int, ns string) (crd, cr string) {
	group := fmt.Sprintf("pending%d.example.com", n)
	crd = fmt.Sprintf(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.%[1]s
spec:
  group: %[1]s
  names:
    kind: Widget
    listKind: WidgetList
    plural: widgets
    singular: widget
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
`, group)
	cr = fmt.Sprintf("apiVersion: %s/v1\nkind: Widget\nmetadata:\n  name: w\n  namespace: %s\n", group, ns)
	return crd, cr
}

// makeTwoStageSet creates a StageSet with the stages first and second.
func makeTwoStageSet(t *testing.T, ns string) {
	t.Helper()
	c := testClient(t, envtestConfig(t))
	ss := &stagesv1.StageSet{
		Namespace: ns, Name: "app",
		Spec: stagesv1.StageSetSpec{
			Interval: metav1.Duration{Duration: 5 * time.Minute},
			Stages: []stagesv1.Stage{
				{Name: "first", SourceRef: stagesv1.SourceReference{Name: "first-artifact"}},
				{Name: "second", SourceRef: stagesv1.SourceReference{Name: "second-artifact"}},
			},
		},
	}
	if err := c.Create(context.Background(), ss); err != nil {
		t.Fatalf("create StageSet: %v", err)
	}
}

func wantCreates(t *testing.T, stdout string, subjects ...string) {
	t.Helper()
	for _, s := range subjects {
		if !strings.Contains(stdout, s) {
			t.Errorf("diff should list %s as a create:\n%s", s, stdout)
		}
	}
	if !strings.Contains(stdout, fmt.Sprintf("Summary: %d to create\n", len(subjects))) {
		t.Errorf("diff should show exactly %d creates:\n%s", len(subjects), stdout)
	}
}

// TestDiff_StageCreatesNamespaceWithItsObjects: a stage that renders a Namespace
// and a ConfigMap in it previews both as creates, whatever their order.
func TestDiff_StageCreatesNamespaceWithItsObjects(t *testing.T) {
	for _, serverSide := range []bool{true, false} {
		t.Run(fmt.Sprintf("server-side-%t", serverSide), func(t *testing.T) {
			cfg := envtestConfig(t)
			c := testClient(t, cfg)
			ns := makeNamespace(t, c, "pendingns")
			makeStageSet(t, c, ns, "app")
			newNS := fmt.Sprintf("newns-%d", namespaceCounter.next())
			dir := writeSourceTree(t, map[string]string{
				"a-cm.yaml": configMapManifest(newNS, "settings", map[string]string{"k": "v"}),
				"b-ns.yaml": namespaceManifest(newNS),
			})
			stdout, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never",
				fmt.Sprintf("--server-side=%t", serverSide))
			if code != exitDiff {
				t.Fatalf("diff exit = %d, want %d (stderr=%s)\n%s", code, exitDiff, stderr, stdout)
			}
			wantCreates(t, stdout, "create Namespace/"+newNS, "create ConfigMap/settings ["+newNS+"]")
		})
	}
}

func TestDiff_StageCreatesCRDWithItsResources(t *testing.T) {
	for _, serverSide := range []bool{true, false} {
		t.Run(fmt.Sprintf("server-side-%t", serverSide), func(t *testing.T) {
			cfg := envtestConfig(t)
			c := testClient(t, cfg)
			ns := makeNamespace(t, c, "pendingcrd")
			makeStageSet(t, c, ns, "app")
			crd, cr := crdManifests(namespaceCounter.next(), ns)
			dir := writeSourceTree(t, map[string]string{"a-cr.yaml": cr, "b-crd.yaml": crd})
			stdout, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never",
				fmt.Sprintf("--server-side=%t", serverSide))
			if code != exitDiff {
				t.Fatalf("diff exit = %d, want %d (stderr=%s)\n%s", code, exitDiff, stderr, stdout)
			}
			wantCreates(t, stdout, "create CustomResourceDefinition/", "create Widget/w ["+ns+"]")
		})
	}
}

func TestDiff_NamespaceFromEarlierStage(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	ns := makeNamespace(t, c, "pendingearlier")
	makeTwoStageSet(t, ns)
	newNS := fmt.Sprintf("newns-%d", namespaceCounter.next())
	first := writeSourceTree(t, map[string]string{"ns.yaml": namespaceManifest(newNS)})
	second := writeSourceTree(t, map[string]string{"cm.yaml": configMapManifest(newNS, "settings", map[string]string{"k": "v"})})
	stdout, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", "first="+first, "--source-dir", "second="+second, "--color", "never")
	if code != exitDiff {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)\n%s", code, exitDiff, stderr, stdout)
	}
	wantCreates(t, stdout, "create Namespace/"+newNS, "create ConfigMap/settings ["+newNS+"]")
}

func TestDiff_NamespaceTypoStillFails(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	ns := makeNamespace(t, c, "pendingtypo")
	makeStageSet(t, c, ns, "app")
	newNS := fmt.Sprintf("newns-%d", namespaceCounter.next())
	dir := writeSourceTree(t, map[string]string{
		"cm.yaml": configMapManifest(newNS+"-typo", "settings", map[string]string{"k": "v"}),
		"ns.yaml": namespaceManifest(newNS),
	})
	if _, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", dir, "--color", "never"); code != exitError {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
}

func TestDiff_CRDInLaterStageStillFails(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	ns := makeNamespace(t, c, "pendinglater")
	makeTwoStageSet(t, ns)
	crd, cr := crdManifests(namespaceCounter.next(), ns)
	first := writeSourceTree(t, map[string]string{"cr.yaml": cr})
	second := writeSourceTree(t, map[string]string{"crd.yaml": crd})
	if _, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", "first="+first, "--source-dir", "second="+second, "--color", "never"); code != exitError {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
}

func TestDiff_NamespaceFromUnselectedStageStillFails(t *testing.T) {
	cfg := envtestConfig(t)
	c := testClient(t, cfg)
	ns := makeNamespace(t, c, "pendingunselected")
	makeTwoStageSet(t, ns)
	newNS := fmt.Sprintf("newns-%d", namespaceCounter.next())
	first := writeSourceTree(t, map[string]string{"ns.yaml": namespaceManifest(newNS)})
	second := writeSourceTree(t, map[string]string{"cm.yaml": configMapManifest(newNS, "settings", map[string]string{"k": "v"})})
	if _, stderr, code := runCLI(t, cfg, "diff", "app", "-n", ns, "--source-dir", "first="+first, "--source-dir", "second="+second, "--stage", "second", "--color", "never"); code != exitError {
		t.Fatalf("diff exit = %d, want %d (stderr=%s)", code, exitError, stderr)
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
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

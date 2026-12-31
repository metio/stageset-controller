// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"context"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func runWait(objs []client.Object, timeout *metav1.Duration, w stagesv1.WaitAction) (time.Duration, error) {
	e := &Executor{Client: fake.NewClientBuilder().WithObjects(objs...).Build()}
	start := time.Now()
	err := e.Run(context.Background(), "ns", []stagesv1.Action{{Name: "gate", Timeout: timeout, Wait: &w}}, nil, nil)
	return time.Since(start), err
}

func millis(n int) *metav1.Duration {
	return &metav1.Duration{Duration: time.Duration(n) * time.Millisecond}
}

func readyConfigMap() *corev1.ConfigMap {
	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = "ns", "gate"
	cm.Labels = map[string]string{"ready": "yes"}
	return cm
}

var configMapTarget = &meta.NamespacedObjectKindReference{APIVersion: "v1", Kind: "ConfigMap", Name: "gate"}

const readyExpr = `metadata.labels.ready == 'yes'`

func TestWait_DurationThenExpr_UnmetExprFails(t *testing.T) {
	t.Parallel()
	_, err := runWait(nil, nil, stagesv1.WaitAction{
		Duration: millis(10),
		Target:   &meta.NamespacedObjectKindReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "missing"},
		Expr:     "status.availableReplicas >= 3",
		Timeout:  millis(1000),
	})
	if err == nil {
		t.Fatal("a wait whose target does not exist must not succeed once its duration has elapsed")
	}
}

func TestWait_DurationThenExpr_MetExprSucceedsAfterDuration(t *testing.T) {
	t.Parallel()
	took, err := runWait([]client.Object{readyConfigMap()}, nil, stagesv1.WaitAction{
		Duration: millis(100), Target: configMapTarget, Expr: readyExpr, Timeout: millis(5000),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if took < 100*time.Millisecond {
		t.Fatalf("returned after %s, before the duration elapsed", took)
	}
}

// wait.timeout starts with the poll, so a longer duration does not use it up.
func TestWait_TimeoutBoundsOnlyThePoll(t *testing.T) {
	t.Parallel()
	_, err := runWait([]client.Object{readyConfigMap()}, nil, stagesv1.WaitAction{
		Duration: millis(1500), Target: configMapTarget, Expr: readyExpr, Timeout: millis(1000),
	})
	if err != nil {
		t.Fatalf("a duration longer than wait.timeout must still reach the poll: %v", err)
	}
}

func TestWait_ActionTimeoutEndsTheDuration(t *testing.T) {
	t.Parallel()
	took, err := runWait([]client.Object{readyConfigMap()}, millis(50), stagesv1.WaitAction{
		Duration: &metav1.Duration{Duration: time.Hour}, Target: configMapTarget, Expr: readyExpr,
	})
	if err == nil {
		t.Fatal("the action's timeout must end the wait during its duration")
	}
	if took > time.Minute {
		t.Fatalf("returned only after %s", took)
	}
}

// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// aWait is a valid wait for tests that are about another property of an action.
var aWait = &stagesv1.WaitAction{Duration: &metav1.Duration{Duration: time.Second}}

func TestValidateStages_RefusesInvalidWait(t *testing.T) {
	t.Parallel()
	target := &meta.NamespacedObjectKindReference{APIVersion: "v1", Kind: "ConfigMap", Name: "gate"}
	sites := map[string]func([]stagesv1.Action) *stagesv1.StageSet{
		"pre": func(a []stagesv1.Action) *stagesv1.StageSet {
			return stageSetWith(&stagesv1.StageActions{Pre: a})
		},
		"post": func(a []stagesv1.Action) *stagesv1.StageSet {
			return stageSetWith(&stagesv1.StageActions{Post: a})
		},
		"onFailure": func(a []stagesv1.Action) *stagesv1.StageSet {
			return stageSetWith(&stagesv1.StageActions{OnFailure: a})
		},
		"onRollback": func(a []stagesv1.Action) *stagesv1.StageSet {
			ss := stageSetWith(nil)
			ss.Spec.OnRollback = a
			return ss
		},
	}
	for site, build := range sites {
		for name, wait := range map[string]*stagesv1.WaitAction{
			"broken expr":         {Target: target, Expr: "status.((("},
			"expr without target": {Expr: "true"},
			"empty wait":          {},
		} {
			t.Run(name+" in "+site, func(t *testing.T) {
				t.Parallel()
				err := ValidateStages(build([]stagesv1.Action{{Name: "hold", Wait: wait}}))
				if err == nil || !strings.Contains(err.Error(), `"hold"`) || !strings.Contains(err.Error(), site) {
					t.Fatalf("err = %v, want one naming the action and %s", err, site)
				}
			})
		}
		t.Run("valid wait in "+site, func(t *testing.T) {
			t.Parallel()
			wait := &stagesv1.WaitAction{Duration: aWait.Duration, Target: target, Expr: "status.ready"}
			if err := ValidateStages(build([]stagesv1.Action{{Name: "hold", Wait: wait}})); err != nil {
				t.Fatalf("ValidateStages: %v", err)
			}
		})
	}
}

func TestValidateUpdate_StoredInvalidWaitCanBeSuspendedAndDeleted(t *testing.T) {
	t.Parallel()
	v := &StageSetValidator{}
	old := stageSetWith(&stagesv1.StageActions{Pre: []stagesv1.Action{{Name: "hold", Wait: &stagesv1.WaitAction{}}}})
	if err := ValidateSpec(old); err == nil {
		t.Fatal("the stored spec must be one that validation refuses")
	}

	suspended := old.DeepCopy()
	suspended.Spec.Suspend = true
	if _, err := v.ValidateUpdate(context.Background(), old, suspended); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	now := metav1.Now()
	deleting := old.DeepCopy()
	deleting.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(context.Background(), old, deleting); err != nil {
		t.Fatalf("finalizer removal while deleting: %v", err)
	}
}

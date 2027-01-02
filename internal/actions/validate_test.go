// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func TestValidateWait(t *testing.T) {
	t.Parallel()
	zero := &metav1.Duration{}
	second := &metav1.Duration{Duration: time.Second}
	tests := []struct {
		name    string
		wait    *stagesv1.WaitAction
		wantErr bool
	}{
		{"nil", nil, false},
		{"duration", &stagesv1.WaitAction{Duration: second}, false},
		{"zero duration", &stagesv1.WaitAction{Duration: zero}, false},
		{"duration with unused target and timeout", &stagesv1.WaitAction{Duration: second, Target: configMapTarget, Timeout: second}, false},
		{"expr with target", &stagesv1.WaitAction{Target: configMapTarget, Expr: readyExpr}, false},
		{"duration and expr", &stagesv1.WaitAction{Duration: second, Target: configMapTarget, Expr: readyExpr}, false},
		{"neither duration nor expr", &stagesv1.WaitAction{}, true},
		{"target and timeout only", &stagesv1.WaitAction{Target: configMapTarget, Timeout: second}, true},
		{"expr without target", &stagesv1.WaitAction{Expr: "true"}, true},
		{"duration and expr without target", &stagesv1.WaitAction{Duration: second, Expr: "true"}, true},
		{"broken expr", &stagesv1.WaitAction{Target: configMapTarget, Expr: "status.((("}, true},
		{"expr of a type other than bool", &stagesv1.WaitAction{Target: configMapTarget, Expr: "size(spec.items)"}, true},
		{"expr over the length limit", &stagesv1.WaitAction{Target: configMapTarget, Expr: "true" + strings.Repeat(" ", 509)}, true},
		{"expr over the depth limit", &stagesv1.WaitAction{Target: configMapTarget, Expr: strings.Repeat("(", 40) + "true" + strings.Repeat(")", 40)}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateWait(tc.wait); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

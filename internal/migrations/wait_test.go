// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package migrations

import (
	"strings"
	"testing"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func TestValidateLadder_RefusesInvalidWait(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]*stagesv1.WaitAction{
		"broken expr":         {Target: waitTarget, Expr: "status.((("},
		"expr without target": {Expr: "true"},
		"empty wait":          {},
	} {
		acts := []stagesv1.Action{{Name: "hold", Wait: wait}}
		for field, m := range map[string]stagesv1.Migration{
			"actions": {Name: "m", To: "2.0.0", Actions: acts},
			"down":    {Name: "m", To: "2.0.0", Down: acts},
		} {
			t.Run(name+" in "+field, func(t *testing.T) {
				t.Parallel()
				err := ValidateLadder([]stagesv1.Migration{m})
				if err == nil || !strings.Contains(err.Error(), field+` action "hold"`) {
					t.Fatalf("err = %v, want one naming the %s action", err, field)
				}
			})
		}
	}
}

// The limit counts both directions of all migrations together, and trips before
// anything is compiled: the expressions here are no valid CEL.
func TestValidateLadder_WaitExprLimit(t *testing.T) {
	t.Parallel()
	half := strings.Repeat("(", MaxWaitExprBytes/2)
	hold := func(expr string) []stagesv1.Action {
		return []stagesv1.Action{{Name: "hold", Wait: &stagesv1.WaitAction{Target: waitTarget, Expr: expr}}}
	}
	err := ValidateLadder([]stagesv1.Migration{
		{Name: "a", To: "2.0.0", Actions: hold(half)},
		{Name: "b", To: "3.0.0", Down: hold(half + "(")},
	})
	if err == nil || !strings.Contains(err.Error(), "exceeding the limit") {
		t.Fatalf("err = %v, want the wait.expr limit", err)
	}

	atLimit := "true" + strings.Repeat(" ", MaxWaitExprBytes-len("true"))
	if err := ValidateLadder([]stagesv1.Migration{{Name: "a", To: "2.0.0", Actions: hold(atLimit)}}); err != nil {
		t.Fatalf("a ladder at the limit must validate: %v", err)
	}
}

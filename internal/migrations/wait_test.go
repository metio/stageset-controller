// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package migrations

import (
	"fmt"
	"strings"
	"testing"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/celeval"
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

// The limit counts both directions of all migrations together.
func TestValidateLadder_WaitExprLimit(t *testing.T) {
	t.Parallel()
	pad := func(expr string) string {
		return expr + strings.Repeat(" ", celeval.MaxLimitedExprBytes-len(expr))
	}
	holds := func(n int) []stagesv1.Action {
		acts := make([]stagesv1.Action, n)
		for i := range acts {
			acts[i] = stagesv1.Action{
				Name: fmt.Sprintf("hold-%d", i),
				Wait: &stagesv1.WaitAction{Target: waitTarget, Expr: pad("true")},
			}
		}
		return acts
	}
	half := MaxWaitExprBytes / celeval.MaxLimitedExprBytes / 2
	ladder := []stagesv1.Migration{
		{Name: "a", To: "2.0.0", Actions: holds(half)},
		{Name: "b", To: "3.0.0", Down: holds(half)},
	}
	// == on a dyn field is what makes an expression costly to type-check.
	ladder[0].Actions[0].Wait.Expr = pad(strings.TrimSuffix(strings.Repeat("spec.a==1||", 46), "||"))
	if n := waitExprBytes(ladder); n != MaxWaitExprBytes {
		t.Fatalf("ladder holds %d bytes, want exactly %d", n, MaxWaitExprBytes)
	}
	if err := ValidateLadder(ladder); err != nil {
		t.Fatalf("a ladder at the limit must validate: %v", err)
	}

	// The first expression is broken, so the ladder's own message shows that the
	// sum is checked before anything is compiled.
	ladder[0].Actions[0].Wait.Expr = pad("(")
	ladder[1].Down = append(ladder[1].Down, stagesv1.Action{
		Name: "one-more", Wait: &stagesv1.WaitAction{Target: waitTarget, Expr: "1"},
	})
	err := ValidateLadder(ladder)
	want := fmt.Sprintf("migration ladder has %d bytes of wait.expr", MaxWaitExprBytes+1)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want one containing %q", err, want)
	}
}

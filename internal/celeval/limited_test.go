// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package celeval

import (
	"strings"
	"testing"
)

// joined repeats term, joined by ||, as often as fits into limit bytes.
func joined(term string, limit int) string {
	n := (limit + len("||")) / (len(term) + len("||"))
	return strings.TrimSuffix(strings.Repeat(term+"||", n), "||")
}

func TestCompileLimited(t *testing.T) {
	t.Parallel()
	pad := func(n int) string { return "true" + strings.Repeat(" ", n-len("true")) }
	tests := []struct {
		name    string
		expr    string
		wantErr string // substring; empty when the expression compiles
	}{
		{"comparison", "status.availableReplicas >= 3", ""},
		{"condition", "status.conditions.exists(c, c.type == 'Ready' && c.status == 'True')", ""},
		{"condition filter", "status.conditions.filter(c, c.type == 'Ready').all(c, c.status == 'True')", ""},
		{"guarded condition", "has(status.observedGeneration) && status.observedGeneration == metadata.generation && " +
			"has(status.conditions) && status.conditions.exists(c, c.type == 'Ready' && c.status == 'True')", ""},
		{"at the length limit", pad(MaxLimitedExprBytes), ""},
		{"equality on a dyn field", joined("spec.a==1", MaxLimitedExprBytes), ""},
		{"empty list literals", joined("[].map(x,x)==[]", MaxLimitedExprBytes), ""},
		{"over the length limit", pad(MaxLimitedExprBytes + 1), "513 bytes, exceeding the limit of 512"},
		{"nested brackets", "size(" + strings.Repeat("[", 40) + strings.Repeat("]", 40) + ") == 1", "recursion limit exceeded"},
		{"nested parentheses", strings.Repeat("(", 40) + "true" + strings.Repeat(")", 40), "recursion limit exceeded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := CompileLimited(tc.expr)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CompileLimited: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// An oversized expression must not reach the StageSet's status message.
func TestCompileLimited_LengthErrorOmitsExpression(t *testing.T) {
	t.Parallel()
	_, err := CompileLimited(strings.Repeat("z", MaxLimitedExprBytes+1))
	if err == nil || strings.Contains(err.Error(), "zzz") {
		t.Fatalf("err = %v, want one without the expression", err)
	}
}

func TestCompile_HasNoLimits(t *testing.T) {
	t.Parallel()
	for name, expr := range map[string]string{
		"length": "true" + strings.Repeat(" ", MaxLimitedExprBytes),
		"depth":  strings.Repeat("(", 40) + "true" + strings.Repeat(")", 40),
	} {
		if _, err := Compile(expr); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

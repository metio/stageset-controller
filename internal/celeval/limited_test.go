// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package celeval

import (
	"strings"
	"testing"
	"unicode/utf8"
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
		{"parentheses at the depth limit", strings.Repeat("(", 15) + "true" + strings.Repeat(")", 15), ""},
		{"parentheses over the depth limit", strings.Repeat("(", 16) + "true" + strings.Repeat(")", 16), "recursion"},
		{"field selections at the depth limit", "spec" + strings.Repeat(".a", 15) + "==1", ""},
		{"field selections over the depth limit", "spec" + strings.Repeat(".a", 16) + "==1", "recursion"},
		{"sum at the depth limit", "1" + strings.Repeat("+1", 15) + "==16", ""},
		{"sum over the depth limit", "1" + strings.Repeat("+1", 16) + "==17", "recursion"},
		{"nested brackets", "size(" + strings.Repeat("[", 40) + strings.Repeat("]", 40) + ") == 1", "recursion"},
		{"nested parentheses", strings.Repeat("(", 40) + "true" + strings.Repeat(")", 40), "recursion"},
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

// cel-go reports every undeclared reference with the source line, and a type
// mismatch with the whole inferred type; both must fit a condition message.
func TestCompileLimited_ErrorIsCapped(t *testing.T) {
	t.Parallel()
	for name, expr := range map[string]string{
		"many issues": joined("a", MaxLimitedExprBytes),
		"large type":  "[1]" + strings.Repeat(".map(a,{a:a})", 5) + strings.Repeat(" ", 300),
	} {
		_, err := CompileLimited(expr)
		if err == nil {
			t.Errorf("%s: must be refused", name)
			continue
		}
		msg := err.Error()
		if len(msg) > maxLimitedErrorBytes || !utf8.ValidString(msg) {
			t.Errorf("%s: %d bytes, valid UTF-8 %t; want at most %d valid bytes", name, len(msg), utf8.ValidString(msg), maxLimitedErrorBytes)
		}
		if !strings.HasPrefix(msg, "compile CEL") && !strings.HasPrefix(msg, "CEL ") {
			t.Errorf("%s: the cut must keep the start of the message: %.80s", name, msg)
		}
	}
}

// The message quotes the expression twice, so each space moves the cut by two
// bytes, and three shifts reach every offset within a three-byte character.
func TestCompileLimited_ErrorCutKeepsValidUTF8(t *testing.T) {
	t.Parallel()
	expr := "a=='" + strings.Repeat("€", 166) + "'"
	for shift := range 3 {
		_, err := CompileLimited(strings.Repeat(" ", shift) + expr)
		if err == nil {
			t.Fatalf("shift %d: must be refused", shift)
		}
		msg := err.Error()
		if !strings.HasSuffix(msg, "(truncated)") {
			t.Fatalf("shift %d: the message must be long enough to be cut: %s", shift, msg)
		}
		if len(msg) > maxLimitedErrorBytes || !utf8.ValidString(msg) {
			t.Errorf("shift %d: %d bytes, valid UTF-8 %t", shift, len(msg), utf8.ValidString(msg))
		}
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

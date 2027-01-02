// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

// Package celeval compiles and evaluates boolean CEL expressions over a
// Kubernetes object's unstructured content. Expressions reference the object's
// top-level fields directly (apiVersion, kind, metadata, spec, status) — the
// same shape kustomize-controller's healthCheckExprs use — so users copy
// expressions verbatim.
package celeval

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"
)

// maxEvalCost bounds the runtime cost of a single CEL evaluation so a crafted
// or remote-authored expression (a migration wait.expr can come from a sourced
// ladder) cannot pin a CPU — the interpreter aborts with an error once the
// accumulated cost crosses this budget, and the poller treats that as "not
// satisfied" rather than running unbounded. The ceiling matches the order of
// magnitude Kubernetes uses for its own per-call CEL budgets; a health-style
// expression over one object's status is far below it in normal use.
const maxEvalCost uint64 = 10_000_000

// The limits of CompileLimited. They refuse long and deeply nested expressions, and
// leave room for the conditions users write. They do not bound the CPU a compile
// costs: the type checker copies the type of an expression, and a chain of macros
// can multiply the size of that type with every step of a few bytes.
const (
	// MaxLimitedExprBytes is the longest expression CompileLimited accepts.
	MaxLimitedExprBytes = 512
	// maxLimitedExprDepth is the deepest nesting, as the CEL parser counts it.
	maxLimitedExprDepth = 16
	// maxLimitedErrorBytes caps the error text. cel-go repeats the expression and
	// its inferred type per issue, tens of kilobytes for a short expression, while
	// a status condition message holds at most 32768 characters.
	maxLimitedErrorBytes = 1024
)

// Program is a compiled boolean CEL expression.
type Program struct {
	program cel.Program
}

// Compile builds a Program from a CEL expression. The expression must evaluate
// to a bool.
func Compile(expr string) (*Program, error) {
	return compileWithCost(expr, maxEvalCost)
}

// CompileLimited is Compile with a limit on the length and the nesting of the
// expression, and on the length of the error. An expression within the limits can
// still be expensive to compile.
func CompileLimited(expr string) (*Program, error) {
	if len(expr) > MaxLimitedExprBytes {
		return nil, fmt.Errorf("CEL expression has %d bytes, exceeding the limit of %d", len(expr), MaxLimitedExprBytes)
	}
	program, err := compileWithCost(expr, maxEvalCost, cel.ParserRecursionLimit(maxLimitedExprDepth))
	if err != nil && len(err.Error()) > maxLimitedErrorBytes {
		const mark = "… (truncated)"
		// The cut may split a multi-byte character, which is dropped.
		return nil, errors.New(strings.ToValidUTF8(err.Error()[:maxLimitedErrorBytes-len(mark)], "") + mark)
	}
	return program, err
}

// compileWithCost is Compile with an explicit cost ceiling. Tests use a small
// ceiling so the cost-limit path can be exercised without running an expression
// up to the production budget (which is slow, especially under -race).
func compileWithCost(expr string, costLimit uint64, opts ...cel.EnvOption) (*Program, error) {
	env, err := cel.NewEnv(append([]cel.EnvOption{
		cel.Variable("apiVersion", cel.StringType),
		cel.Variable("kind", cel.StringType),
		cel.Variable("metadata", cel.DynType),
		cel.Variable("spec", cel.DynType),
		cel.Variable("status", cel.DynType),
	}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("cel env: %w", err)
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("compile CEL %q: %w", expr, iss.Err())
	}
	// Reject an expression whose static result type is a concrete non-bool (e.g.
	// `size(spec.items)` or `status.phase`): EvalBool would only fail at runtime,
	// which pollers read as "not satisfied yet", so a fat-fingered wait condition
	// would silently time out instead of erroring. bool is obviously fine; dyn is
	// allowed because spec/status are dyn-typed, so a bare bool field access
	// (`status.ready`) is statically dyn and resolves at eval time.
	if k := ast.OutputType().String(); k != "bool" && k != "dyn" {
		return nil, fmt.Errorf("CEL %q must evaluate to bool, but its result type is %s", expr, k)
	}
	program, err := env.Program(ast, cel.CostLimit(costLimit))
	if err != nil {
		return nil, fmt.Errorf("build CEL program: %w", err)
	}
	return &Program{program: program}, nil
}

// EvalBool evaluates the program against an object's unstructured content. A
// missing top-level field is presented as an empty map so an expression that
// dereferences, say, a not-yet-populated status returns an evaluation error
// (which pollers treat as "not satisfied yet") rather than panicking.
func (p *Program) EvalBool(obj map[string]any) (bool, error) {
	out, _, err := p.program.Eval(map[string]any{
		"apiVersion": asString(obj["apiVersion"]),
		"kind":       asString(obj["kind"]),
		"metadata":   asMap(obj["metadata"]),
		"spec":       asMap(obj["spec"]),
		"status":     asMap(obj["status"]),
	})
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("CEL expression returned %T, want bool", out.Value())
	}
	return b, nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

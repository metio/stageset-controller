// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package actions

import (
	"errors"
	"fmt"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/celeval"
)

// ValidateWait checks that a wait has something to wait for: a duration, an
// expr, or both, where an expr needs a target and must compile within the limits of
// celeval.CompileLimited. Admission, the
// migration-ladder checks and the executor share it, so a wait that is admitted
// is one the executor accepts. A nil wait is valid.
func ValidateWait(w *stagesv1.WaitAction) error {
	if w == nil {
		return nil
	}
	if w.Expr == "" {
		if w.Duration == nil {
			return errors.New("wait sets neither duration nor expr; at least one is required")
		}
		return nil
	}
	if w.Target == nil {
		return errors.New("wait with an expr requires a target")
	}
	if _, err := celeval.CompileLimited(w.Expr); err != nil {
		return fmt.Errorf("wait.expr: %w", err)
	}
	return nil
}

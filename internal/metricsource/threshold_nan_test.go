// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package metricsource

import (
	"testing"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func TestThresholdSatisfiedRefusesFailOpenBounds(t *testing.T) {
	nan, lo, hi := "NaN", "10", "5"
	for _, th := range []stagesv1.Threshold{
		{Max: &nan},
		{Min: &nan},
		{Min: &lo, Max: &hi},
	} {
		if ok, err := ThresholdSatisfied(th, 1e9); err == nil {
			t.Fatalf("ThresholdSatisfied(%+v, 1e9) = %v, nil; want an error", th, ok)
		}
	}
}

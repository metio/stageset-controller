// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"testing"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func strp(s string) *string { return &s }

func TestValidateThresholdRejectsFailOpenAndUnsatisfiableBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		th      stagesv1.Threshold
		wantErr bool
	}{
		{"empty", stagesv1.Threshold{}, true},
		{"max NaN", stagesv1.Threshold{Max: strp("NaN")}, true},
		{"min NaN", stagesv1.Threshold{Min: strp("nan")}, true},
		{"max Inf", stagesv1.Threshold{Max: strp("+Inf")}, true},
		{"min -Inf", stagesv1.Threshold{Min: strp("-Inf")}, true},
		{"not a number", stagesv1.Threshold{Max: strp("abc")}, true},
		{"min greater than max", stagesv1.Threshold{Min: strp("10"), Max: strp("5")}, true},
		{"min equals max", stagesv1.Threshold{Min: strp("5"), Max: strp("5")}, false},
		{"max only", stagesv1.Threshold{Max: strp("0.01")}, false},
		{"min only", stagesv1.Threshold{Min: strp("0.99")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateThreshold("threshold", tc.th); (err != nil) != tc.wantErr {
				t.Fatalf("validateThreshold(%+v) err = %v, wantErr %v", tc.th, err, tc.wantErr)
			}
		})
	}
}

func validFleetRollout() *stagesv1.FleetRollout {
	return &stagesv1.FleetRollout{
		Spec: stagesv1.FleetRolloutSpec{
			Waves: []stagesv1.FleetWave{{
				Name: "canary",
				Gate: &stagesv1.FleetWaveGate{
					Source:    okSource(),
					Threshold: stagesv1.Threshold{Max: strp("0.01")},
				},
			}},
		},
	}
}

func TestValidateFleetRolloutWaveGate(t *testing.T) {
	if err := ValidateFleetRollout(validFleetRollout()); err != nil {
		t.Fatalf("valid FleetRollout rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(g *stagesv1.FleetWaveGate)
	}{
		{"empty threshold", func(g *stagesv1.FleetWaveGate) { g.Threshold = stagesv1.Threshold{} }},
		{"non-numeric max", func(g *stagesv1.FleetWaveGate) { g.Threshold.Max = strp("abc") }},
		{"NaN max", func(g *stagesv1.FleetWaveGate) { g.Threshold.Max = strp("NaN") }},
		{"min greater than max", func(g *stagesv1.FleetWaveGate) { g.Threshold = stagesv1.Threshold{Min: strp("10"), Max: strp("5")} }},
		{"no provider", func(g *stagesv1.FleetWaveGate) { g.Source = stagesv1.MetricSource{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := validFleetRollout()
			tc.mutate(fr.Spec.Waves[0].Gate)
			if err := ValidateFleetRollout(fr); err == nil {
				t.Fatal("ValidateFleetRollout accepted an invalid wave gate")
			}
		})
	}
}

func TestValidatePromotionRejectsNaNAndInvertedAnalysisThreshold(t *testing.T) {
	for _, th := range []stagesv1.Threshold{
		{Max: strp("NaN")},
		{Min: strp("10"), Max: strp("5")},
	} {
		ss := &stagesv1.StageSet{}
		ss.Spec.Stages = []stagesv1.Stage{{Name: "staging", Promotion: &stagesv1.StagePromotion{Analysis: &stagesv1.PromotionAnalysis{
			Checks: []stagesv1.AnalysisCheck{{Name: "err", Source: okSource(), Threshold: th}},
		}}}}
		if err := validatePromotion(ss); err == nil {
			t.Fatalf("validatePromotion accepted analysis threshold %+v", th)
		}
	}
}

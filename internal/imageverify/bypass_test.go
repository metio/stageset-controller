// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package imageverify

import (
	"errors"
	"strings"
	"testing"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

func TestBypass(t *testing.T) {
	recorded := &stagesv1.ImageVerificationBypass{
		Reason: "INC-1",
		Stages: []stagesv1.BypassedStageArtifact{{Stage: "a", Digest: "sha256:1"}, {Stage: "empty"}},
	}
	for name, tc := range map[string]struct {
		annotation    string
		record        *stagesv1.ImageVerificationBypass
		stage, digest string
		pending       bool
		covers        bool
		explained     bool
	}{
		"no annotation, no record":       {stage: "a", digest: "sha256:1"},
		"no annotation":                  {record: recorded, stage: "a", digest: "sha256:1"},
		"value not recorded":             {annotation: "INC-1", stage: "a", digest: "sha256:1", pending: true},
		"another value recorded":         {annotation: "INC-2", record: recorded, stage: "a", digest: "sha256:1", pending: true},
		"recorded digest":                {annotation: "INC-1", record: recorded, stage: "a", digest: "sha256:1", covers: true, explained: true},
		"another digest":                 {annotation: "INC-1", record: recorded, stage: "a", digest: "sha256:2", explained: true},
		"stage missing from the record":  {annotation: "INC-1", record: recorded, stage: "b", digest: "sha256:1", explained: true},
		"empty digest":                   {annotation: "INC-1", record: recorded, stage: "a", explained: true},
		"empty digest, recorded as such": {annotation: "INC-1", record: recorded, stage: "empty", explained: true},
	} {
		t.Run(name, func(t *testing.T) {
			ss := &stagesv1.StageSet{}
			if tc.annotation != "" {
				ss.Annotations = map[string]string{SkipAnnotation: tc.annotation}
			}
			ss.Status.ImageVerificationBypass = tc.record

			if got := BypassPending(ss); got != tc.pending {
				t.Errorf("BypassPending = %v, want %v", got, tc.pending)
			}
			if got := BypassCovers(ss, tc.stage, tc.digest); got != tc.covers {
				t.Errorf("BypassCovers = %v, want %v", got, tc.covers)
			}
			cause := errors.New("no signature")
			err := ExplainSpentBypass(ss, cause)
			if !errors.Is(err, cause) {
				t.Errorf("ExplainSpentBypass lost the cause: %v", err)
			}
			if got := strings.Contains(err.Error(), "already used for other artifacts"); got != tc.explained {
				t.Errorf("explained = %v, want %v: %v", got, tc.explained, err)
			}
			if err := ExplainSpentBypass(ss, nil); err != nil {
				t.Errorf("ExplainSpentBypass(nil) = %v, want nil", err)
			}
		})
	}
}

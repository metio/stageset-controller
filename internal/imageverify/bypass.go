// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package imageverify

import (
	"fmt"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// BypassPending reports whether the break-glass annotation carries a value the
// controller has not recorded in status.imageVerificationBypass.
func BypassPending(ss *stagesv1.StageSet) bool {
	return ss.Annotations[SkipAnnotation] != "" && !bypassRecorded(ss)
}

// BypassCovers reports whether the break-glass annotation still carries the
// recorded value and the record holds this artifact digest for this stage. An
// empty digest identifies no artifact and is never covered.
func BypassCovers(ss *stagesv1.StageSet, stage, digest string) bool {
	if digest == "" || !bypassRecorded(ss) {
		return false
	}
	for _, s := range ss.Status.ImageVerificationBypass.Stages {
		if s.Stage == stage {
			return s.Digest == digest
		}
	}
	return false
}

// ExplainSpentBypass adds to a verification error that the break-glass annotation
// is set but its value covers other artifacts, so an operator does not read the
// refusal as the annotation being ignored. The error stays wrapped; it comes back
// unchanged when it is nil or the annotation carries no recorded value.
func ExplainSpentBypass(ss *stagesv1.StageSet, err error) error {
	if err == nil || !bypassRecorded(ss) {
		return err
	}
	return fmt.Errorf("%w; annotation %s is set, but its value was already used for other artifacts; set a new value and request a reconcile to bypass verification again", err, SkipAnnotation)
}

// bypassRecorded reports whether the annotation carries the recorded value.
func bypassRecorded(ss *stagesv1.StageSet) bool {
	value := ss.Annotations[SkipAnnotation]
	return value != "" && ss.Status.ImageVerificationBypass != nil && ss.Status.ImageVerificationBypass.Reason == value
}

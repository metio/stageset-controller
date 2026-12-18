// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package controller

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// +kubebuilder:webhook:path=/validate-stages-metio-wtf-v1-fleetrollout,mutating=false,failurePolicy=fail,sideEffects=None,groups=stages.metio.wtf,resources=fleetrollouts,verbs=create;update,versions=v1,name=vfleetrollout.stages.metio.wtf,admissionReviewVersions=v1

// FleetRolloutValidator is the validating admission webhook for FleetRollout. It
// rejects a wave gate the reconciler cannot judge: a gate whose threshold passes
// every value would open every wave whatever the metric says, and one whose
// source or bounds are malformed would hold its wave forever as if the metric
// were down.
type FleetRolloutValidator struct{}

var _ admission.Validator[*stagesv1.FleetRollout] = &FleetRolloutValidator{}

// ValidateCreate validates a new FleetRollout.
func (v *FleetRolloutValidator) ValidateCreate(_ context.Context, fr *stagesv1.FleetRollout) (admission.Warnings, error) {
	return nil, ValidateFleetRollout(fr)
}

// ValidateUpdate validates an updated FleetRollout. An object being deleted is
// let through so its finalizer can still be removed.
func (v *FleetRolloutValidator) ValidateUpdate(_ context.Context, _, newObj *stagesv1.FleetRollout) (admission.Warnings, error) {
	if !newObj.GetDeletionTimestamp().IsZero() {
		return nil, nil
	}
	return nil, ValidateFleetRollout(newObj)
}

// ValidateDelete is a no-op; removing a rollout is always allowed.
func (v *FleetRolloutValidator) ValidateDelete(_ context.Context, _ *stagesv1.FleetRollout) (admission.Warnings, error) {
	return nil, nil
}

// SetupWebhookWithManager registers the validating webhook on the manager's
// webhook server.
func (v *FleetRolloutValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &stagesv1.FleetRollout{}).
		WithValidator(v).
		Complete()
}

// ValidateFleetRollout checks every wave gate with the same source and threshold
// rules the StageSet webhook applies to analysis checks.
func ValidateFleetRollout(fr *stagesv1.FleetRollout) error {
	for i := range fr.Spec.Waves {
		w := &fr.Spec.Waves[i]
		if w.Gate == nil {
			continue
		}
		where := fmt.Sprintf("wave %q gate", w.Name)
		if err := validateMetricSource(where+".source", w.Gate.Source); err != nil {
			return err
		}
		if err := validateThreshold(where+".threshold", w.Gate.Threshold); err != nil {
			return err
		}
	}
	return nil
}

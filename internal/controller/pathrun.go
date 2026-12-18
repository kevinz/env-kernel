package controller

import (
	"errors"
	"fmt"
	"reflect"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/gate"
)

var ErrImmutableSpec = errors.New("PathRun spec is immutable after creation")

func ValidatePathRunSpec(spec v1alpha1.PathRunSpec) error {
	if spec.GoldenPathRef.Name == "" {
		return errors.New("goldenPathRef.name is required")
	}
	if spec.AgentRef.Name == "" {
		return errors.New("agentRef.name is required")
	}
	if spec.TargetRef.Name == "" {
		return errors.New("targetRef.name is required")
	}
	if spec.DedupeKey == "" {
		return errors.New("dedupeKey is required")
	}
	if spec.Pinned.GoldenPathDigest == "" || spec.Pinned.PolicyDigest == "" {
		return errors.New("golden path and policy digests must be pinned")
	}
	return nil
}

func ValidatePathRunUpdate(oldSpec, newSpec v1alpha1.PathRunSpec) error {
	// Suspend is the only mutable spec field in M1. Input correction creates a
	// new PathRun that supersedes the old one.
	oldSpec.Suspended = newSpec.Suspended
	if !reflect.DeepEqual(oldSpec, newSpec) {
		return ErrImmutableSpec
	}
	return nil
}

// ReconcileMock advances a PathRun through the M1 semantic skeleton. Temporal
// replaces this in-memory progression in M2; the phase contract stays.
func ReconcileMock(spec v1alpha1.PathRunSpec, status v1alpha1.PathRunStatus, risk v1alpha1.RiskLevel, environment string) (v1alpha1.PathRunStatus, gate.Result, error) {
	if err := ValidatePathRunSpec(spec); err != nil {
		return status, gate.Result{}, err
	}
	if status.Phase.Terminal() {
		return status, gate.Result{}, fmt.Errorf("PathRun is terminal: %s", status.Phase)
	}
	if spec.Suspended {
		status.Phase = v1alpha1.PathRunPending
		status.CurrentStep = "Suspended"
		return status, gate.Result{}, nil
	}
	if status.Phase == "" || status.Phase == v1alpha1.PathRunPending {
		status.Phase = v1alpha1.PathRunRunning
		status.CurrentStep = "AgentProposal"
		status.WorkflowID = "pathrun-mock"
		return status, gate.Result{}, nil
	}

	result := gate.Evaluate(gate.Input{
		Risk:             risk,
		Environment:      environment,
		ProposalComplete: true,
		FilesChanged:     1,
	})
	switch result.Decision {
	case gate.Allow:
		status.Phase = v1alpha1.PathRunSucceeded
		status.CurrentStep = "EvidenceSealed"
	case gate.RequireApproval:
		status.Phase = v1alpha1.PathRunWaitingApproval
		status.CurrentStep = "Approval"
	case gate.Deny, gate.RejectWithFeedback:
		status.Phase = v1alpha1.PathRunFailed
		status.CurrentStep = "Gate"
	}
	return status, result, nil
}

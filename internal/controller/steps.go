package controller

import (
	"errors"
	"fmt"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

type resolvedReadStep struct {
	StepName string
	Tool     string
	Adapter  *v1alpha1.ToolAdapter
	Grant    *v1alpha1.ToolGrant
}

type parsedSteps struct {
	ReadSteps     []v1alpha1.GoldenPathStep
	ToolStep      *v1alpha1.GoldenPathStep
	HasApproval   bool
	HasVerify     bool
	HasCompensate bool
}

func stepErr(reason, format string, args ...any) error {
	return &refLookupError{step: "StepValidation", reason: reason, err: fmt.Errorf(format, args...)}
}

// validateGoldenPathSteps enforces static rules 1-11 and identifier syntax on
// GoldenPath.spec.steps by delegating to contract.ValidateSteps.
// Allowed grammar: ReadTool{0,4} Agent Gate [Approval] Tool [Verify [Compensate]]
// or ReadTool{0,4} Agent Gate. Fails closed with no fallback.
func validateGoldenPathSteps(pathName string, steps []v1alpha1.GoldenPathStep) (parsedSteps, error) {
	specs := make([]contract.StepSpec, len(steps))
	for i, s := range steps {
		specs[i] = contract.StepSpec{Name: s.Name, Type: string(s.Type), Ref: s.Ref}
	}
	if err := contract.ValidateSteps(specs); err != nil {
		var sve *contract.StepValidationError
		if errors.As(err, &sve) {
			return parsedSteps{}, stepErr(sve.Reason, "goldenPath %q: %s", pathName, sve.Message)
		}
		return parsedSteps{}, stepErr(contract.ReasonStepOrderInvalid, "goldenPath %q: %v", pathName, err)
	}
	var out parsedSteps
	for _, s := range steps {
		switch s.Type {
		case v1alpha1.StepReadTool:
			out.ReadSteps = append(out.ReadSteps, s)
		case v1alpha1.StepTool:
			cp := s
			out.ToolStep = &cp
		case v1alpha1.StepApproval:
			out.HasApproval = true
		case v1alpha1.StepVerify:
			out.HasVerify = true
		case v1alpha1.StepCompensate:
			out.HasCompensate = true
		}
	}
	return out, nil
}

func lookupToolAdapter(adapters []v1alpha1.ToolAdapter, namespace, ref string) (*v1alpha1.ToolAdapter, error) {
	var matches []*v1alpha1.ToolAdapter
	for i := range adapters {
		if adapters[i].Name == ref || adapters[i].Spec.Tool == ref {
			matches = append(matches, &adapters[i])
		}
	}
	switch len(matches) {
	case 0:
		return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterNotFound",
			err: fmt.Errorf("no ToolAdapter registered for tool %q in Project namespace %q", ref, namespace)}
	case 1:
		a := matches[0]
		if a.Spec.Tool == "" || a.Spec.TaskQueue == "" {
			return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterInvalid",
				err: fmt.Errorf("toolAdapter %q must declare spec.tool and spec.taskQueue", a.Name)}
		}
		return a, nil
	default:
		return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterAmbiguous",
			err: fmt.Errorf("%d ToolAdapters match tool %q in Project namespace %q", len(matches), ref, namespace)}
	}
}

func validateReadToolAdapter(a *v1alpha1.ToolAdapter) error {
	if a.Spec.Read == nil || !a.Spec.Read.Supported {
		return &refLookupError{step: "ToolAdapterLookup", reason: "ReadCapabilityUnsupported",
			err: fmt.Errorf("toolAdapter %q does not declare spec.read.supported=true", a.Name)}
	}
	if a.Spec.Credential != nil && a.Spec.Credential.Required {
		return &refLookupError{step: "ToolAdapterLookup", reason: "ReadToolCredentialUnsupported",
			err: fmt.Errorf("toolAdapter %q requires credentials, unsupported for ReadTool", a.Name)}
	}
	return nil
}

// validateToolAdapterCapabilities fails closed before workflow start when the
// GoldenPath declares Verify/Compensate steps the ToolAdapter does not
// support, so a decorative Compensate step can never masquerade as rollback.
func validateToolAdapterCapabilities(a *v1alpha1.ToolAdapter, parsed parsedSteps) error {
	if parsed.HasVerify && !a.Spec.Verify.Supported {
		return &refLookupError{step: "ToolAdapterLookup", reason: "VerifyCapabilityUnsupported",
			err: fmt.Errorf("toolAdapter %q does not declare spec.verify.supported=true but GoldenPath declares a Verify step", a.Name)}
	}
	if parsed.HasCompensate && !a.Spec.Compensate.Supported {
		return &refLookupError{step: "ToolAdapterLookup", reason: "CompensateCapabilityUnsupported",
			err: fmt.Errorf("toolAdapter %q does not declare spec.compensate.supported=true but GoldenPath declares a Compensate step; remove the step or register a compensating adapter", a.Name)}
	}
	return nil
}

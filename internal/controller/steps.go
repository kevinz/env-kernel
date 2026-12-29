package controller

import (
	"fmt"
	"strings"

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
	ReadSteps   []v1alpha1.GoldenPathStep
	ToolStep    *v1alpha1.GoldenPathStep
	HasApproval bool
}

func stepErr(reason, format string, args ...any) error {
	return &refLookupError{step: "StepValidation", reason: reason, err: fmt.Errorf(format, args...)}
}

// validateGoldenPathSteps enforces static rules 1-11 on GoldenPath.spec.steps.
// Allowed grammar: ReadTool{0,4} Agent Gate [Approval] Tool [Verify [Compensate]]
// or ReadTool{0,4} Agent Gate. Fails closed with no fallback.
func validateGoldenPathSteps(pathName string, steps []v1alpha1.GoldenPathStep) (parsedSteps, error) {
	if len(steps) == 0 {
		return parsedSteps{}, stepErr("StepsEmpty", "goldenPath %q spec.steps must not be empty", pathName)
	}
	seen := make(map[string]struct{}, len(steps))
	counts := map[v1alpha1.StepType]int{}
	lastIdx := map[v1alpha1.StepType]int{}
	var readIdxs []int
	var out parsedSteps

	for i, s := range steps {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			return parsedSteps{}, stepErr("StepNameInvalid", "goldenPath %q step[%d] has empty name", pathName, i)
		}
		if _, dup := seen[name]; dup {
			return parsedSteps{}, stepErr("StepNameDuplicate", "goldenPath %q has duplicate step name %q", pathName, name)
		}
		seen[name] = struct{}{}
		hasRef := strings.TrimSpace(s.Ref) != ""

		switch s.Type {
		case v1alpha1.StepReadTool, v1alpha1.StepTool:
			if !hasRef {
				return parsedSteps{}, stepErr("StepRefInvalid", "goldenPath %q %s step %q must specify ref", pathName, s.Type, name)
			}
			if s.Type == v1alpha1.StepReadTool {
				readIdxs = append(readIdxs, i)
				out.ReadSteps = append(out.ReadSteps, s)
			} else {
				cp := s
				out.ToolStep = &cp
			}
		case v1alpha1.StepAgent, v1alpha1.StepGate, v1alpha1.StepApproval, v1alpha1.StepVerify, v1alpha1.StepCompensate:
			if hasRef {
				return parsedSteps{}, stepErr("StepRefInvalid", "goldenPath %q %s step %q must not specify ref", pathName, s.Type, name)
			}
		default:
			return parsedSteps{}, stepErr("StepTypeUnknown", "goldenPath %q step %q has unknown type %q", pathName, name, s.Type)
		}
		counts[s.Type]++
		lastIdx[s.Type] = i
	}

	agentN, gateN := counts[v1alpha1.StepAgent], counts[v1alpha1.StepGate]
	agentIdx, gateIdx := lastIdx[v1alpha1.StepAgent], lastIdx[v1alpha1.StepGate]
	if agentN != 1 || gateN != 1 || gateIdx != agentIdx+1 {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q must contain one Agent immediately followed by one Gate", pathName)
	}
	if len(readIdxs) > contract.MaxReadToolSteps {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q has %d ReadTool steps (max %d)", pathName, len(readIdxs), contract.MaxReadToolSteps)
	}
	for _, ri := range readIdxs {
		if ri >= agentIdx {
			return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q ReadTool step must appear before Agent", pathName)
		}
	}
	toolN, appN, verN, compN := counts[v1alpha1.StepTool], counts[v1alpha1.StepApproval], counts[v1alpha1.StepVerify], counts[v1alpha1.StepCompensate]
	toolIdx, appIdx, verIdx, compIdx := lastIdx[v1alpha1.StepTool], lastIdx[v1alpha1.StepApproval], lastIdx[v1alpha1.StepVerify], lastIdx[v1alpha1.StepCompensate]
	if toolN > 1 || (toolN == 1 && toolIdx <= gateIdx) {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q allows at most one Tool step after Gate", pathName)
	}
	if toolN == 0 && (appN > 0 || verN > 0 || compN > 0) {
		return parsedSteps{}, stepErr("StepRequiresTool", "goldenPath %q Approval/Verify/Compensate steps require a Tool step", pathName)
	}
	if appN > 1 || (appN == 1 && (appIdx != gateIdx+1 || toolIdx != appIdx+1)) {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q Approval must appear immediately between Gate and Tool", pathName)
	}
	if toolN == 1 && appN == 0 && toolIdx != gateIdx+1 {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q Tool must immediately follow Gate (or Approval)", pathName)
	}
	if verN > 1 || (verN == 1 && verIdx != toolIdx+1) {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q Verify must immediately follow Tool", pathName)
	}
	if compN > 1 || (compN == 1 && (verN == 0 || compIdx != verIdx+1)) {
		return parsedSteps{}, stepErr("StepOrderInvalid", "goldenPath %q Compensate must immediately follow Verify", pathName)
	}
	out.HasApproval = appN == 1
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

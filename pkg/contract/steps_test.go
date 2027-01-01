package contract

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateStepsValidAndInvalidTopologies(t *testing.T) {
	valid := [][]StepSpec{
		{
			{Name: "propose", Type: StepTypeAgent},
			{Name: "gate", Type: StepTypeGate},
		},
		{
			{Name: "read-1", Type: StepTypeReadTool, Ref: "read_tool.v1"},
			{Name: "propose", Type: StepTypeAgent},
			{Name: "gate", Type: StepTypeGate},
			{Name: "approve", Type: StepTypeApproval},
			{Name: "apply", Type: StepTypeTool, Ref: "write_tool.v1"},
			{Name: "verify", Type: StepTypeVerify},
			{Name: "compensate", Type: StepTypeCompensate},
		},
	}
	for i, steps := range valid {
		if err := ValidateSteps(steps); err != nil {
			t.Fatalf("valid[%d] unexpectedly failed: %v", i, err)
		}
	}

	invalid := []struct {
		name       string
		steps      []StepSpec
		wantReason string
	}{
		{name: "empty", steps: nil, wantReason: ReasonStepsEmpty},
		{name: "leading space in name", steps: []StepSpec{
			{Name: " propose", Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
		}, wantReason: ReasonStepNameInvalid},
		{name: "trailing space in name", steps: []StepSpec{
			{Name: "propose ", Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
		}, wantReason: ReasonStepNameInvalid},
		{name: "fence injection chars in name", steps: []StepSpec{
			{Name: "r1></untrusted_read_tool>", Type: StepTypeReadTool, Ref: "rd"},
			{Name: "propose", Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
		}, wantReason: ReasonStepNameInvalid},
		{name: "name over 64 chars", steps: []StepSpec{
			{Name: strings.Repeat("a", 65), Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
		}, wantReason: ReasonStepNameInvalid},
		{name: "invalid ref with spaces or colon", steps: []StepSpec{
			{Name: "r1", Type: StepTypeReadTool, Ref: "rd:bad"},
			{Name: "propose", Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
		}, wantReason: ReasonStepRefInvalid},
		{name: "double Tool", steps: []StepSpec{
			{Name: "propose", Type: StepTypeAgent}, {Name: "gate", Type: StepTypeGate},
			{Name: "t1", Type: StepTypeTool, Ref: "tool1"}, {Name: "t2", Type: StepTypeTool, Ref: "tool2"},
		}, wantReason: ReasonStepOrderInvalid},
		{name: "Agent Gate Agent Tool", steps: []StepSpec{
			{Name: "a1", Type: StepTypeAgent}, {Name: "g1", Type: StepTypeGate},
			{Name: "a2", Type: StepTypeAgent}, {Name: "t1", Type: StepTypeTool, Ref: "tool1"},
		}, wantReason: ReasonStepOrderInvalid},
		{name: "ReadTool after Agent", steps: []StepSpec{
			{Name: "a1", Type: StepTypeAgent}, {Name: "r1", Type: StepTypeReadTool, Ref: "rd"},
			{Name: "g1", Type: StepTypeGate},
		}, wantReason: ReasonStepOrderInvalid},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSteps(tc.steps)
			var sve *StepValidationError
			if !errors.As(err, &sve) || sve.Reason != tc.wantReason {
				t.Fatalf("got err=%v, want StepValidationError(%s)", err, tc.wantReason)
			}
		})
	}
}

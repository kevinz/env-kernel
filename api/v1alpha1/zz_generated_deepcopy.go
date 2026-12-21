package v1alpha1

import (
	"encoding/json"

	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyObject implementations use JSON round-tripping for the M1 skeleton.
// They will be replaced by controller-gen output when the API stabilises.
func deepCopyViaJSON(in, out any) {
	data, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		panic(err)
	}
}

func (in *AgentDefinition) DeepCopyObject() runtime.Object {
	out := &AgentDefinition{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *AgentDefinitionList) DeepCopyObject() runtime.Object {
	out := &AgentDefinitionList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *GoldenPath) DeepCopyObject() runtime.Object {
	out := &GoldenPath{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *GoldenPathList) DeepCopyObject() runtime.Object {
	out := &GoldenPathList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *PathRun) DeepCopyObject() runtime.Object {
	out := &PathRun{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *PathRunList) DeepCopyObject() runtime.Object {
	out := &PathRunList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *Trigger) DeepCopyObject() runtime.Object {
	out := &Trigger{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *TriggerList) DeepCopyObject() runtime.Object {
	out := &TriggerList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ToolGrant) DeepCopyObject() runtime.Object {
	out := &ToolGrant{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ToolGrantList) DeepCopyObject() runtime.Object {
	out := &ToolGrantList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ToolAdapter) DeepCopyObject() runtime.Object {
	out := &ToolAdapter{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ToolAdapterList) DeepCopyObject() runtime.Object {
	out := &ToolAdapterList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *Approval) DeepCopyObject() runtime.Object {
	out := &Approval{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ApprovalList) DeepCopyObject() runtime.Object {
	out := &ApprovalList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *EvidenceBundle) DeepCopyObject() runtime.Object {
	out := &EvidenceBundle{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *EvidenceBundleList) DeepCopyObject() runtime.Object {
	out := &EvidenceBundleList{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ResourceBinding) DeepCopyObject() runtime.Object {
	out := &ResourceBinding{}
	deepCopyViaJSON(in, out)
	return out
}
func (in *ResourceBindingList) DeepCopyObject() runtime.Object {
	out := &ResourceBindingList{}
	deepCopyViaJSON(in, out)
	return out
}

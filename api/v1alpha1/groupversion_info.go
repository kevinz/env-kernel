// +kubebuilder:object:generate=true
// +groupName=envkernel.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion  = schema.GroupVersion{Group: Group, Version: Version}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

func init() {
	SchemeBuilder.Register(
		&AgentDefinition{}, &AgentDefinitionList{},
		&GoldenPath{}, &GoldenPathList{},
		&PathRun{}, &PathRunList{},
		&Trigger{}, &TriggerList{},
		&ToolGrant{}, &ToolGrantList{},
		&ToolAdapter{}, &ToolAdapterList{},
		&Approval{}, &ApprovalList{},
		&EvidenceBundle{}, &EvidenceBundleList{},
		&ResourceBinding{}, &ResourceBindingList{},
	)
}

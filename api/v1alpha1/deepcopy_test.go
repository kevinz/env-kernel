package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPathRunDeepCopyIndependence(t *testing.T) {
	orig := &PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "payment-prod",
			Labels:      map[string]string{"env": "prod"},
			Annotations: map[string]string{"note": "initial"},
		},
		Spec: PathRunSpec{
			GoldenPathRef: ResourceRef{Kind: "GoldenPath", Name: "config-rollback"},
			AgentRef:      ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			TargetRef:     ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			DedupeKey:     "k1",
			Inputs:        map[string]string{"a": "1"},
			Pinned: &PinnedDefinitions{
				GoldenPathDigest: "sha256:gp-orig",
				PolicyDigest:     "sha256:pol-orig",
				SkillDigests:     []string{"sha256:s1"},
				ReadToolGrants:   []string{"read-config:read-grant@1"},
				PromptDigest:     "sha256:p1",
				AgentGeneration:  3,
			},
		},
		Status: PathRunStatus{
			Phase:          PathRunRunning,
			WorkflowID:     "wf-1",
			CurrentStep:    "Approval",
			ApprovalRef:    &ResourceRef{Kind: "Approval", Name: "app-1"},
			EvidenceRef:    &ResourceRef{Kind: "EvidenceBundle", Name: "ev-1"},
			ToolAdapterRef: &ResourceRef{Kind: "ToolAdapter", Name: "tad-1"},
			ToolTaskQueue:  "q-orig",
			Pinned: &PinnedDefinitions{
				GoldenPathDigest: "sha256:gp-locked",
				PolicyDigest:     "sha256:pol-locked",
				SkillDigests:     []string{"sha256:s-locked"},
			},
			Conditions: []Condition{{Type: "DigestLocked", Status: "True", Message: "orig"}},
		},
	}

	cp := orig.DeepCopyObject().(*PathRun)

	cp.Labels["env"] = "mutated"
	cp.Annotations["note"] = "mutated"
	cp.Spec.Inputs["a"] = "mutated"
	cp.Spec.Pinned.GoldenPathDigest = "mutated-gp"
	cp.Spec.Pinned.SkillDigests[0] = "mutated-skill"
	cp.Spec.Pinned.ReadToolGrants[0] = "mutated-read-grant"
	cp.Status.ApprovalRef.Name = "mutated-app"
	cp.Status.EvidenceRef.Name = "mutated-ev"
	cp.Status.ToolAdapterRef.Name = "mutated-tad"
	cp.Status.Pinned.GoldenPathDigest = "mutated-locked-gp"
	cp.Status.Pinned.SkillDigests[0] = "mutated-locked"
	cp.Status.Conditions[0].Message = "mutated"

	if orig.Labels["env"] != "prod" || orig.Annotations["note"] != "initial" {
		t.Fatalf("ObjectMeta mutated: labels=%v annotations=%v", orig.Labels, orig.Annotations)
	}
	if orig.Spec.Inputs["a"] != "1" {
		t.Fatalf("Spec.Inputs mutated: %v", orig.Spec.Inputs)
	}
	if orig.Spec.Pinned.GoldenPathDigest != "sha256:gp-orig" {
		t.Fatalf("Spec.Pinned pointer mutated: %+v", orig.Spec.Pinned)
	}
	if orig.Spec.Pinned.SkillDigests[0] != "sha256:s1" || orig.Spec.Pinned.ReadToolGrants[0] != "read-config:read-grant@1" {
		t.Fatalf("Spec.Pinned slices mutated: %+v", orig.Spec.Pinned)
	}
	if orig.Status.ApprovalRef.Name != "app-1" || orig.Status.EvidenceRef.Name != "ev-1" || orig.Status.ToolAdapterRef.Name != "tad-1" {
		t.Fatalf("Status refs mutated: approval=%+v evidence=%+v adapter=%+v", orig.Status.ApprovalRef, orig.Status.EvidenceRef, orig.Status.ToolAdapterRef)
	}
	if orig.Status.Pinned.GoldenPathDigest != "sha256:gp-locked" || orig.Status.Pinned.SkillDigests[0] != "sha256:s-locked" {
		t.Fatalf("Status.Pinned mutated: %+v", orig.Status.Pinned)
	}
	if orig.Status.Conditions[0].Message != "orig" {
		t.Fatalf("Status.Conditions mutated: %+v", orig.Status.Conditions)
	}

	var nilRun *PathRun
	if nilRun.DeepCopy() != nil {
		t.Fatal("expected nil DeepCopy for nil *PathRun")
	}
}

func TestToolAdapterDeepCopyIndependence(t *testing.T) {
	orig := &ToolAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "tool-1", Namespace: "payment-prod"},
		Spec: ToolAdapterSpec{
			Tool:        "tool-1",
			TaskQueue:   "q-1",
			Risk:        RiskHigh,
			Idempotency: "op-id",
			Config:      map[string]string{"threshold": "0.05"},
			Credential: &CredentialRequirement{
				Required:  true,
				BrokerRef: "vault-demo",
				Scopes:    []string{"repo:write"},
				MaxTTL:    "5m",
				Purpose:   "tool-apply",
			},
			InputSchemaRef:  &GitRef{Repository: "repo", Revision: "main", Path: "in.json"},
			OutputSchemaRef: &GitRef{Repository: "repo", Revision: "main", Path: "out.json"},
			DryRun:          CapabilityDeclaration{Supported: false},
			Verify:          CapabilityDeclaration{Supported: true, Activity: "Verify"},
			Compensate:      CapabilityDeclaration{Supported: true, Activity: "Compensate"},
		},
		Status: ToolAdapterStatus{
			Ready:      true,
			Conditions: []Condition{{Type: "Ready", Status: "True", Reason: "OK"}},
		},
	}

	cp := orig.DeepCopyObject().(*ToolAdapter)
	cp.Spec.Config["threshold"] = "999"
	cp.Spec.Credential.BrokerRef = "mutated-broker"
	cp.Spec.Credential.Scopes[0] = "mutated-scope"
	cp.Spec.InputSchemaRef.Path = "mutated-in.json"
	cp.Spec.OutputSchemaRef.Path = "mutated-out.json"
	cp.Status.Conditions[0].Reason = "MUTATED"

	if orig.Spec.Config["threshold"] != "0.05" {
		t.Fatalf("Spec.Config mutated: %v", orig.Spec.Config)
	}
	if orig.Spec.Credential.BrokerRef != "vault-demo" || orig.Spec.Credential.Scopes[0] != "repo:write" {
		t.Fatalf("Spec.Credential mutated: %+v", orig.Spec.Credential)
	}
	if orig.Spec.InputSchemaRef.Path != "in.json" || orig.Spec.OutputSchemaRef.Path != "out.json" {
		t.Fatalf("SchemaRef mutated: in=%+v out=%+v", orig.Spec.InputSchemaRef, orig.Spec.OutputSchemaRef)
	}
	if orig.Status.Conditions[0].Reason != "OK" {
		t.Fatalf("Status.Conditions mutated: %+v", orig.Status.Conditions)
	}
}

func TestOtherTypesAndListDeepCopyIndependence(t *testing.T) {
	agent := &AgentDefinition{
		Spec: AgentDefinitionSpec{
			ServiceAccount: "sa",
			MaxRisk:        RiskHigh,
			SkillRefs:      []GitRef{{Repository: "r", Revision: "main", Path: "s1"}},
			PromptRef:      &GitRef{Repository: "r", Revision: "main", Path: "p1"},
		},
	}
	agentCopy := agent.DeepCopy()
	agentCopy.Spec.SkillRefs[0].Path = "mutated"
	agentCopy.Spec.PromptRef.Path = "mutated"
	if agent.Spec.SkillRefs[0].Path != "s1" || agent.Spec.PromptRef.Path != "p1" {
		t.Fatalf("AgentDefinition mutated: %+v", agent.Spec)
	}

	gp := &GoldenPath{
		Spec: GoldenPathSpec{
			Steps:         []GoldenPathStep{{Name: "apply", Type: StepTool, Ref: "t1"}},
			AllowedInputs: []string{"incidentID"},
		},
	}
	gpCopy := gp.DeepCopy()
	gpCopy.Spec.Steps[0].Ref = "mutated"
	gpCopy.Spec.AllowedInputs[0] = "mutated"
	if gp.Spec.Steps[0].Ref != "t1" {
		t.Fatalf("GoldenPath mutated: %+v", gp.Spec)
	}
	if gp.Spec.AllowedInputs[0] != "incidentID" {
		t.Fatalf("GoldenPath AllowedInputs mutated: %+v", gp.Spec.AllowedInputs)
	}

	grant := &ToolGrant{
		Spec: ToolGrantSpec{
			Actions:        []string{"apply"},
			ToolAdapterRef: &ResourceRef{Kind: "ToolAdapter", Name: "t1"},
		},
	}
	grantCopy := grant.DeepCopy()
	grantCopy.Spec.Actions[0] = "mutated"
	grantCopy.Spec.ToolAdapterRef.Name = "mutated"
	if grant.Spec.Actions[0] != "apply" || grant.Spec.ToolAdapterRef.Name != "t1" {
		t.Fatalf("ToolGrant mutated: %+v", grant.Spec)
	}

	list := &PathRunList{
		Items: []PathRun{{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}},
	}
	listCopy := list.DeepCopyObject().(*PathRunList)
	listCopy.Items[0].Name = "mutated"
	if list.Items[0].Name != "p1" {
		t.Fatalf("PathRunList mutated: %+v", list.Items)
	}

	app := &Approval{
		ObjectMeta: metav1.ObjectMeta{Name: "app-1", Namespace: "payment-prod"},
		Spec: ApprovalSpec{
			PathRunRef:     ResourceRef{Kind: "PathRun", Name: "run-1"},
			Step:           "Approval",
			ProposalDigest: "sha256:prop",
			RequestedBy:    "alice",
			Decision:       ApprovalPending,
			ProposalPreview: &ProposalPreview{
				Target:         "config/app.yaml",
				Files:          []string{"config/app.yaml"},
				FilesTotal:     1,
				Summary:        "update",
				ContentPreview: "k: v\n",
				ContentBytes:   5,
			},
			PreviewDigest: "sha256:prev",
			ExpiresAt:     "2026-12-29T00:00:00Z",
		},
	}
	appCopy := app.DeepCopyObject().(*Approval)
	appCopy.Spec.ProposalPreview.Target = "mutated"
	appCopy.Spec.ProposalPreview.Files[0] = "mutated"
	if app.Spec.ProposalPreview.Target != "config/app.yaml" || app.Spec.ProposalPreview.Files[0] != "config/app.yaml" {
		t.Fatalf("Approval.Spec.ProposalPreview mutated: %+v", app.Spec.ProposalPreview)
	}

	rb := &ResourceBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-1", Namespace: "payment-prod", Generation: 2},
		Spec: ResourceBindingSpec{
			Form:      OwnershipBound,
			TargetRef: ResourceRef{Kind: "GitRepository", Name: "repo-1"},
			Risk:      RiskHigh,
		},
		Status: ResourceBindingStatus{
			Bound:              true,
			ObservedGeneration: 2,
			Conditions:         []Condition{{Type: "Bound", Status: "True"}},
		},
	}
	rbCopy := rb.DeepCopyObject().(*ResourceBinding)
	rbCopy.Status.Bound = false
	rbCopy.Status.ObservedGeneration = 99
	rbCopy.Status.Conditions[0].Status = "False"
	if !rb.Status.Bound || rb.Status.ObservedGeneration != 2 || rb.Status.Conditions[0].Status != "True" {
		t.Fatalf("ResourceBinding.Status mutated: %+v", rb.Status)
	}

	ev := &EvidenceBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "ev-1", Namespace: "payment-prod"},
		Spec:       EvidenceBundleSpec{PathRunRef: ResourceRef{Kind: "PathRun", Name: "run-1"}},
		Status: EvidenceBundleStatus{
			Sealed:     true,
			URI:        "/data/evidence/run-1.json",
			Digest:     "sha256:ev1",
			Conditions: []Condition{{Type: "Recorded", Status: "True", Reason: "OK"}},
		},
	}
	evList := &EvidenceBundleList{Items: []EvidenceBundle{*ev}}
	evListCopy := evList.DeepCopyObject().(*EvidenceBundleList)
	evListCopy.Items[0].Status.Conditions[0].Reason = "MUTATED"
	if evList.Items[0].Status.Conditions[0].Reason != "OK" {
		t.Fatalf("EvidenceBundleList mutated: %+v", evList.Items[0].Status)
	}
}

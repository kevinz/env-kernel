package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPathRunAdmissionPolicyStructure(t *testing.T) {
	path := filepath.Join("..", "..", "config", "admission", "pathrun-policy.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	docs := bytes.Split(raw, []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML/JSON documents in %s, got %d", path, len(docs))
	}

	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := json.Unmarshal(bytes.TrimSpace(docs[0]), &policy); err != nil {
		t.Fatalf("unmarshal ValidatingAdmissionPolicy: %v", err)
	}
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := json.Unmarshal(bytes.TrimSpace(docs[1]), &binding); err != nil {
		t.Fatalf("unmarshal ValidatingAdmissionPolicyBinding: %v", err)
	}

	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("expected failurePolicy=Fail, got %v", policy.Spec.FailurePolicy)
	}
	if policy.Spec.MatchConstraints == nil || len(policy.Spec.MatchConstraints.ResourceRules) != 1 {
		t.Fatalf("expected 1 resourceRule, got %+v", policy.Spec.MatchConstraints)
	}
	ops := map[admissionregistrationv1.OperationType]bool{}
	for _, op := range policy.Spec.MatchConstraints.ResourceRules[0].Operations {
		ops[op] = true
	}
	if !ops[admissionregistrationv1.Create] || !ops[admissionregistrationv1.Update] {
		t.Fatalf("expected operations to include CREATE and UPDATE, got %v", policy.Spec.MatchConstraints.ResourceRules[0].Operations)
	}

	if binding.Spec.MatchResources == nil || binding.Spec.MatchResources.NamespaceSelector == nil {
		t.Fatal("binding must declare matchResources.namespaceSelector")
	}
	sel := binding.Spec.MatchResources.NamespaceSelector
	if len(sel.MatchLabels) != 0 {
		t.Fatalf("expected empty matchLabels so all projects are covered, got %v", sel.MatchLabels)
	}
	foundExists := false
	for _, expr := range sel.MatchExpressions {
		if expr.Key == "envkernel.io/project" && expr.Operator == metav1.LabelSelectorOpExists {
			foundExists = true
		}
	}
	if !foundExists {
		t.Fatalf("expected namespaceSelector Exists envkernel.io/project, got %+v", sel.MatchExpressions)
	}

	hasRoutingRejection := false
	hasSubmittedByCreate := false
	hasSubmittedByImmutable := false
	hasDigestRequirement := false
	hasImmutableExceptSuspended := false
	hasSuspendedPendingOnly := false
	hasTerminalLock := false
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "toolTaskQueue") && strings.Contains(v.Expression, "inputs") {
			hasRoutingRejection = true
			for _, key := range platformReservedInputKeys {
				if !strings.Contains(v.Expression, "'"+key+"'") {
					t.Fatalf("inputs CEL rule missing platform-reserved key %q: %s", key, v.Expression)
				}
			}
			if !strings.Contains(v.Message, "inputs.toolTaskQueue/inputs.tool are not allowed") {
				t.Fatalf("inputs CEL message must retain legacy grep substring, got %q", v.Message)
			}
			if !strings.Contains(v.Message, "tool routing is resolved from the ToolAdapter registration") {
				t.Fatalf("inputs CEL message must retain up.sh grep substring, got %q", v.Message)
			}
		}
		if strings.Contains(v.Expression, "request.operation != 'CREATE'") &&
			strings.Contains(v.Expression, "envkernel.io/submitted-by") &&
			strings.Contains(v.Expression, "request.userInfo.username") &&
			strings.Contains(v.Message, "submitted-by") {
			hasSubmittedByCreate = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "envkernel.io/submitted-by") &&
			strings.Contains(v.Expression, "oldObject.metadata.annotations") {
			hasSubmittedByImmutable = true
		}
		if strings.Contains(v.Expression, "goldenPathDigest") {
			hasDigestRequirement = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") && strings.Contains(v.Expression, "k == 'suspended'") {
			hasImmutableExceptSuspended = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "oldObject.spec.suspended") &&
			strings.Contains(v.Expression, "has(oldObject.status)") &&
			strings.Contains(v.Expression, "'Pending'") &&
			strings.Contains(v.Message, "suspended") &&
			strings.Contains(v.Message, "Pending") {
			hasSuspendedPendingOnly = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "Succeeded") &&
			strings.Contains(v.Expression, "Failed") &&
			strings.Contains(v.Expression, "Cancelled") &&
			strings.Contains(v.Expression, "Superseded") &&
			strings.Contains(v.Expression, "object.spec == oldObject.spec") {
			hasTerminalLock = true
		}
	}
	if !hasRoutingRejection {
		t.Fatal("missing validation rejecting inputs.toolTaskQueue and platform-managed keys (ADR-0005 C1)")
	}
	if !hasSubmittedByCreate {
		t.Fatal("missing CREATE validation verifying envkernel.io/submitted-by against request.userInfo.username")
	}
	if !hasSubmittedByImmutable {
		t.Fatal("missing UPDATE validation enforcing envkernel.io/submitted-by immutability")
	}
	if hasDigestRequirement {
		t.Fatal("admission must not require submitter pinned digests; controller locks them (ADR-0005 C2)")
	}
	if !hasImmutableExceptSuspended {
		t.Fatal("missing UPDATE validation enforcing spec immutability except suspended")
	}
	if !hasSuspendedPendingOnly {
		t.Fatal("missing UPDATE validation restricting spec.suspended changes to empty/Pending status.phase")
	}
	if !hasTerminalLock {
		t.Fatal("missing UPDATE validation locking terminal PathRun spec")
	}
}

func TestApprovalAdmissionPolicyStructure(t *testing.T) {
	path := filepath.Join("..", "..", "config", "admission", "approval-policy.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	docs := bytes.Split(raw, []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML/JSON documents in %s, got %d", path, len(docs))
	}

	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := json.Unmarshal(bytes.TrimSpace(docs[0]), &policy); err != nil {
		t.Fatalf("unmarshal ValidatingAdmissionPolicy: %v", err)
	}
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := json.Unmarshal(bytes.TrimSpace(docs[1]), &binding); err != nil {
		t.Fatalf("unmarshal ValidatingAdmissionPolicyBinding: %v", err)
	}

	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("expected failurePolicy=Fail, got %v", policy.Spec.FailurePolicy)
	}
	if policy.Spec.MatchConstraints == nil || len(policy.Spec.MatchConstraints.ResourceRules) != 1 {
		t.Fatalf("expected 1 resourceRule, got %+v", policy.Spec.MatchConstraints)
	}
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	ops := map[admissionregistrationv1.OperationType]bool{}
	for _, op := range rule.Operations {
		ops[op] = true
	}
	if !ops[admissionregistrationv1.Create] || !ops[admissionregistrationv1.Update] {
		t.Fatalf("expected operations to include CREATE and UPDATE, got %v", rule.Operations)
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "approvals" {
		t.Fatalf("expected resources=[approvals] (excluding status), got %v", rule.Resources)
	}

	if binding.Spec.PolicyName != policy.Name {
		t.Fatalf("binding policyName %q != policy name %q", binding.Spec.PolicyName, policy.Name)
	}
	sel := binding.Spec.MatchResources.NamespaceSelector
	foundExists := false
	for _, expr := range sel.MatchExpressions {
		if expr.Key == "envkernel.io/project" && expr.Operator == metav1.LabelSelectorOpExists {
			foundExists = true
		}
	}
	if !foundExists {
		t.Fatalf("expected namespaceSelector Exists envkernel.io/project, got %+v", sel.MatchExpressions)
	}

	var hasCreatePending, hasIdentityImmutable, hasPendingTransition, hasDecidedByRequired, hasEqualsUser, hasNoSelfApproval, hasPendingEmptyDecidedBy bool
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "oldObject") && !strings.HasPrefix(v.Expression, "request.operation != 'UPDATE' ||") {
			t.Fatalf("UPDATE rule referencing oldObject must guard request.operation != 'UPDATE': %s", v.Expression)
		}
		if strings.Contains(v.Expression, "request.operation != 'CREATE'") &&
			strings.Contains(v.Expression, "object.spec.decision == 'Pending'") &&
			strings.Contains(v.Expression, "decidedBy") {
			hasCreatePending = true
		}
		if strings.Contains(v.Expression, "requestedBy") &&
			strings.Contains(v.Expression, "pathRunRef") &&
			strings.Contains(v.Expression, "proposalDigest") &&
			strings.Contains(v.Expression, "step") {
			hasIdentityImmutable = true
		}
		if strings.Contains(v.Expression, "oldObject.spec.decision == 'Pending'") &&
			strings.Contains(v.Expression, "object.spec == oldObject.spec") {
			hasPendingTransition = true
		}
		if strings.Contains(v.Message, "decidedBy is required") {
			hasDecidedByRequired = true
		}
		if strings.Contains(v.Expression, "request.userInfo.username") &&
			strings.Contains(v.Message, "decidedBy must equal the requesting user") {
			hasEqualsUser = true
		}
		if strings.Contains(v.Expression, "decidedBy != oldObject.spec.requestedBy") &&
			strings.Contains(v.Expression, "request.userInfo.username != oldObject.spec.requestedBy") &&
			strings.Contains(v.Message, "self-approval is forbidden") {
			if strings.Contains(v.Expression, "system:serviceaccount:") {
				t.Fatalf("self-approval CEL must not concatenate system:serviceaccount: prefix: %s", v.Expression)
			}
			hasNoSelfApproval = true
		}
		if strings.Contains(v.Expression, "object.spec.decision == 'Pending'") &&
			strings.Contains(v.Expression, "object.spec.decidedBy == ''") &&
			!strings.Contains(v.Expression, "request.operation != 'CREATE'") {
			hasPendingEmptyDecidedBy = true
		}
	}
	if !hasCreatePending || !hasIdentityImmutable || !hasPendingTransition || !hasDecidedByRequired || !hasEqualsUser || !hasNoSelfApproval || !hasPendingEmptyDecidedBy {
		t.Fatalf("missing expected CEL rules: createPending=%v identity=%v pendingTransition=%v required=%v equalsUser=%v noSelfApproval=%v pendingEmpty=%v",
			hasCreatePending, hasIdentityImmutable, hasPendingTransition, hasDecidedByRequired, hasEqualsUser, hasNoSelfApproval, hasPendingEmptyDecidedBy)
	}
}

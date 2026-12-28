package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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
	hasInputShapeRule := false
	hasSubmittedByCreate := false
	hasSubmittedByImmutable := false
	hasDigestRequirement := false
	hasImmutableExceptSuspended := false
	hasSuspendedPendingOnly := false
	hasTerminalLock := false
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "lowerAscii()") && strings.Contains(v.Expression, "tooltaskqueue") && strings.Contains(v.Expression, "inputs") {
			hasRoutingRejection = true
			for _, key := range platformReservedInputKeys {
				lk := strings.ToLower(key)
				if !strings.Contains(v.Expression, "'"+lk+"'") {
					t.Fatalf("inputs CEL rule missing lowercased platform-reserved key %q: %s", lk, v.Expression)
				}
			}
			for _, extra := range []string{"'verifythreshold'", "startsWith('verify.')", "startsWith('metrics.')"} {
				if !strings.Contains(v.Expression, extra) {
					t.Fatalf("inputs CEL rule missing %s: %s", extra, v.Expression)
				}
			}
			if !strings.Contains(v.Message, "inputs.toolTaskQueue/inputs.tool are not allowed") {
				t.Fatalf("inputs CEL message must retain legacy grep substring, got %q", v.Message)
			}
			if !strings.Contains(v.Message, "tool routing is resolved from the ToolAdapter registration") {
				t.Fatalf("inputs CEL message must retain up.sh grep substring, got %q", v.Message)
			}
		}
		if strings.Contains(v.Expression, "size(object.spec.inputs) <= 16") &&
			strings.Contains(v.Expression, "^[a-z][a-zA-Z0-9_-]{0,63}$") &&
			strings.Contains(v.Expression, "size(bytes(object.spec.inputs[k])) >= 1") &&
			strings.Contains(v.Expression, "size(bytes(object.spec.inputs[k])) <= 1024") &&
			strings.Contains(v.Expression, `r'[\x00-\x1f\x7f]'`) {
			hasInputShapeRule = true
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
	if !hasInputShapeRule {
		t.Fatal("missing validation enforcing inputs key regex, count <= 16, byte length 1..1024, and no control chars")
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

	var hasCreatePending, hasIdentityImmutable, hasPendingTransition, hasDecidedByRequired, hasEqualsUser, hasNoControllerApprove, hasNoSelfApproval, hasPendingEmptyDecidedBy bool
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "oldObject") && !strings.HasPrefix(v.Expression, "request.operation != 'UPDATE' ||") {
			t.Fatalf("UPDATE rule referencing oldObject must guard request.operation != 'UPDATE': %s", v.Expression)
		}
		if strings.Contains(v.Expression, "request.operation != 'CREATE'") &&
			strings.Contains(v.Expression, "object.spec.decision == 'Pending'") &&
			strings.Contains(v.Expression, "decidedBy") &&
			strings.Contains(v.Expression, "expiresAt") {
			hasCreatePending = true
		}
		if strings.Contains(v.Expression, "requestedBy") &&
			strings.Contains(v.Expression, "pathRunRef") &&
			strings.Contains(v.Expression, "proposalDigest") &&
			strings.Contains(v.Expression, "step") &&
			strings.Contains(v.Expression, "has(oldObject.spec.proposalPreview) ?") &&
			strings.Contains(v.Expression, "has(oldObject.spec.previewDigest) ?") &&
			strings.Contains(v.Expression, "has(oldObject.spec.expiresAt) ?") {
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
		if strings.Contains(v.Expression, "'envkernel-controller'") &&
			strings.Contains(v.Expression, "system:serviceaccount:envkernel-system:") &&
			strings.Contains(v.Message, "controller identity is forbidden") {
			hasNoControllerApprove = true
		}
		if strings.Contains(v.Expression, "decidedBy != oldObject.spec.requestedBy") &&
			strings.Contains(v.Expression, "request.userInfo.username != oldObject.spec.requestedBy") &&
			strings.Contains(v.Expression, "lowerAscii()") &&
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
	if !hasCreatePending || !hasIdentityImmutable || !hasPendingTransition || !hasDecidedByRequired || !hasEqualsUser || !hasNoControllerApprove || !hasNoSelfApproval || !hasPendingEmptyDecidedBy {
		t.Fatalf("missing expected CEL rules: createPending=%v identity=%v pendingTransition=%v required=%v equalsUser=%v noController=%v noSelfApproval=%v pendingEmpty=%v",
			hasCreatePending, hasIdentityImmutable, hasPendingTransition, hasDecidedByRequired, hasEqualsUser, hasNoControllerApprove, hasNoSelfApproval, hasPendingEmptyDecidedBy)
	}
}

func TestApprovalAdmissionPolicyHardeningMatrix(t *testing.T) {
	norm := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	isCtrl := func(s string) bool {
		n := norm(s)
		return n == "envkernel-controller" || strings.HasPrefix(n, "system:serviceaccount:envkernel-system:")
	}
	simUpdate := func(oldHasPrev, newHasPrev, prevEqual bool, reqBy, decBy, user, decision string) bool {
		if oldHasPrev {
			if !newHasPrev || !prevEqual {
				return false
			}
		} else if newHasPrev {
			return false
		}
		if decision == "Approved" && (isCtrl(decBy) || isCtrl(user)) {
			return false
		}
		if decision == "Approved" || decision == "Rejected" {
			if decBy == "" || decBy != user {
				return false
			}
			if norm(decBy) == norm(reqBy) || norm(user) == norm(reqBy) {
				return false
			}
		}
		return true
	}

	cases := []struct {
		name      string
		oldHas    bool
		newHas    bool
		prevEq    bool
		reqBy     string
		decBy     string
		user      string
		decision  string
		wantAllow bool
	}{
		{"legacy object without preview stays editable", false, false, true, "alice", "bob", "bob", "Approved", true},
		{"cannot add preview on UPDATE to legacy object", false, true, false, "alice", "bob", "bob", "Approved", false},
		{"cannot remove preview on UPDATE", true, false, false, "alice", "bob", "bob", "Approved", false},
		{"cannot mutate preview on UPDATE", true, true, false, "alice", "bob", "bob", "Approved", false},
		{"same-case self approval denied", true, true, true, "alice", "alice", "alice", "Approved", false},
		{"mixed-case self approval denied", true, true, true, "alice", "Alice", "Alice", "Approved", false},
		{"whitespace self approval denied", true, true, true, "alice", " alice ", " alice ", "Approved", false},
		{"controller approved denied", true, true, true, "alice", "envkernel-controller", "envkernel-controller", "Approved", false},
		{"envkernel-system SA approved denied", true, true, true, "alice", "system:serviceaccount:envkernel-system:envkernel-controller", "system:serviceaccount:envkernel-system:envkernel-controller", "Approved", false},
		{"distinct human approved allowed", true, true, true, "alice", "bob", "bob", "Approved", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := simUpdate(tc.oldHas, tc.newHas, tc.prevEq, tc.reqBy, tc.decBy, tc.user, tc.decision); got != tc.wantAllow {
				t.Fatalf("got allow=%v want %v", got, tc.wantAllow)
			}
		})
	}
}

func TestPathRunAdmissionPolicyInputsMatrix(t *testing.T) {
	path := filepath.Join("..", "..", "config", "admission", "pathrun-policy.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	docs := bytes.Split(raw, []byte("\n---\n"))
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := json.Unmarshal(bytes.TrimSpace(docs[0]), &policy); err != nil {
		t.Fatalf("unmarshal ValidatingAdmissionPolicy: %v", err)
	}

	var reservedExpr, shapeExpr string
	for _, v := range policy.Spec.Validations {
		if strings.Contains(v.Expression, "lowerAscii()") && strings.Contains(v.Expression, "tooltaskqueue") {
			reservedExpr = v.Expression
		}
		if strings.Contains(v.Expression, "size(object.spec.inputs) <= 16") {
			shapeExpr = v.Expression
		}
	}
	if reservedExpr == "" || shapeExpr == "" {
		t.Fatalf("missing CEL rules: reserved=%q shape=%q", reservedExpr, shapeExpr)
	}

	// Extract lowercased reserved list from CEL.
	listRe := regexp.MustCompile(`k\.lowerAscii\(\) in \[([^\]]+)\]`)
	lm := listRe.FindStringSubmatch(reservedExpr)
	if len(lm) != 2 {
		t.Fatalf("cannot extract reserved list from %q", reservedExpr)
	}
	itemRe := regexp.MustCompile(`'([^']+)'`)
	reservedSet := map[string]struct{}{}
	for _, m := range itemRe.FindAllStringSubmatch(lm[1], -1) {
		reservedSet[m[1]] = struct{}{}
	}
	var reservedPrefixes []string
	prefixRe := regexp.MustCompile(`k\.lowerAscii\(\)\.startsWith\('([^']+)'\)`)
	for _, m := range prefixRe.FindAllStringSubmatch(reservedExpr, -1) {
		reservedPrefixes = append(reservedPrefixes, m[1])
	}

	// Extract and compile key and control-char regexes from CEL.
	keyMatch := regexp.MustCompile(`k\.matches\('([^']+)'\)`).FindStringSubmatch(shapeExpr)
	if len(keyMatch) != 2 {
		t.Fatalf("cannot extract key regex from %q", shapeExpr)
	}
	keyRE, err := regexp.Compile(keyMatch[1])
	if err != nil {
		t.Fatalf("compile CEL key regex %q: %v", keyMatch[1], err)
	}
	ctrlMatch := regexp.MustCompile(`\.matches\(r'([^']+)'\)`).FindStringSubmatch(shapeExpr)
	if len(ctrlMatch) != 2 {
		t.Fatalf("cannot extract control-char regex from %q", shapeExpr)
	}
	ctrlRE, err := regexp.Compile(ctrlMatch[1])
	if err != nil {
		t.Fatalf("compile CEL control-char regex %q: %v", ctrlMatch[1], err)
	}

	// Simulate Admission CEL evaluation (lowerAscii is ASCII-only).
	lowerASCII := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c >= 'A' && c <= 'Z' {
				b[i] = c + ('a' - 'A')
			}
		}
		return string(b)
	}
	celAllows := func(inputs map[string]string) bool {
		if len(inputs) == 0 {
			return true
		}
		if len(inputs) > 16 {
			return false
		}
		for k, v := range inputs {
			lk := lowerASCII(k)
			if _, ok := reservedSet[lk]; ok {
				return false
			}
			for _, p := range reservedPrefixes {
				if strings.HasPrefix(lk, p) {
					return false
				}
			}
			if !keyRE.MatchString(k) {
				return false
			}
			if len(v) < 1 || len(v) > 1024 {
				return false
			}
			if ctrlRE.MatchString(v) {
				return false
			}
		}
		return true
	}

	if !celAllows(nil) {
		t.Fatal("CEL must allow empty inputs")
	}
	if !celAllows(map[string]string{"incidentID": "inc-42", "change_ticket-1": "CHG-1"}) {
		t.Fatal("CEL must allow valid syntax keys")
	}

	rejected := []struct {
		name   string
		inputs map[string]string
	}{
		{"case ModelEndpoint", map[string]string{"ModelEndpoint": "http://evil"}},
		{"case ContextContent", map[string]string{"ContextContent": "evil"}},
		{"case TARGETDIR", map[string]string{"TARGETDIR": "/etc"}},
		{"case ToolTaskQueue", map[string]string{"ToolTaskQueue": "q"}},
		{"lower modelendpoint", map[string]string{"modelendpoint": "http://evil"}},
		{"lower verifythreshold", map[string]string{"verifythreshold": "999"}},
		{"leading space", map[string]string{" incidentID": "1"}},
		{"trailing space", map[string]string{"incidentID ": "1"}},
		{"unicode key", map[string]string{"incidént": "1"}},
		{"cjk key", map[string]string{"参数": "1"}},
		{"verify dot prefix", map[string]string{"verify.x": "1"}},
		{"metrics dot prefix", map[string]string{"metrics.x": "1"}},
		{"upper verify dot prefix", map[string]string{"Verify.x": "1"}},
		{"empty value", map[string]string{"incidentID": ""}},
		{"value 1025B", map[string]string{"incidentID": strings.Repeat("a", 1025)}},
		{"value 1026B utf8", map[string]string{"incidentID": strings.Repeat("中", 342)}},
		{"ctrl nul", map[string]string{"incidentID": "a\x00b"}},
		{"ctrl tab", map[string]string{"incidentID": "a\tb"}},
		{"ctrl lf", map[string]string{"incidentID": "a\nb"}},
		{"ctrl cr", map[string]string{"incidentID": "a\rb"}},
		{"ctrl del", map[string]string{"incidentID": "a\x7fb"}},
		{"key 65 chars", map[string]string{"a" + strings.Repeat("b", 64): "1"}},
	}
	tooMany := map[string]string{}
	for i := 0; i < 17; i++ {
		tooMany[string(rune('a'+i))+"key"] = "v"
	}
	rejected = append(rejected, struct {
		name   string
		inputs map[string]string
	}{"17 keys", tooMany})

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if celAllows(tc.inputs) {
				t.Fatalf("CEL simulation unexpectedly allowed %s: %+v", tc.name, tc.inputs)
			}
		})
	}
}

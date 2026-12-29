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
	hasTerminalLock := false
	hasNoStopOnCreate := false
	hasStopOnlyWhenStarted := false
	hasStopIrreversible := false
	hasStopIdentityAndReason := false
	hasStopAnnotationsImmutable := false
	hasFinalizersAndOwnerRefsImmutable := false
	for _, v := range policy.Spec.Validations {
		assertBalancedCELExpression(t, v.Expression)
		if strings.Contains(v.Expression, "oldObject") && !strings.HasPrefix(v.Expression, "request.operation != 'UPDATE' ||") {
			t.Fatalf("UPDATE rule referencing oldObject must guard request.operation != 'UPDATE': %s", v.Expression)
		}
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
			strings.Contains(v.Expression, "Succeeded") &&
			strings.Contains(v.Expression, "Failed") &&
			strings.Contains(v.Expression, "Cancelled") &&
			strings.Contains(v.Expression, "Superseded") &&
			strings.Contains(v.Expression, "object.spec == oldObject.spec") {
			hasTerminalLock = true
		}
		if strings.Contains(v.Expression, "request.operation != 'CREATE'") &&
			strings.Contains(v.Expression, "!('envkernel.io/suspend-requested-by' in object.metadata.annotations)") &&
			strings.Contains(v.Expression, "!('envkernel.io/suspend-reason' in object.metadata.annotations)") &&
			strings.Contains(v.Message, "cannot be set on CREATE") {
			hasNoStopOnCreate = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "object.spec.suspended == true") &&
			strings.Contains(v.Expression, "oldObject.status.workflowID != ''") &&
			strings.Contains(v.Message, "only allowed when emergency-stopping a started PathRun") {
			hasStopOnlyWhenStarted = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "oldObject.spec.suspended == true") &&
			strings.Contains(v.Expression, "oldObject.status.phase != 'Pending'") &&
			strings.Contains(v.Message, "spec.suspended cannot be unset once PathRun execution has started") {
			hasStopIrreversible = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "object.metadata.annotations['envkernel.io/suspend-requested-by'] == request.userInfo.username") &&
			strings.Contains(v.Expression, "'envkernel-controller'") &&
			strings.Contains(v.Expression, "system:serviceaccount:envkernel-system:") &&
			strings.Contains(v.Expression, "size(bytes(object.metadata.annotations['envkernel.io/suspend-reason'])) <= 256") &&
			strings.Contains(v.Expression, `r'[\x00-\x1f\x7f]'`) &&
			strings.Contains(v.Message, "in-flight emergency stop (spec.suspended=true) requires") {
			m := regexp.MustCompile(`\.matches\(r'([^']+)'\)`).FindStringSubmatch(v.Expression)
			if len(m) != 2 {
				t.Fatalf("cannot extract control-char regex from stop CEL rule: %s", v.Expression)
			}
			if _, err := regexp.Compile(m[1]); err != nil {
				t.Fatalf("invalid stop reason control-char regex %q: %v", m[1], err)
			}
			hasStopIdentityAndReason = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "oldObject.metadata.annotations['envkernel.io/suspend-requested-by']") &&
			strings.Contains(v.Expression, "oldObject.metadata.annotations['envkernel.io/suspend-reason']") &&
			strings.Contains(v.Message, "emergency stop annotations (suspend-requested-by, suspend-reason) are immutable") {
			hasStopAnnotationsImmutable = true
		}
		if strings.Contains(v.Expression, "request.operation != 'UPDATE'") &&
			strings.Contains(v.Expression, "object.metadata.finalizers == oldObject.metadata.finalizers") &&
			strings.Contains(v.Expression, "object.metadata.ownerReferences == oldObject.metadata.ownerReferences") &&
			strings.Contains(v.Message, "PathRun metadata.finalizers and metadata.ownerReferences are immutable on UPDATE") {
			hasFinalizersAndOwnerRefsImmutable = true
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
	if !hasTerminalLock {
		t.Fatal("missing UPDATE validation locking terminal PathRun spec")
	}
	if !hasNoStopOnCreate || !hasStopOnlyWhenStarted || !hasStopIrreversible ||
		!hasStopIdentityAndReason || !hasStopAnnotationsImmutable || !hasFinalizersAndOwnerRefsImmutable {
		t.Fatalf("missing emergency-stop CEL rules: noCreate=%v onlyStarted=%v irreversible=%v identityReason=%v immutable=%v finalizers=%v",
			hasNoStopOnCreate, hasStopOnlyWhenStarted, hasStopIrreversible,
			hasStopIdentityAndReason, hasStopAnnotationsImmutable, hasFinalizersAndOwnerRefsImmutable)
	}
}

func assertBalancedCELExpression(t *testing.T, expr string) {
	t.Helper()
	parens, brackets := 0, 0
	inSingle := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if inSingle {
			if c == '\\' && (i == 0 || expr[i-1] != 'r') {
				i++
				continue
			}
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '(':
			parens++
		case ')':
			parens--
			if parens < 0 {
				t.Fatalf("unbalanced ')' at pos %d in CEL: %s", i, expr)
			}
		case '[':
			brackets++
		case ']':
			brackets--
			if brackets < 0 {
				t.Fatalf("unbalanced ']' at pos %d in CEL: %s", i, expr)
			}
		}
	}
	if inSingle || parens != 0 || brackets != 0 {
		t.Fatalf("unbalanced CEL expression (inSingle=%v parens=%d brackets=%d): %s", inSingle, parens, brackets, expr)
	}
}

func TestPathRunAdmissionPolicyEmergencyStopMatrix(t *testing.T) {
	ctrlRE := regexp.MustCompile(`[\x00-\x1f\x7f]`)
	type prObj struct {
		suspended   bool
		phase       string
		workflowID  string
		annotations map[string]string
		finalizers  []string
		ownerRefs   []string
	}
	isTerminal := func(p string) bool {
		return p == "Succeeded" || p == "Failed" || p == "Cancelled" || p == "Superseded"
	}
	isCtrl := func(u string) bool {
		n := strings.ToLower(strings.TrimSpace(u))
		return n == "envkernel-controller" || strings.HasPrefix(n, "system:serviceaccount:envkernel-system:")
	}
	slicesEqual := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	simCreate := func(user string, o prObj) bool {
		if o.annotations == nil || o.annotations["envkernel.io/submitted-by"] == "" || o.annotations["envkernel.io/submitted-by"] != user {
			return false
		}
		if _, ok := o.annotations["envkernel.io/suspend-requested-by"]; ok {
			return false
		}
		if _, ok := o.annotations["envkernel.io/suspend-reason"]; ok {
			return false
		}
		return true
	}
	simUpdate := func(user string, oldO, newO prObj) bool {
		// Terminal spec lock.
		if isTerminal(oldO.phase) && oldO.suspended != newO.suspended {
			return false
		}
		// Rule 2: stop annotations only when suspended==true and started.
		_, hasBy := newO.annotations["envkernel.io/suspend-requested-by"]
		_, hasReason := newO.annotations["envkernel.io/suspend-reason"]
		started := oldO.workflowID != "" ||
			oldO.phase == "Running" || oldO.phase == "WaitingApproval" || isTerminal(oldO.phase)
		if (hasBy || hasReason) && (!newO.suspended || !started) {
			return false
		}
		// Rule 3: started suspended cannot be unset.
		startedNonPending := oldO.workflowID != "" || (oldO.phase != "" && oldO.phase != "Pending")
		if oldO.suspended && !newO.suspended && startedNonPending {
			return false
		}
		// Rule 4: started false -> true requires matching non-controller user and valid 1..256B reason.
		startedActive := oldO.workflowID != "" || oldO.phase == "Running" || oldO.phase == "WaitingApproval"
		if newO.suspended && !oldO.suspended && startedActive {
			by := newO.annotations["envkernel.io/suspend-requested-by"]
			reason := newO.annotations["envkernel.io/suspend-reason"]
			if !hasBy || strings.TrimSpace(by) == "" || by != user || isCtrl(by) {
				return false
			}
			if !hasReason || strings.TrimSpace(reason) == "" || len(reason) < 1 || len(reason) > 256 || ctrlRE.MatchString(reason) {
				return false
			}
		}
		// Rule 5: stop annotations immutable once set and cannot be added on terminal runs.
		oldBy, oldHasBy := oldO.annotations["envkernel.io/suspend-requested-by"]
		if oldHasBy && (!hasBy || newO.annotations["envkernel.io/suspend-requested-by"] != oldBy) {
			return false
		}
		oldReason, oldHasReason := oldO.annotations["envkernel.io/suspend-reason"]
		if oldHasReason && (!hasReason || newO.annotations["envkernel.io/suspend-reason"] != oldReason) {
			return false
		}
		if isTerminal(oldO.phase) && (oldHasBy != hasBy || oldHasReason != hasReason) {
			return false
		}
		// Rule 6: finalizers and ownerReferences immutable on UPDATE.
		if !slicesEqual(oldO.finalizers, newO.finalizers) || !slicesEqual(oldO.ownerRefs, newO.ownerRefs) {
			return false
		}
		return true
	}

	// CREATE cases (anti-preplant lockout).
	if !simCreate("alice", prObj{suspended: true, annotations: map[string]string{"envkernel.io/submitted-by": "alice"}}) {
		t.Fatal("CREATE suspended:true without stop annotations must be allowed (4d)")
	}
	if simCreate("alice", prObj{annotations: map[string]string{"envkernel.io/submitted-by": "alice", "envkernel.io/suspend-requested-by": "alice"}}) {
		t.Fatal("CREATE pre-planting suspend-requested-by must be denied")
	}
	if simCreate("alice", prObj{annotations: map[string]string{"envkernel.io/submitted-by": "alice", "envkernel.io/suspend-reason": "preplant"}}) {
		t.Fatal("CREATE pre-planting suspend-reason must be denied")
	}

	// UPDATE cases.
	baseAnn := map[string]string{"envkernel.io/submitted-by": "alice"}
	cases := []struct {
		name      string
		user      string
		oldO      prObj
		newO      prObj
		wantAllow bool
	}{
		{
			name:      "unstarted Pending pause false->true without stop annotations allowed",
			user:      "alice",
			oldO:      prObj{phase: "Pending", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Pending", annotations: baseAnn},
			wantAllow: true,
		},
		{
			name:      "unstarted Pending resume true->false allowed",
			user:      "alice",
			oldO:      prObj{suspended: true, phase: "Pending", annotations: baseAnn},
			newO:      prObj{suspended: false, phase: "Pending", annotations: baseAnn},
			wantAllow: true,
		},
		{
			name:      "unstarted Pending adding suspend-requested-by denied",
			user:      "alice",
			oldO:      prObj{phase: "Pending", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Pending", annotations: map[string]string{"envkernel.io/submitted-by": "alice", "envkernel.io/suspend-requested-by": "alice", "envkernel.io/suspend-reason": "early"}},
			wantAllow: false,
		},
		{
			name:      "started WaitingApproval bare suspended:true without annotations denied (4g)",
			user:      "demo-human",
			oldO:      prObj{phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			wantAllow: false,
		},
		{
			name:      "started WaitingApproval spoofed suspend-requested-by denied",
			user:      "demo-human",
			oldO:      prObj{phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "WaitingApproval", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "bob", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: false,
		},
		{
			name:      "started controller identity denied",
			user:      "envkernel-controller",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "envkernel-controller", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: false,
		},
		{
			name:      "started envkernel-system SA denied",
			user:      "system:serviceaccount:envkernel-system:envkernel-controller",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "system:serviceaccount:envkernel-system:envkernel-controller", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: false,
		},
		{
			name:      "started empty/whitespace reason denied",
			user:      "demo-human",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "   "}},
			wantAllow: false,
		},
		{
			name:      "started >256B reason denied",
			user:      "demo-human",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": strings.Repeat("a", 257)}},
			wantAllow: false,
		},
		{
			name:      "started newline control char in reason denied",
			user:      "demo-human",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "bad\nreason"}},
			wantAllow: false,
		},
		{
			name:      "started approver emergency stop allowed",
			user:      "demo-human",
			oldO:      prObj{phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "WaitingApproval", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "incident abort"}},
			wantAllow: true,
		},
		{
			name:      "started human submitter self-stop allowed",
			user:      "alice",
			oldO:      prObj{phase: "Running", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "alice", "envkernel.io/suspend-reason": "submitter abort"}},
			wantAllow: true,
		},
		{
			name:      "started workflowID-only (phase still Pending) emergency stop allowed",
			user:      "demo-human",
			oldO:      prObj{phase: "Pending", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Pending", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: true,
		},
		{
			name:      "started unsetting suspended true->false denied",
			user:      "demo-human",
			oldO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}},
			newO:      prObj{suspended: false, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: false,
		},
		{
			name:      "mutating suspend-requested-by after stop denied",
			user:      "bob",
			oldO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}},
			newO:      prObj{suspended: true, phase: "Running", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "bob", "envkernel.io/suspend-reason": "stop"}},
			wantAllow: false,
		},
		{
			name:      "adding stop annotations on terminal PathRun denied",
			user:      "demo-human",
			oldO:      prObj{suspended: true, phase: "Cancelled", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "Cancelled", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "retro"}},
			wantAllow: false,
		},
		{
			name:      "injecting metadata.finalizers on UPDATE denied",
			user:      "demo-human",
			oldO:      prObj{phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "WaitingApproval", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}, finalizers: []string{"evil.io/block-gc"}},
			wantAllow: false,
		},
		{
			name:      "injecting metadata.ownerReferences on UPDATE denied",
			user:      "demo-human",
			oldO:      prObj{phase: "WaitingApproval", workflowID: "pathrun-1", annotations: baseAnn},
			newO:      prObj{suspended: true, phase: "WaitingApproval", workflowID: "pathrun-1", annotations: map[string]string{"envkernel.io/suspend-requested-by": "demo-human", "envkernel.io/suspend-reason": "stop"}, ownerRefs: []string{"uid-other"}},
			wantAllow: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := simUpdate(tc.user, tc.oldO, tc.newO); got != tc.wantAllow {
				t.Fatalf("got allow=%v want %v", got, tc.wantAllow)
			}
		})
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

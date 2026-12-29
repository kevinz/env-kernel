package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	temporalclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

type fakeEncodedValue struct {
	converter.EncodedValue
	data []byte
	err  error
}

func (v fakeEncodedValue) Get(valuePtr any) error {
	if v.err != nil {
		return v.err
	}
	return json.Unmarshal(v.data, valuePtr)
}

type fakeWorkflowRun struct {
	temporalclient.WorkflowRun
	out contract.Output
	err error
}

func (r fakeWorkflowRun) Get(_ context.Context, valuePtr any) error {
	if r.err != nil {
		return r.err
	}
	if p, ok := valuePtr.(*contract.Output); ok {
		*p = r.out
		return nil
	}
	data, err := json.Marshal(r.out)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, valuePtr)
}

type fakeWorkflowTemporalClient struct {
	temporalclient.Client
	signals        []recordedSignal
	cancels        []string
	starts         []string
	described      []string
	getCalled      bool
	cancelErr      error
	signalErr      error
	describeErr    error
	workflowOutput contract.Output
	workflowGetErr error
	status         enumspb.WorkflowExecutionStatus
	statuses       []enumspb.WorkflowExecutionStatus
	state          contract.State
	queryErr       error
}

func (f *fakeWorkflowTemporalClient) ExecuteWorkflow(_ context.Context, opts temporalclient.StartWorkflowOptions, _ any, _ ...any) (temporalclient.WorkflowRun, error) {
	f.starts = append(f.starts, opts.ID)
	return nil, nil
}

func (f *fakeWorkflowTemporalClient) SignalWorkflow(_ context.Context, workflowID, _ string, signalName string, arg any) error {
	f.signals = append(f.signals, recordedSignal{workflowID: workflowID, signalName: signalName, arg: arg})
	return f.signalErr
}

func (f *fakeWorkflowTemporalClient) CancelWorkflow(_ context.Context, workflowID, _ string) error {
	f.cancels = append(f.cancels, workflowID)
	return f.cancelErr
}

func (f *fakeWorkflowTemporalClient) DescribeWorkflowExecution(_ context.Context, wfID string, _ string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	f.described = append(f.described, wfID)
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	status := f.status
	if len(f.statuses) > 0 {
		status = f.statuses[0]
		f.statuses = f.statuses[1:]
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: status},
	}, nil
}

func (f *fakeWorkflowTemporalClient) QueryWorkflow(_ context.Context, _ string, _ string, _ string, _ ...any) (converter.EncodedValue, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	data, err := json.Marshal(f.state)
	return fakeEncodedValue{data: data, err: err}, nil
}

func (f *fakeWorkflowTemporalClient) GetWorkflow(_ context.Context, _ string, _ string) temporalclient.WorkflowRun {
	f.getCalled = true
	return fakeWorkflowRun{out: f.workflowOutput, err: f.workflowGetErr}
}

func testApprovalHMACKey() string {
	return "unit-test-approval-" + "mac-key-" + "0123456789abcdef"
}

func testApprovalPreviewFixture() (contract.ProposalPreview, string, string) {
	prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
		Target:  "config/app.yaml",
		Files:   []string{"config/app.yaml"},
		Content: "timeout_ms: 3000\n",
		Summary: "test preview",
	})
	return prev, contract.PreviewDigest(prev), time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
}

func TestEnsureApprovalWritesProposalDigestAndRejectsConflict(t *testing.T) {
	scheme := newTestScheme(t)
	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-digest",
			Namespace:   "payment-prod",
			UID:         "uid-digest",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
		Status: v1alpha1.PathRunStatus{
			Pinned: &v1alpha1.PinnedDefinitions{GoldenPathDigest: "sha256:gp-not-proposal"},
		},
	}
	c := newMemClient(scheme, run)
	r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return fixedNow }}

	const realDigest = "sha256:real-proposal-digest-123"
	prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
		Target:  "config/app.yaml",
		Files:   []string{"config/app.yaml"},
		Content: "timeout_ms: 3000\n",
		Summary: "test",
	})
	prevDigest := contract.PreviewDigest(prev)
	expAt := fixedNow.Add(24 * time.Hour).Format(time.RFC3339)
	specIn := approvalSpecInput{
		ProposalDigest:  realDigest,
		ProposalPreview: &prev,
		PreviewDigest:   prevDigest,
		ExpiresAt:       expAt,
		AgentSA:         "sre-agent",
	}
	approval, err := r.ensureApproval(context.Background(), run, specIn)
	if err != nil {
		t.Fatalf("ensureApproval failed: %v", err)
	}
	if approval.Spec.ProposalDigest != realDigest {
		t.Fatalf("got ProposalDigest=%q want %q", approval.Spec.ProposalDigest, realDigest)
	}
	if approval.Spec.PreviewDigest != prevDigest || approval.Spec.ExpiresAt != expAt || approval.Spec.ProposalPreview == nil {
		t.Fatalf("missing hardening fields on Approval: %+v", approval.Spec)
	}
	if approval.Spec.ProposalDigest == run.Status.Pinned.GoldenPathDigest {
		t.Fatal("Approval.spec.proposalDigest must not equal GoldenPathDigest")
	}
	if approval.Spec.RequestedBy != "alice" {
		t.Fatalf("got RequestedBy=%q want alice", approval.Spec.RequestedBy)
	}

	// Same digest/preview/expiresAt is safely reused.
	reused, err := r.ensureApproval(context.Background(), run, specIn)
	if err != nil {
		t.Fatalf("reusing matching Approval failed: %v", err)
	}
	if reused.Spec.ProposalDigest != realDigest {
		t.Fatalf("reused Approval digest mismatch: %q", reused.Spec.ProposalDigest)
	}

	// Conflicting digest, previewDigest, or expiresAt must return an explicit error.
	badDigest := specIn
	badDigest.ProposalDigest = "sha256:other-proposal"
	if _, err := r.ensureApproval(context.Background(), run, badDigest); err == nil {
		t.Fatal("expected error when existing Approval has a different proposalDigest")
	}
	badExp := specIn
	badExp.ExpiresAt = fixedNow.Add(2 * time.Hour).Format(time.RFC3339)
	if _, err := r.ensureApproval(context.Background(), run, badExp); err == nil {
		t.Fatal("expected error when existing Approval has a different expiresAt")
	}

	// Empty digest must fail closed.
	emptyDigest := specIn
	emptyDigest.ProposalDigest = ""
	if _, err := r.ensureApproval(context.Background(), run, emptyDigest); err == nil {
		t.Fatal("expected error when proposalDigest is empty")
	}
}

func TestProjectRunningStateEmptyProposalDigestFailClosed(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-empty-dig", Namespace: "payment-prod", UID: "uid-empty-dig"},
		Spec:       validSpec(),
		Status:     v1alpha1.PathRunStatus{WorkflowID: "pathrun-uid-empty-dig"},
	}
	fakeTC := &fakeWorkflowTemporalClient{
		status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
		state:  contract.State{Phase: "WaitingApproval", Step: "Approval", ProposalDigest: ""},
	}
	c := newMemClient(scheme, run)
	r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}

	if _, err := r.projectRunningState(context.Background(), run, run.Status.WorkflowID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-empty-dig"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunWaitingApproval {
		t.Fatalf("expected WaitingApproval projection, got %s", got.Status.Phase)
	}
	if got.Status.ApprovalRef != nil {
		t.Fatalf("must not set ApprovalRef when ProposalDigest is empty, got %+v", got.Status.ApprovalRef)
	}
	var approvals v1alpha1.ApprovalList
	if err := c.List(context.Background(), &approvals); err != nil {
		t.Fatal(err)
	}
	if len(approvals.Items) != 0 {
		t.Fatalf("must not create fake Approval when ProposalDigest is empty, got %+v", approvals.Items)
	}
}

func TestSyncApprovalSignalCarriesProposalDigest(t *testing.T) {
	key := testApprovalHMACKey()
	t.Setenv(contract.ApprovalHMACKeyEnv, key)
	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
		Target:  "config/app.yaml",
		Files:   []string{"config/app.yaml"},
		Content: "timeout_ms: 3000\n",
		Summary: "bound preview",
	})
	prevDigest := contract.PreviewDigest(prev)
	expAt := fixedNow.Add(time.Hour).Format(time.RFC3339)

	scheme := newTestScheme(t)
	fakeTC := &fakeSignalTemporalClient{}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-sig", Namespace: "payment-prod", UID: "uid-sig"},
		Spec:       validSpec(),
		Status: v1alpha1.PathRunStatus{
			Phase:       v1alpha1.PathRunWaitingApproval,
			WorkflowID:  "pathrun-uid-sig",
			ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-sig-approval", Namespace: "payment-prod"},
		},
	}
	approval := &v1alpha1.Approval{
		ObjectMeta: metav1.ObjectMeta{Name: "run-sig-approval", Namespace: "payment-prod"},
		Spec: v1alpha1.ApprovalSpec{
			PathRunRef:      v1alpha1.ResourceRef{Kind: "PathRun", Name: "run-sig", Namespace: "payment-prod"},
			Decision:        v1alpha1.ApprovalApproved,
			DecidedBy:       "demo-human",
			RequestedBy:     "alice",
			ProposalDigest:  "sha256:bound-digest",
			ProposalPreview: toAPIProposalPreview(&prev),
			PreviewDigest:   prevDigest,
			ExpiresAt:       expAt,
		},
	}
	c := newMemClient(scheme, append(baseToolGrantTestObjects(), run, approval)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC, Now: func() time.Time { return fixedNow }}

	if err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID); err != nil {
		t.Fatalf("syncApprovalSignal failed: %v", err)
	}
	if len(fakeTC.signals) != 1 {
		t.Fatalf("expected 1 signal, got %+v", fakeTC.signals)
	}
	sig, ok := fakeTC.signals[0].arg.(contract.Approval)
	if !ok || !sig.Approved || sig.ProposalDigest != "sha256:bound-digest" || sig.PreviewDigest != prevDigest || sig.ExpiresAt != expAt {
		t.Fatalf("unexpected signal payload: %+v", fakeTC.signals[0].arg)
	}
	vr := contract.VerifyApprovalSignal(key, "", contract.VerifySignatureRequest{
		WorkflowID:     run.Status.WorkflowID,
		PathRunID:      string(run.UID),
		Approved:       sig.Approved,
		By:             sig.By,
		ProposalDigest: sig.ProposalDigest,
		PreviewDigest:  sig.PreviewDigest,
		ExpiresAt:      sig.ExpiresAt,
		Signature:      sig.Signature,
	})
	if !vr.Valid {
		t.Fatalf("forwarded signal failed HMAC verification: %+v", vr)
	}
}

func TestMockDriverApprovalDigestMismatchFailClosed(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-mock-dig",
			Namespace:   "payment-prod",
			UID:         "uid-mock-dig",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	baseObjs := baseToolGrantTestObjects()
	gp := baseObjs[0].(*v1alpha1.GoldenPath)
	gp.Annotations = map[string]string{
		mockProposalTargetAnnotation:  "config/app.yaml",
		mockProposalContentAnnotation: "timeout_ms: 3000\n",
		mockProposalSummaryAnnotation: "original proposal",
	}
	grant := validTestToolGrant()
	c := newMemClient(scheme, append(baseObjs, grant, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-mock-dig"}}

	// Lock -> Running -> WaitingApproval
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	var waiting v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &waiting); err != nil {
		t.Fatal(err)
	}
	if waiting.Status.Phase != v1alpha1.PathRunWaitingApproval || waiting.Status.ApprovalRef == nil {
		t.Fatalf("expected WaitingApproval, got %+v", waiting.Status)
	}
	var app v1alpha1.Approval
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: waiting.Status.ApprovalRef.Name}, &app); err != nil {
		t.Fatal(err)
	}
	wantMockDigest := contract.ProposalDigest(
		contract.Input{Tool: "git-config-rollback", ToolAdapter: "git-config-rollback"},
		contract.Proposal{
			Target:  "config/app.yaml",
			Files:   []string{"config/app.yaml"},
			Content: "timeout_ms: 3000\n",
			Summary: "original proposal",
		},
	)
	if app.Spec.ProposalDigest != wantMockDigest {
		t.Fatalf("mock Approval ProposalDigest=%q want %q", app.Spec.ProposalDigest, wantMockDigest)
	}

	// Mutate GoldenPath mock-proposal annotation so the old Approval digest no longer matches.
	var storedGP v1alpha1.GoldenPath
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "config-rollback"}, &storedGP); err != nil {
		t.Fatal(err)
	}
	storedGP.Annotations[mockProposalContentAnnotation] = "timeout_ms: 99999\n"
	if err := c.Update(context.Background(), &storedGP); err != nil {
		t.Fatal(err)
	}
	app.Spec.Decision = v1alpha1.ApprovalApproved
	app.Spec.DecidedBy = "demo-human"
	if err := c.Update(context.Background(), &app); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile after mismatch: %v", err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunFailed {
		t.Fatalf("expected Failed on mock digest mismatch, got %s", got.Status.Phase)
	}
	foundMismatch := false
	for _, cond := range got.Status.Conditions {
		if cond.Type == "Ready" && strings.Contains(cond.Message, "digest mismatch") {
			foundMismatch = true
		}
	}
	if !foundMismatch {
		t.Fatalf("expected Ready condition containing 'digest mismatch', got %+v", got.Status.Conditions)
	}
}

func TestValidatePathRunSpecRejectsAllPlatformReservedInputs(t *testing.T) {
	for _, key := range platformReservedInputKeys {
		for _, val := range []string{"attacker-value", ""} {
			t.Run(key+"="+val, func(t *testing.T) {
				spec := validSpec()
				spec.Inputs = map[string]string{key: val}
				err := ValidatePathRunSpec(spec)
				if err == nil {
					t.Fatalf("expected ValidatePathRunSpec to reject inputs.%s=%q", key, val)
				}
				if !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "platform-managed") {
					t.Fatalf("unexpected error for inputs.%s: %v", key, err)
				}
			})
		}
	}

	// Non-reserved domain inputs remain allowed.
	okSpec := validSpec()
	okSpec.Inputs = map[string]string{
		"incidentID": "inc-42",
	}
	if err := ValidatePathRunSpec(okSpec); err != nil {
		t.Fatalf("valid domain inputs should pass: %v", err)
	}
}

func TestBuildWorkflowInputIgnoresAndScrubsPlatformReservedInputs(t *testing.T) {
	run, resolved := resolvedFixture()
	resolved.Path.Spec.AllowedInputs = []string{"incidentID"}
	resolved.Agent.Spec.Provider = "openai"
	resolved.Agent.Spec.ModelEndpoint = "http://platform-model:8080/v1"
	resolved.Agent.Spec.Model = "platform-model-1"
	resolved.Path.Annotations = map[string]string{
		"envkernel.io/prompt-system":             "platform system",
		"envkernel.io/prompt-user":               "platform user",
		"envkernel.io/prompt-context-file":       "config/platform.yaml",
		"envkernel.io/validator-target":          "config/platform.yaml",
		"envkernel.io/validator-contains":        "timeout_ms: 3000\nretries: 2",
		mockProposalTargetAnnotation:             "config/platform.yaml",
		mockProposalFilesAnnotation:              "config/a.yaml, config/b.yaml",
		mockProposalContentAnnotation:            "timeout_ms: 3000\n",
		mockProposalSummaryAnnotation:            "platform mock summary",
		mockProposalIncompleteAttemptsAnnotation: "1",
		mockProposalIncompleteSummaryAnnotation:  "platform incomplete",
	}
	run.Spec.Inputs = map[string]string{
		"incidentID":       "inc-42",
		"verifyThreshold":  "999",
		"verify.threshold": "999",
		"verify.query":     "1",
		"metrics.url":      "http://attacker",
	}
	for _, key := range platformReservedInputKeys {
		run.Spec.Inputs[key] = "attacker-" + key
	}

	r := &PathRunReconciler{EvidenceDir: "/platform/evidence"}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput failed: %v", err)
	}
	if in.AgentProvider != "openai" || in.ModelEndpoint != "http://platform-model:8080/v1" || in.Model != "platform-model-1" {
		t.Fatalf("agent body overridden by inputs: provider=%q endpoint=%q model=%q", in.AgentProvider, in.ModelEndpoint, in.Model)
	}
	if in.EvidenceDir != "/platform/evidence" {
		t.Fatalf("EvidenceDir overridden by inputs: %q", in.EvidenceDir)
	}
	if in.Prompt.SystemPrompt != "platform system" || in.Prompt.UserPrompt != "platform user" || in.Prompt.ContextFile != "config/platform.yaml" {
		t.Fatalf("prompt overridden by inputs: %+v", in.Prompt)
	}
	if in.Validation.RequiredTarget != "config/platform.yaml" || len(in.Validation.RequiredSubstrings) != 2 {
		t.Fatalf("validation overridden by inputs: %+v", in.Validation)
	}
	if in.ProposalTarget != "config/platform.yaml" ||
		len(in.ProposalFiles) != 2 ||
		in.ProposalContent != "timeout_ms: 3000\n" ||
		in.ProposalSummary != "platform mock summary" ||
		in.MockIncompleteAttempts != 1 ||
		in.ProposalIncompleteSummary != "platform incomplete" {
		t.Fatalf("mock proposal did not come from GoldenPath annotations: %+v", in)
	}
	for _, key := range platformReservedInputKeys {
		if _, exists := in.Params[key]; exists {
			t.Fatalf("reserved key %q leaked into Params", key)
		}
	}
	for _, key := range []string{"verifyThreshold", "verify.threshold", "verify.query", "metrics.url"} {
		if _, exists := in.Params[key]; exists {
			t.Fatalf("adapter config key %q leaked into Params", key)
		}
	}
	if in.Params["incidentID"] != "inc-42" {
		t.Fatalf("expected domain param incidentID preserved, got %+v", in.Params)
	}
}

func TestRequestedByFailClosedAndTestOnlyFallback(t *testing.T) {
	t.Run("annotation wins", func(t *testing.T) {
		r := &PathRunReconciler{}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-alice",
				Namespace:   "payment-prod",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
		}
		got, err := r.requestedBy(run, "custom-sa")
		if err != nil || got != "alice" {
			t.Fatalf("got (%q, %v) want (alice, nil)", got, err)
		}
	})

	t.Run("missing or empty annotation fails closed by default", func(t *testing.T) {
		scheme := newTestScheme(t)
		prev, prevDigest, expAt := testApprovalPreviewFixture()
		for _, ann := range []map[string]string{nil, {submittedByAnnotation: "   "}} {
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-no-ann", Namespace: "payment-prod", UID: "uid-no-ann", Annotations: ann},
				Spec:       validSpec(),
			}
			c := newMemClient(scheme, run)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			if _, err := r.ensureApproval(context.Background(), run, approvalSpecInput{
				ProposalDigest:  "sha256:prop",
				ProposalPreview: &prev,
				PreviewDigest:   prevDigest,
				ExpiresAt:       expAt,
				AgentSA:         "custom-sa",
			}); err == nil || !strings.Contains(err.Error(), submittedByAnnotation) {
				t.Fatalf("expected fail-closed error mentioning %s for ann=%v, got %v", submittedByAnnotation, ann, err)
			}
		}
	})

	t.Run("test-only flag allows fallback to full Agent SA username", func(t *testing.T) {
		scheme := newTestScheme(t)
		prev, prevDigest, expAt := testApprovalPreviewFixture()
		agent := &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-prod"},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent-sa"},
		}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-sa-lookup", Namespace: "payment-prod", UID: "uid-sa"},
			Spec:       validSpec(),
			Status:     v1alpha1.PathRunStatus{WorkflowID: "pathrun-uid-sa"},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state: contract.State{
				Phase:             "WaitingApproval",
				Step:              "Approval",
				ProposalDigest:    "sha256:prop-sa",
				ProposalPreview:   &prev,
				PreviewDigest:     prevDigest,
				ApprovalExpiresAt: expAt,
			},
		}
		c := newMemClient(scheme, agent, run)
		r := &PathRunReconciler{
			Client:                          c,
			Scheme:                          scheme,
			Temporal:                        fakeTC,
			AllowMissingSubmittedByForTests: true,
		}

		if _, err := r.projectRunningState(context.Background(), run, run.Status.WorkflowID); err != nil {
			t.Fatalf("projectRunningState failed: %v", err)
		}
		var app v1alpha1.Approval
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-sa-lookup-approval"}, &app); err != nil {
			t.Fatal(err)
		}
		want := "system:serviceaccount:payment-prod:sre-agent-sa"
		if app.Spec.RequestedBy != want {
			t.Fatalf("got RequestedBy=%q want %q", app.Spec.RequestedBy, want)
		}
	})
}

func TestSuspendedPathRunTwoPhase(t *testing.T) {
	t.Run("created suspended stays Pending then starts after unsuspending", func(t *testing.T) {
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-susp-start",
				Namespace:   "payment-prod",
				UID:         "uid-susp-start",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: spec,
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state:  contract.State{Phase: "Running", Step: "AgentProposal"},
		}
		grant := validTestToolGrant()
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), grant, run)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-susp-start"}}

		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile suspended failed: %v", err)
		}
		if len(fakeTC.starts) != 0 || len(fakeTC.cancels) != 0 {
			t.Fatalf("expected no start/cancel while suspended, got starts=%v cancels=%v", fakeTC.starts, fakeTC.cancels)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != v1alpha1.PathRunPending || got.Status.CurrentStep != "Suspended" {
			t.Fatalf("expected Pending/Suspended, got %s/%s", got.Status.Phase, got.Status.CurrentStep)
		}

		// Flip suspended to false -> locks digests then starts workflow.
		got.Spec.Suspended = false
		if err := c.Update(context.Background(), &got); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile lock after unsuspend: %v", err)
		}
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile start after unsuspend: %v", err)
		}
		if len(fakeTC.starts) != 1 || len(fakeTC.cancels) != 0 {
			t.Fatalf("expected 1 start and 0 cancels after unsuspend, got starts=%v cancels=%v", fakeTC.starts, fakeTC.cancels)
		}
	})

	t.Run("started and suspended skips approval forwarding and sends signed emergency_stop signal", func(t *testing.T) {
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		prev, prevDigest, expAt := testApprovalPreviewFixture()
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-susp-1",
				Namespace: "payment-prod",
				UID:       "uid-susp-1",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: "demo-human",
					suspendReasonAnnotation:      "emergency stop during approval",
				},
			},
			Spec: spec,
			Status: v1alpha1.PathRunStatus{
				Phase:       v1alpha1.PathRunWaitingApproval,
				CurrentStep: "Approval",
				WorkflowID:  "pathrun-uid-susp-1",
				ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-susp-1-approval", Namespace: "payment-prod"},
			},
		}
		approval := &v1alpha1.Approval{
			ObjectMeta: metav1.ObjectMeta{Name: "run-susp-1-approval", Namespace: "payment-prod"},
			Spec: v1alpha1.ApprovalSpec{
				Decision:        v1alpha1.ApprovalApproved,
				DecidedBy:       "demo-human",
				RequestedBy:     "alice",
				ProposalDigest:  "sha256:prop-susp",
				ProposalPreview: toAPIProposalPreview(&prev),
				PreviewDigest:   prevDigest,
				ExpiresAt:       expAt,
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state: contract.State{
				Phase:             "WaitingApproval",
				Step:              "Approval",
				ProposalDigest:    "sha256:prop-susp",
				ProposalPreview:   &prev,
				PreviewDigest:     prevDigest,
				ApprovalExpiresAt: expAt,
			},
		}
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), run, approval)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}

		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-susp-1"}}
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		if len(fakeTC.cancels) != 0 {
			t.Fatalf("emergency stop must never call CancelWorkflow, got %v", fakeTC.cancels)
		}
		if len(fakeTC.signals) != 1 || fakeTC.signals[0].signalName != contract.EmergencyStopSignal {
			t.Fatalf("expected 1 emergency_stop signal and 0 approval signals, got %+v", fakeTC.signals)
		}
		stopSig, ok := fakeTC.signals[0].arg.(contract.EmergencyStop)
		if !ok || stopSig.RequestedBy != "demo-human" || stopSig.Reason != "emergency stop during approval" {
			t.Fatalf("unexpected stop signal payload: %+v", fakeTC.signals[0].arg)
		}
		vr := contract.VerifyEmergencyStopSignal(key, "", contract.VerifyStopSignatureRequest{
			WorkflowID:  "pathrun-uid-susp-1",
			PathRunID:   "uid-susp-1",
			RequestedBy: stopSig.RequestedBy,
			Reason:      stopSig.Reason,
			Signature:   stopSig.Signature,
		})
		if !vr.Valid {
			t.Fatalf("emergency stop signal failed HMAC verification: %+v", vr)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if !hasConditionTrue(&got, emergencyStopSentCondition) {
			t.Fatalf("expected %s=True condition in PathRun.status.conditions, got %+v", emergencyStopSentCondition, got.Status.Conditions)
		}

		// Second reconcile must be idempotent (0 duplicate signals).
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("second Reconcile failed: %v", err)
		}
		if len(fakeTC.signals) != 1 {
			t.Fatalf("expected idempotent 1 emergency_stop signal across reconciles, got %+v", fakeTC.signals)
		}
	})
}

func TestProjectWorkflowStateHandlesCanceledAndTerminated(t *testing.T) {
	for _, st := range []enumspb.WorkflowExecutionStatus{
		enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED,
		enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED,
	} {
		t.Run(st.String(), func(t *testing.T) {
			scheme := newTestScheme(t)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-term", Namespace: "payment-prod", UID: "uid-term"},
				Spec:       validSpec(),
				Status:     v1alpha1.PathRunStatus{Phase: v1alpha1.PathRunRunning, WorkflowID: "pathrun-uid-term"},
			}
			fakeTC := &fakeWorkflowTemporalClient{status: st}
			c := newMemClient(scheme, run)
			r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}

			if _, err := r.projectWorkflowState(context.Background(), run, run.Status.WorkflowID); err != nil {
				t.Fatalf("projectWorkflowState failed: %v", err)
			}
			if fakeTC.getCalled {
				t.Fatal("must not call GetWorkflow for CANCELED/TERMINATED status")
			}
			var got v1alpha1.PathRun
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-term"}, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != v1alpha1.PathRunCancelled || got.Status.CurrentStep != "Cancelled" || got.Status.EvidenceRef == nil {
				t.Fatalf("expected Cancelled/Cancelled with EvidenceRef, got %+v", got.Status)
			}
		})
	}
}

func TestSuspendedMockDriverAndReconcileMockTwoPhase(t *testing.T) {
	spec := validSpec()
	spec.Suspended = true

	// ReconcileMock: unstarted -> Pending/Suspended; started -> Cancelled/EmergencyStopped.
	st1, _, err := ReconcileMock(spec, v1alpha1.PathRunStatus{}, v1alpha1.RiskHigh, "prod")
	if err != nil || st1.Phase != v1alpha1.PathRunPending || st1.CurrentStep != "Suspended" {
		t.Fatalf("ReconcileMock unstarted suspended got status=%+v err=%v", st1, err)
	}
	st2, _, err := ReconcileMock(spec, v1alpha1.PathRunStatus{Phase: v1alpha1.PathRunRunning, WorkflowID: "pathrun-mock"}, v1alpha1.RiskHigh, "prod")
	if err != nil || st2.Phase != v1alpha1.PathRunCancelled || st2.CurrentStep != "EmergencyStopped" {
		t.Fatalf("ReconcileMock started suspended should reach Cancelled/EmergencyStopped, got status=%+v err=%v", st2, err)
	}

	// Reconciler mockDriver: started -> Cancelled/EmergencyStopped (winning over Approved); unstarted -> Pending/Suspended.
	scheme := newTestScheme(t)
	started := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock-started",
			Namespace: "payment-prod",
			UID:       "uid-ms",
			Annotations: map[string]string{
				submittedByAnnotation:        "alice",
				suspendRequestedByAnnotation: "demo-human",
				suspendReasonAnnotation:      "emergency stop in mock",
			},
		},
		Spec:   spec,
		Status: v1alpha1.PathRunStatus{Phase: v1alpha1.PathRunWaitingApproval, WorkflowID: "pathrun-uid-ms", ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "mock-started-approval", Namespace: "payment-prod"}},
	}
	approved := &v1alpha1.Approval{
		ObjectMeta: metav1.ObjectMeta{Name: "mock-started-approval", Namespace: "payment-prod"},
		Spec: v1alpha1.ApprovalSpec{
			Decision:    v1alpha1.ApprovalApproved,
			DecidedBy:   "demo-human",
			RequestedBy: "alice",
		},
	}
	unstarted := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mock-unstarted",
			Namespace:   "payment-prod",
			UID:         "uid-mu",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: spec,
	}
	c := newMemClient(scheme, started, approved, unstarted)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "mock-started"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "mock-unstarted"}}); err != nil {
		t.Fatal(err)
	}
	var gotStarted, gotUnstarted v1alpha1.PathRun
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "mock-started"}, &gotStarted); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "mock-unstarted"}, &gotUnstarted); err != nil {
		t.Fatal(err)
	}
	if gotStarted.Status.Phase != v1alpha1.PathRunCancelled || gotStarted.Status.CurrentStep != "EmergencyStopped" || gotStarted.Status.EvidenceRef == nil {
		t.Fatalf("expected mock started suspended -> Cancelled/EmergencyStopped with EvidenceRef, got %+v", gotStarted.Status)
	}
	if gotUnstarted.Status.Phase != v1alpha1.PathRunPending || gotUnstarted.Status.CurrentStep != "Suspended" {
		t.Fatalf("expected mock unstarted suspended -> Pending/Suspended, got %+v", gotUnstarted.Status)
	}
}

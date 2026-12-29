package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/internal/workflow"
	"envkernel.io/kernel/pkg/contract"
)

func TestFakeModelDefaultUnchanged(t *testing.T) {
	srv := httptest.NewServer(newHandler())
	defer srv.Close()

	body := `{"model":"fake-sre-1","messages":[{"role":"user","content":"propose rollback"}]}`
	resp, err := srv.Client().Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status: %d", resp.StatusCode)
	}
	var chat struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&chat); err != nil {
		t.Fatal(err)
	}
	if chat.Model != defaultModel || len(chat.Choices) != 1 || chat.Choices[0].Message.Content != proposalJSON {
		t.Fatalf("default fake-model behavior changed: %+v", chat)
	}
}

func TestFakeModelCorrectionLoopEndToEnd(t *testing.T) {
	t.Setenv("ENVKERNEL_LLM_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	srv := httptest.NewServer(newHandler())
	defer srv.Close()

	testKey := "fake-model-test-" + "hmac-" + "0123456789abcdef"
	t.Setenv(contract.ApprovalHMACKeyEnv, testKey)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflow.PathRunWorkflow)

	act := &workflow.Activities{HTTPClient: srv.Client()}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	applyCalled := false
	verifyCalled := false
	env.RegisterActivityWithOptions(func(_ context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		applyCalled = true
		return contract.ApplyResult{Revision: "rev-llm-2", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
		verifyCalled = true
		return contract.VerifyResult{OK: true, Detail: "verified after LLM correction"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	const pathRunID = "wf-llm-correction-fake-model"
	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(contract.StatusQuery)
		if err != nil {
			t.Fatalf("query status: %v", err)
		}
		var st contract.State
		if err := val.Get(&st); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		if st.ProposalDigest == "" || st.PreviewDigest == "" || st.ApprovalExpiresAt == "" {
			t.Fatalf("expected ProposalDigest/PreviewDigest/ApprovalExpiresAt in WaitingApproval state: %+v", st)
		}
		sig := contract.Approval{
			Approved:       true,
			By:             "approver",
			Reason:         "ok",
			ProposalDigest: st.ProposalDigest,
			PreviewDigest:  st.PreviewDigest,
			ExpiresAt:      st.ApprovalExpiresAt,
		}
		tag, err := contract.SignApprovalSignal(testKey, contract.VerifySignatureRequest{
			WorkflowID:     "default-test-workflow-id",
			PathRunID:      pathRunID,
			Approved:       sig.Approved,
			By:             sig.By,
			ProposalDigest: sig.ProposalDigest,
			PreviewDigest:  sig.PreviewDigest,
			ExpiresAt:      sig.ExpiresAt,
		})
		if err != nil {
			t.Fatalf("sign approval signal: %v", err)
		}
		sig.Signature = tag
		env.SignalWorkflow(contract.ApprovalSignal, sig)
	}, time.Second)

	in := contract.Input{
		PathRunID:     pathRunID,
		EvidenceDir:   t.TempDir(),
		Environment:   "prod",
		Risk:          "High",
		AgentProvider: "openai",
		ModelEndpoint: srv.URL + "/v1",
		Model:         correctionModel,
		Principal:     "payment-prod/sre-agent",
		Resource:      "payment-config",
		ResourceKind:  "GitRepository",
		Tool:          "git-config-rollback",
		ToolGrant:     "git-config-rollback-payment-config",
		RequestedBy:   "alice",
		Steps: []contract.StepSpec{
			{Name: "propose", Type: contract.StepTypeAgent},
			{Name: "gate", Type: contract.StepTypeGate},
			{Name: "approve", Type: contract.StepTypeApproval},
			{Name: "apply", Type: contract.StepTypeTool, Ref: "git-config-rollback", ToolGrant: "git-config-rollback-payment-config"},
			{Name: "verify", Type: contract.StepTypeVerify},
		},
		Prompt: contract.PromptBundle{
			UserPrompt: "Propose rolling back config/payment.yaml to timeout_ms 3000, retries 2, feature_flag stable.",
		},
		Validation: contract.ValidationSpec{
			RequiredTarget:     "config/payment.yaml",
			RequiredSubstrings: []string{"timeout_ms: 3000", "retries: 2", "feature_flag: stable"},
		},
	}

	env.ExecuteWorkflow(workflow.PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Succeeded" || !applyCalled || !verifyCalled {
		t.Fatalf("expected Succeeded with apply+verify, got out=%+v apply=%v verify=%v", out, applyCalled, verifyCalled)
	}

	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	evText := string(evBytes)
	for _, want := range []string{
		`"agentProvider": "openai"`,
		`"model": "fake-sre-correction-1"`,
		"proposal attempt=1",
		"gate=RejectWithFeedback",
		"gate feedback:",
		"proposal attempt=2",
		"gate=RequireApproval",
	} {
		if !strings.Contains(evText, want) {
			t.Fatalf("expected %q in sealed evidence, got:\n%s", want, evText)
		}
	}
}

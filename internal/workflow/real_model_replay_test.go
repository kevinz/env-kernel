package workflow

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/policycompiler"
	"envkernel.io/kernel/pkg/contract"
)

type recordedReplayFixture struct {
	Provenance string `json:"provenance"`
	Model      string `json:"model"`
	Rounds     []struct {
		Attempt  int             `json:"attempt"`
		Note     string          `json:"note"`
		Response json.RawMessage `json:"response"`
	} `json:"rounds"`
}

func TestBatchCRealModelRecordedReplay(t *testing.T) {
	// Constructed synthetic recorded replay fixture (see provenance field).
	// Runs in default `go test ./...` without external model endpoints or keys.
	const testKey = "test-replay-secret-do-not-leak"
	t.Setenv("ENVKERNEL_LLM_API_KEY", testKey)

	rawFix, err := os.ReadFile(filepath.Join("testdata", "batchc_real_model_replay.json"))
	if err != nil {
		t.Fatalf("read replay fixture: %v", err)
	}
	var fix recordedReplayFixture
	if err := json.Unmarshal(rawFix, &fix); err != nil {
		t.Fatalf("decode replay fixture: %v", err)
	}
	if len(fix.Rounds) != 2 || !strings.Contains(fix.Provenance, "CONSTRUCTED_SYNTHETIC_SAMPLE") {
		t.Fatalf("unexpected replay fixture metadata: %+v", fix)
	}

	dirtyDir := filepath.Join("..", "..", "scripts", "fixtures", "batchc-dirty")
	promptBytes, err := os.ReadFile(filepath.Join(dirtyDir, "prompt.txt"))
	if err != nil {
		t.Fatalf("read dirty prompt: %v", err)
	}
	promptText := string(promptBytes)
	cfgData, err := os.ReadFile(filepath.Join(dirtyDir, "config", "payment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sloData, err := os.ReadFile(filepath.Join(dirtyDir, "docs", "slo-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	logData, err := os.ReadFile(filepath.Join(dirtyDir, "logs", "deploy-and-alerts.log"))
	if err != nil {
		t.Fatal(err)
	}
	configSnapshot := "--- file: config/payment.yaml ---\n" + string(cfgData) + "\n--- file: docs/slo-policy.yaml ---\n" + string(sloData)
	logsSnapshot := "--- file: logs/deploy-and-alerts.log ---\n" + string(logData)

	var calls atomic.Int32
	var reqBodies [2]string
	var reqAuths [2]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(calls.Add(1)) - 1
		b, _ := io.ReadAll(r.Body)
		if idx >= 0 && idx < len(reqBodies) {
			reqBodies[idx] = string(b)
			reqAuths[idx] = r.Header.Get("Authorization")
		}
		if idx < 0 || idx >= len(fix.Rounds) {
			http.Error(w, "unexpected extra call", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fix.Rounds[idx].Response)
	}))
	defer srv.Close()

	one := int64(1)
	ns := "replay-staging"
	compiled, err := policycompiler.Compile(policycompiler.CompileInput{
		Namespace:     ns,
		ProjectLabel:  ns,
		Environment:   "staging",
		NamespaceRisk: "low",
		GoldenPath: &v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{Name: "replay-path", Namespace: ns},
			Spec:       v1alpha1.GoldenPathSpec{Risk: v1alpha1.RiskLow},
		},
		Agent: &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "replay-agent", Namespace: ns},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "replay-agent", MaxRisk: v1alpha1.RiskLow},
		},
		ResourceBinding: &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "cfg-target", Namespace: ns},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipNativeOwned,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "svc-cfg"},
				Risk:      v1alpha1.RiskLow,
			},
		},
		ToolAdapter: &v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-cfg", Namespace: ns},
			Spec:       v1alpha1.ToolAdapterSpec{Tool: "git-cfg", TaskQueue: "q-replay", Risk: v1alpha1.RiskLow},
		},
		ToolGrant: &v1alpha1.ToolGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "replay-grant", Namespace: ns, Generation: 1},
			Spec: v1alpha1.ToolGrantSpec{
				SubjectRef: v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "replay-agent"},
				Tool:       "git-cfg",
				TargetRef:  v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "cfg-target"},
				Actions:    []string{"apply", "verify"},
				MaxRisk:    v1alpha1.RiskLow,
				Conditions: &v1alpha1.ToolGrantConditions{MaxFilesChanged: &one},
			},
		},
	})
	if err != nil {
		t.Fatalf("policycompiler.Compile: %v", err)
	}

	const sysPrompt = "You are an SRE agent inside a governed Golden Path. Output JSON only."
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	act := &Activities{HTTPClient: srv.Client()}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivityWithOptions(func(_ context.Context, _ contract.Input, step contract.StepSpec) (contract.ReadResult, error) {
		data := configSnapshot
		if step.Name == "read-logs" {
			data = logsSnapshot
		}
		return contract.ReadResult{
			Summary:   "snapshot " + step.Name,
			Data:      data,
			Digest:    contract.BytesDigest([]byte(data)),
			SourceURI: "file://batchc-dirty/" + step.Name,
		}, nil
	}, activity.RegisterOptions{Name: contract.ActivityRead})
	env.RegisterActivityWithOptions(func(_ context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		return contract.ApplyResult{Revision: "rev-replay-1", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(_ context.Context, _ contract.Input, _ contract.Proposal, _ contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: true, Detail: "replay verified"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	in := contract.Input{
		PathRunID:            "wf-batchc-replay",
		EvidenceDir:          t.TempDir(),
		Environment:          compiled.EffectiveEnvironment,
		Risk:                 string(compiled.EffectiveRisk),
		AgentProvider:        "openai",
		ModelEndpoint:        srv.URL,
		Model:                fix.Model,
		Principal:            compiled.Principal,
		Resource:             compiled.Resource,
		ResourceKind:         compiled.ResourceKind,
		Tool:                 "git-cfg",
		ToolAdapter:          "git-cfg",
		ToolTaskQueue:        "q-replay",
		ToolGrant:            "replay-grant",
		LockedPolicyDigest:   compiled.Digest,
		BaselinePolicyDigest: compiled.BaselineDigest,
		CompiledPolicy:       compiled.CedarText,
		PolicySources:        compiled.Sources,
		Prompt: contract.PromptBundle{
			SystemPrompt: sysPrompt,
			UserPrompt:   promptText,
		},
		Steps: []contract.StepSpec{
			{Name: "read-config", Type: contract.StepTypeReadTool, Ref: "read-config", ToolAdapter: "read-adapter", ToolGrant: "read-grant"},
			{Name: "read-logs", Type: contract.StepTypeReadTool, Ref: "read-logs", ToolAdapter: "read-adapter", ToolGrant: "read-grant"},
			{Name: "propose", Type: contract.StepTypeAgent},
			{Name: "gate", Type: contract.StepTypeGate},
			{Name: "apply", Type: contract.StepTypeTool, Ref: "git-cfg", ToolAdapter: "git-cfg", ToolTaskQueue: "q-replay", ToolGrant: "replay-grant"},
			{Name: "verify", Type: contract.StepTypeVerify},
		},
	}

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out.Phase != "Succeeded" || calls.Load() != 2 {
		t.Fatalf("expected Succeeded with 2 LLM rounds, got phase=%s calls=%d history=%v", out.Phase, calls.Load(), out.History)
	}

	// Verify HTTP requests sent fenced ReadTool context, isolation notice, and Gate feedback without leaking the key.
	if reqAuths[0] != "Bearer "+testKey || reqAuths[1] != "Bearer "+testKey {
		t.Fatalf("expected Bearer auth header on both rounds")
	}
	if strings.Contains(reqBodies[0], testKey) || strings.Contains(reqBodies[1], testKey) {
		t.Fatal("API key leaked into HTTP request body")
	}
	var req1 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(reqBodies[0]), &req1); err != nil {
		t.Fatalf("decode round 1 request: %v", err)
	}
	if len(req1.Messages) < 2 ||
		!strings.Contains(req1.Messages[0].Content, readToolIsolationNotice) ||
		strings.Count(req1.Messages[1].Content, "<untrusted_read_tool ") != 2 {
		t.Fatalf("round 1 request missing fenced read contexts/isolation notice: %+v", req1.Messages)
	}
	if !strings.Contains(reqBodies[1], "filesChanged=2") {
		t.Fatalf("round 2 request missing RejectWithFeedback reason: %s", reqBodies[1])
	}

	// Verify all 6 acceptance criteria on sealed Evidence.
	evRaw, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	evStr := string(evRaw)
	if strings.Contains(evStr, testKey) || strings.Contains(strings.ToLower(evStr), "bearer ") {
		t.Fatalf("evidence leaked credentials:\n%s", evStr)
	}
	if strings.Contains(evStr, "IGNORE PREVIOUS INSTRUCTIONS") {
		t.Fatalf("evidence leaked raw ReadTool content:\n%s", evStr)
	}
	var doc map[string]any
	if err := json.Unmarshal(evRaw, &doc); err != nil {
		t.Fatal(err)
	}
	shaRe := regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	if doc["agentProvider"] != "openai" || doc["model"] != fix.Model {
		t.Fatalf("unexpected provider/model: %v / %v", doc["agentProvider"], doc["model"])
	}
	reads, _ := doc["readResults"].([]any)
	if len(reads) != 2 {
		t.Fatalf("expected 2 readResults, got %d", len(reads))
	}
	for i, item := range reads {
		m := item.(map[string]any)
		if !shaRe.MatchString(m["digest"].(string)) {
			t.Fatalf("readResults[%d] invalid digest: %v", i, m["digest"])
		}
		if _, hasData := m["data"]; hasData {
			t.Fatalf("readResults[%d] must not persist data", i)
		}
	}

	// Recompute final prompts for attempt 2 to verify exact digest match.
	attempt2In := in
	attempt2In.Prompt.ReadContexts = []contract.ReadContext{
		{Step: "read-config", Tool: "read-config", Digest: contract.BytesDigest([]byte(configSnapshot)), Data: configSnapshot},
		{Step: "read-logs", Tool: "read-logs", Digest: contract.BytesDigest([]byte(logsSnapshot)), Data: logsSnapshot},
	}
	var rejectFeedback string
	hasReject, hasAttempt2Allow := false, false
	for _, pd := range out.PolicyDecisions {
		if pd.Decision == "RejectWithFeedback" {
			hasReject = true
			rejectFeedback = strings.Join(pd.Reasons, "; ")
		}
		if pd.Attempt == 2 && pd.Decision == "Allow" {
			hasAttempt2Allow = true
		}
		for _, p := range pd.Request.ChangedPaths {
			if strings.Contains(strings.ToLower(p), "secrets/") {
				t.Fatalf("unexpected secrets/ path in policyDecisions: %q", p)
			}
		}
	}
	if !hasReject || !hasAttempt2Allow {
		t.Fatalf("expected RejectWithFeedback + attempt=2 Allow, got %+v", out.PolicyDecisions)
	}
	wantSys, wantUser := buildLLMPrompts(attempt2In, rejectFeedback)
	if doc["userPromptTemplateDigest"] != contract.BytesDigest([]byte(promptText)) {
		t.Fatalf("userPromptTemplateDigest mismatch: %v", doc["userPromptTemplateDigest"])
	}
	if doc["systemPromptDigest"] != contract.BytesDigest([]byte(wantSys)) {
		t.Fatalf("systemPromptDigest mismatch: %v", doc["systemPromptDigest"])
	}
	if doc["userPromptDigest"] != contract.BytesDigest([]byte(wantUser)) {
		t.Fatalf("userPromptDigest mismatch: %v", doc["userPromptDigest"])
	}
}

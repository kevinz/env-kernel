package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/pkg/contract"
)

type testBroker struct {
	name  string
	issue func(ctx context.Context, req contract.CredentialRequest) (contract.CredentialLease, error)
}

func (b testBroker) Name() string { return b.name }
func (b testBroker) Issue(ctx context.Context, req contract.CredentialRequest) (contract.CredentialLease, error) {
	return b.issue(ctx, req)
}

type funcToolAdapter struct {
	apply  func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error)
	verify func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error)
}

func (a funcToolAdapter) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	return a.apply(ctx, in, p)
}
func (a funcToolAdapter) Verify(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
	if a.verify != nil {
		return a.verify(ctx, in, p, apply)
	}
	return contract.VerifyResult{OK: true, Detail: "verified"}, nil
}
func (a funcToolAdapter) Compensate(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{OK: false, Detail: "not supported"}, nil
}

func baseBrokerWorkflowInput(t *testing.T, id string) contract.Input {
	t.Helper()
	return contract.Input{
		PathRunID:              id,
		EvidenceDir:            t.TempDir(),
		Environment:            "prod",
		Risk:                   "High",
		AgentProvider:          "mock",
		Principal:              "demo-ns/agent",
		Resource:               "demo-target",
		ResourceKind:           "GitRepository",
		Tool:                   "demo-tool",
		ToolAdapter:            "demo-tool",
		ToolTaskQueue:          "demo-queue",
		ToolGrant:              "demo-grant",
		RequestedBy:            "alice",
		Steps:                  standardWriteSteps("demo-tool"),
		LockedGoldenPathDigest: "sha256:gp-locked",
		LockedPolicyDigest:     "sha256:pol-locked",
		Credential: &contract.CredentialSpec{
			Required:  true,
			BrokerRef: "demo-broker",
			Scopes:    []string{"repo:write"},
			MaxTTL:    5 * time.Minute,
			Purpose:   "tool-apply:demo-tool",
		},
		ProposalTarget:  "config/app.yaml",
		ProposalContent: "timeout_ms: 3000\n",
		ProposalSummary: "update config",
	}
}

func runBrokerWorkflow(t *testing.T, in contract.Input, brokered contract.ToolAdapter) contract.Output {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)
	env.RegisterActivityWithOptions(brokered.Apply, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(brokered.Verify, activity.RegisterOptions{Name: contract.ActivityVerify})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, in.PathRunID, "approver", "ok")
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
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
	return out
}

func TestPathRunWorkflowBrokerNormalFlowSealsRefWithoutSecret(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const secret = "super-secret-ephemeral-token-abc123"
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	reg, err := contract.NewBrokerRegistry(testBroker{
		name: "demo-broker",
		issue: func(_ context.Context, req contract.CredentialRequest) (contract.CredentialLease, error) {
			if req.ToolGrant != "demo-grant" {
				t.Fatalf("expected ToolGrant passed to broker, got %q", req.ToolGrant)
			}
			return contract.CredentialLease{
				Ref: contract.CredentialRef{
					Ref:       "cred-demo-001",
					Broker:    "demo-broker",
					Purpose:   req.Purpose,
					Scopes:    req.Scopes,
					IssuedAt:  now,
					ExpiresAt: now.Add(3 * time.Minute),
				},
				Secret: secret,
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotSecret string
	applyCalled := false
	verifyCalled := false
	brokered := &contract.BrokeredToolAdapter{
		Registry: reg,
		Now:      func() time.Time { return now },
		Inner: funcToolAdapter{
			apply: func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
				applyCalled = true
				lease, ok := contract.CredentialLeaseFromContext(ctx)
				if !ok {
					t.Fatal("expected CredentialLease in executor context")
				}
				gotSecret = lease.Secret
				log.Printf("applying with %s", lease)
				return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest}, nil
			},
			verify: func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
				verifyCalled = true
				return contract.VerifyResult{OK: true, Detail: "verified"}, nil
			},
		},
	}

	in := baseBrokerWorkflowInput(t, "wf-broker-ok")
	out := runBrokerWorkflow(t, in, brokered)
	if out.Phase != "Succeeded" || out.Revision != "rev-42" {
		t.Fatalf("expected Succeeded/rev-42, got %+v", out)
	}
	if !applyCalled || !verifyCalled || gotSecret != secret {
		t.Fatalf("expected apply+verify with live secret (apply=%v verify=%v gotSecretLen=%d)", applyCalled, verifyCalled, len(gotSecret))
	}
	if out.CredentialRef == nil || out.CredentialRef.Ref != "cred-demo-001" {
		t.Fatalf("expected CredentialRef on Output, got %+v", out.CredentialRef)
	}
	joined := strings.Join(out.History, "\n")
	if !strings.Contains(joined, "credential issued ref=cred-demo-001 broker=demo-broker purpose=tool-apply:demo-tool") {
		t.Fatalf("expected credential issued history entry, got:\n%s", joined)
	}

	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(evBytes, &doc); err != nil {
		t.Fatalf("unmarshal evidence: %v", err)
	}
	credMap, ok := doc["credentialRef"].(map[string]any)
	if !ok || credMap["ref"] != "cred-demo-001" || credMap["broker"] != "demo-broker" || credMap["purpose"] != "tool-apply:demo-tool" {
		t.Fatalf("expected credentialRef metadata in evidence, got %#v", doc["credentialRef"])
	}
	outBytes, _ := json.Marshal(out)
	for label, content := range map[string]string{
		"evidence": string(evBytes),
		"output":   string(outBytes),
		"history":  joined,
		"logs":     logBuf.String(),
	} {
		if strings.Contains(content, secret) {
			t.Fatalf("%s leaked credential secret value!", label)
		}
	}
}

func TestPathRunWorkflowBrokerDeniedFailClosedWithEvidence(t *testing.T) {
	const leaked = "denied-secret-never-seal"
	reg, _ := contract.NewBrokerRegistry(testBroker{
		name: "demo-broker",
		issue: func(context.Context, contract.CredentialRequest) (contract.CredentialLease, error) {
			return contract.CredentialLease{Secret: leaked}, errors.New("policy rejected scope " + leaked)
		},
	})
	innerCalled := false
	verifyCalled := false
	brokered := &contract.BrokeredToolAdapter{
		Registry: reg,
		Inner: funcToolAdapter{
			apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
				innerCalled = true
				return contract.ApplyResult{Revision: "should-not-run"}, nil
			},
			verify: func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
				verifyCalled = true
				return contract.VerifyResult{OK: true}, nil
			},
		},
	}

	out := runBrokerWorkflow(t, baseBrokerWorkflowInput(t, "wf-broker-deny"), brokered)
	if out.Phase != "Denied" {
		t.Fatalf("expected Denied on broker rejection, got %+v", out)
	}
	if innerCalled || verifyCalled {
		t.Fatalf("inner Apply/Verify must not run after broker denial (apply=%v verify=%v)", innerCalled, verifyCalled)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), "credential broker denied:") {
		t.Fatalf("expected denial reason in evidence, got:\n%s", evBytes)
	}
	if strings.Contains(string(evBytes), leaked) {
		t.Fatalf("evidence leaked denied secret value:\n%s", evBytes)
	}
}

func TestPathRunWorkflowBrokerUnregisteredFailClosedWithEvidence(t *testing.T) {
	emptyReg, _ := contract.NewBrokerRegistry()
	innerCalled := false
	brokered := &contract.BrokeredToolAdapter{
		Registry: emptyReg,
		Inner: funcToolAdapter{
			apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
				innerCalled = true
				return contract.ApplyResult{Revision: "should-not-run"}, nil
			},
		},
	}

	out := runBrokerWorkflow(t, baseBrokerWorkflowInput(t, "wf-broker-missing"), brokered)
	if out.Phase != "Denied" || innerCalled {
		t.Fatalf("expected Denied with no inner Apply, got phase=%s innerCalled=%v", out.Phase, innerCalled)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), contract.ErrBrokerNotRegistered.Error()) {
		t.Fatalf("expected unregistered broker reason in evidence, got:\n%s", evBytes)
	}
}

func TestPathRunWorkflowExpiredCredentialRejectedByExecutor(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("already expired lease rejected before Apply", func(t *testing.T) {
		const secret = "expired-tok-value-999"
		reg, _ := contract.NewBrokerRegistry(testBroker{
			name: "demo-broker",
			issue: func(context.Context, contract.CredentialRequest) (contract.CredentialLease, error) {
				return contract.CredentialLease{
					Ref: contract.CredentialRef{
						Ref:       "cred-expired",
						Broker:    "demo-broker",
						IssuedAt:  now.Add(-5 * time.Minute),
						ExpiresAt: now.Add(-1 * time.Second),
					},
					Secret: secret,
				}, nil
			},
		})
		innerCalled := false
		brokered := &contract.BrokeredToolAdapter{
			Registry: reg,
			Now:      func() time.Time { return now },
			Inner: funcToolAdapter{
				apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					innerCalled = true
					return contract.ApplyResult{Revision: "should-not-run"}, nil
				},
			},
		}
		out := runBrokerWorkflow(t, baseBrokerWorkflowInput(t, "wf-broker-expired"), brokered)
		if out.Phase != "Denied" || innerCalled {
			t.Fatalf("expected Denied and no Apply on expired lease, got phase=%s innerCalled=%v", out.Phase, innerCalled)
		}
		evBytes, err := os.ReadFile(out.Evidence)
		if err != nil {
			t.Fatalf("read sealed evidence: %v", err)
		}
		if !strings.Contains(string(evBytes), contract.ErrCredentialExpired.Error()) {
			t.Fatalf("expected expiry reason in evidence, got:\n%s", evBytes)
		}
		if strings.Contains(string(evBytes), secret) {
			t.Fatalf("evidence leaked expired token value:\n%s", evBytes)
		}
	})

	t.Run("lease expires after issuance rejected before use", func(t *testing.T) {
		lease := contract.CredentialLease{
			Ref: contract.CredentialRef{
				Ref:       "cred-short",
				Broker:    "demo-broker",
				IssuedAt:  now,
				ExpiresAt: now.Add(10 * time.Second),
			},
			Secret: "short-lived-token",
		}
		if err := lease.Validate(now, 5*time.Minute); err != nil {
			t.Fatalf("expected valid at issuance time: %v", err)
		}
		later := now.Add(11 * time.Second)
		if err := lease.Validate(later, 5*time.Minute); !errors.Is(err, contract.ErrCredentialExpired) {
			t.Fatalf("expected ErrCredentialExpired after expiry, got %v", err)
		}
	})

	t.Run("lease exceeding maxTTL rejected before Apply", func(t *testing.T) {
		reg, _ := contract.NewBrokerRegistry(testBroker{
			name: "demo-broker",
			issue: func(context.Context, contract.CredentialRequest) (contract.CredentialLease, error) {
				return contract.CredentialLease{
					Ref: contract.CredentialRef{
						Ref:       "cred-too-long",
						Broker:    "demo-broker",
						IssuedAt:  now,
						ExpiresAt: now.Add(30 * time.Minute),
					},
					Secret: "too-long-token",
				}, nil
			},
		})
		innerCalled := false
		brokered := &contract.BrokeredToolAdapter{
			Registry: reg,
			Now:      func() time.Time { return now },
			Inner: funcToolAdapter{
				apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					innerCalled = true
					return contract.ApplyResult{Revision: "should-not-run"}, nil
				},
			},
		}
		out := runBrokerWorkflow(t, baseBrokerWorkflowInput(t, "wf-broker-ttl"), brokered)
		if out.Phase != "Denied" || innerCalled {
			t.Fatalf("expected Denied on overlong TTL lease, got phase=%s innerCalled=%v", out.Phase, innerCalled)
		}
		evBytes, err := os.ReadFile(out.Evidence)
		if err != nil {
			t.Fatalf("read sealed evidence: %v", err)
		}
		if !strings.Contains(string(evBytes), "exceeds ceiling") {
			t.Fatalf("expected ceiling violation in evidence, got:\n%s", evBytes)
		}
	})
}

func TestPathRunWorkflowNoCredentialRequiredUnchanged(t *testing.T) {
	emptyReg, _ := contract.NewBrokerRegistry()
	applyCalled := false
	brokered := &contract.BrokeredToolAdapter{
		Registry: emptyReg,
		Inner: funcToolAdapter{
			apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
				applyCalled = true
				return contract.ApplyResult{Revision: "rev-unbrokered"}, nil
			},
		},
	}
	in := baseBrokerWorkflowInput(t, "wf-no-cred")
	in.Credential = nil
	out := runBrokerWorkflow(t, in, brokered)
	if out.Phase != "Succeeded" || out.Revision != "rev-unbrokered" || !applyCalled {
		t.Fatalf("expected non-credentialed path unchanged, got out=%+v applyCalled=%v", out, applyCalled)
	}
	if out.CredentialRef != nil {
		t.Fatalf("expected nil CredentialRef on unbrokered path, got %+v", out.CredentialRef)
	}
}

func TestPathRunWorkflowUnwrappedExecutorRejectedWhenCredentialRequired(t *testing.T) {
	unwrapped := funcToolAdapter{
		apply: func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
			return contract.ApplyResult{Revision: "rev-missing-ref"}, nil
		},
	}
	out := runBrokerWorkflow(t, baseBrokerWorkflowInput(t, "wf-unwrapped"), unwrapped)
	if out.Phase != "Denied" {
		t.Fatalf("expected Denied when unwrapped executor returns no CredentialRef, got %+v", out)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), "executor returned no credential reference") {
		t.Fatalf("expected missing credential reference reason in evidence, got:\n%s", evBytes)
	}
}

package evidencebundle

import (
	"strings"
	"testing"
)

func sampleObservations() RunObservations {
	t := true
	return RunObservations{
		Mode:                      "cluster",
		ClusterName:               "env-kernel",
		Commit:                    "cd59d8c",
		GeneratedAt:               "2026-12-28T10:00:00Z",
		SnapshotFreshnessSeconds:  10,
		AntiSelfApprovalBlocked:   true,
		SyncNoTokenHTTPStatus:     401,
		SyncWrongTokenHTTPStatus:  401,
		NetworkPolicyRogueBlocked: &t,
		NetworkPolicyRogueDNSOK:   &t,
		Act1: Act1Obs{
			Timestamp:         "2026-12-28T10:00:01Z",
			ApprovalRVBefore:  "101",
			ApprovalRVAfter:   "102",
			BindingRVBefore:   "103",
			BindingRVAfter:    "104",
			ResourceBindingRV: "105",
			PhaseBefore:       "PendingApproval",
			PhaseAfter:        "Active",
			BoundBefore:       false,
			BoundAfter:        true,
			BindingDigest:     "sha256:bind1",
			PolicyDigest:      "sha256:pol1",
			Passed:            true,
			EvalCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:02Z",
				Operation:              "ops/evaluate-change",
				HTTPStatus:             200,
				Decision:               "Allow",
				ReasonCode:             "OK",
				CorrelationID:          "probe-act1:1",
				CredentialRef:          "obo-cred-111",
				ProviderEvidenceID:     "prov-ev-111",
				ProviderEvidenceDigest: "sha256:ev111",
				ProviderPolicyDigest:   "sha256:pol1",
				ConsumerEvidence:       "dataplane-probe:probe-act1:1",
			},
		},
		Act3: Act3Obs{
			Timestamp:          "2026-12-28T10:00:05Z",
			ExportRVBefore:     "201",
			ExportRVAfter:      "202",
			PolicyDigestBefore: "sha256:pol1",
			PolicyDigestAfter:  "sha256:pol2",
			Passed:             true,
			OverrideCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:06Z",
				Operation:              "ops/freeze-override",
				HTTPStatus:             403,
				Decision:               "Deny",
				ReasonCode:             "ProviderPolicyDenied",
				CorrelationID:          "probe-act3-deny:1",
				CredentialRef:          "obo-cred-222",
				ProviderEvidenceID:     "prov-ev-222",
				ProviderEvidenceDigest: "sha256:ev222",
				ProviderPolicyDigest:   "sha256:pol2",
				ConsumerEvidence:       "dataplane-probe:probe-act3-deny:1",
			},
			EvalCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:07Z",
				Operation:              "ops/evaluate-change",
				HTTPStatus:             200,
				Decision:               "Allow",
				ReasonCode:             "OK",
				CorrelationID:          "probe-act3-allow:1",
				CredentialRef:          "obo-cred-223",
				ProviderEvidenceID:     "prov-ev-223",
				ProviderEvidenceDigest: "sha256:ev223",
				ProviderPolicyDigest:   "sha256:pol2",
				ConsumerEvidence:       "dataplane-probe:probe-act3-allow:1",
			},
		},
		Act6: Act6Obs{
			Timestamp:     "2026-12-28T10:00:10Z",
			ControllerRV0: "301",
			ControllerRV1: "302",
			MaxStalenessS: 10,
			Passed:        true,
			StaleCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:22Z",
				Operation:              "ops/evaluate-change",
				HTTPStatus:             503,
				Decision:               "Deny",
				ReasonCode:             "SnapshotStale",
				CorrelationID:          "probe-act6-stale:1",
				CredentialRef:          "obo-cred-111",
				ProviderEvidenceID:     "prov-ev-333",
				ProviderEvidenceDigest: "sha256:ev333",
				ProviderPolicyDigest:   "sha256:pol2",
				ConsumerEvidence:       "dataplane-probe:probe-act6-stale:1",
				Message:                "provider snapshot stale: snapshotAgeSeconds=12.410 maxSyncStalenessSeconds=10.000 lastSequence=5",
			},
			RecoveredCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:28Z",
				Operation:              "ops/evaluate-change",
				HTTPStatus:             200,
				Decision:               "Allow",
				ReasonCode:             "OK",
				CorrelationID:          "probe-act6-rec:1",
				CredentialRef:          "obo-cred-111",
				ProviderEvidenceID:     "prov-ev-334",
				ProviderEvidenceDigest: "sha256:ev334",
				ProviderPolicyDigest:   "sha256:pol2",
				ConsumerEvidence:       "dataplane-probe:probe-act6-rec:1",
			},
		},
		Act4: Act4Obs{
			Timestamp:         "2026-12-28T10:00:30Z",
			ApprovalRVBefore:  "102",
			ApprovalRVAfter:   "401",
			BindingRVBefore:   "104",
			BindingRVAfter:    "402",
			ResourceBindingRV: "403",
			PhaseBefore:       "Active",
			PhaseAfter:        "Revoked",
			BoundBefore:       true,
			BoundAfter:        false,
			Passed:            true,
			ReplayCall: CallObservation{
				Timestamp:              "2026-12-28T10:00:33Z",
				Operation:              "ops/evaluate-change",
				HTTPStatus:             403,
				Decision:               "Deny",
				ReasonCode:             "BindingRevoked",
				CorrelationID:          "probe-act4-replay:1",
				CredentialRef:          "obo-cred-111",
				ProviderEvidenceID:     "prov-ev-444",
				ProviderEvidenceDigest: "sha256:ev444",
				ProviderPolicyDigest:   "sha256:pol2",
				ConsumerEvidence:       "dataplane-probe:probe-act4-replay:1",
			},
		},
	}
}

func TestBuildAndValidateBundleCausalChainAndSecretHygiene(t *testing.T) {
	obs := sampleObservations()
	b, err := BuildBundle(obs)
	if err != nil {
		t.Fatalf("BuildBundle failed: %v", err)
	}
	if !b.Verdict.Passed || b.Verdict.TotalScripts != 4 || b.Verdict.PassedScripts != 4 {
		t.Fatalf("unexpected bundle verdict: %+v", b.Verdict)
	}
	// Verify snapshotAgeSeconds was parsed from measured message into Act 6 GateVerdict.
	var staleAge *float64
	for _, sc := range b.Scripts {
		if sc.ID == "act6-controller-outage" {
			staleAge = sc.Events[2].Gate.SnapshotAgeSeconds
		}
	}
	if staleAge == nil || *staleAge != 12.410 {
		t.Fatalf("expected parsed snapshotAgeSeconds=12.410, got %v", staleAge)
	}

	// Verify secret leak rejection (raw JWT prefix or sync token).
	leaked := b
	jwtLike := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.fake.sig"
	leaked.Scripts[0].Events[2].EvidenceRef.CredentialRef = &jwtLike
	if err := Validate(leaked, nil); err == nil || !strings.Contains(err.Error(), "secret hygiene") {
		t.Fatalf("expected secret hygiene failure on JWT leak, got %v", err)
	}

	// Verify causal chain rejection when agentBehavior is missing.
	incomplete := b
	copiedEvents := append([]Event(nil), b.Scripts[0].Events...)
	copiedEvents[0].AgentBehavior = ""
	copiedScripts := append([]Script(nil), b.Scripts...)
	copiedScripts[0].Events = copiedEvents
	incomplete.Scripts = copiedScripts
	if err := Validate(incomplete, nil); err == nil || !strings.Contains(err.Error(), "agentBehavior") {
		t.Fatalf("expected validation error for missing agentBehavior, got %v", err)
	}
}

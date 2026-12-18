package cedarpolicy

import "testing"

func TestSecretsDeniedEvenWhenApproved(t *testing.T) {
	r, err := Evaluate(Input{Environment: "prod", Risk: "High", Approved: true, ProposalComplete: true, FilesChanged: 1, ChangedPaths: []string{"secrets/api-key.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Deny {
		t.Fatalf("got %s", r.Decision)
	}
}

func TestProdHighRiskRequiresApprovalThenAllows(t *testing.T) {
	base := Input{Environment: "prod", Risk: "High", ProposalComplete: true, FilesChanged: 1, ChangedPaths: []string{"config/payment.yaml"}}
	r, err := Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RequireApproval {
		t.Fatalf("pre-approval got %s", r.Decision)
	}
	base.Approved = true
	r, err = Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Allow {
		t.Fatalf("post-approval got %s", r.Decision)
	}
}

func TestIncompleteRejectedWithFeedback(t *testing.T) {
	r, err := Evaluate(Input{Environment: "prod", Risk: "High", ProposalComplete: false, FilesChanged: 1, ChangedPaths: []string{"config/payment.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RejectWithFeedback {
		t.Fatalf("got %s", r.Decision)
	}
}

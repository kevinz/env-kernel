package contract

import (
	"strings"
	"testing"
)

func TestProposalDigestCanonical(t *testing.T) {
	baseIn := Input{
		Tool:        "config-tool",
		ToolAdapter: "config-adapter",
	}
	baseProp := Proposal{
		Target:  "config/app.yaml",
		Files:   []string{"config/app.yaml"},
		Content: "timeout_ms: 3000\n",
		Summary: "restore defaults",
	}

	d0 := ProposalDigest(baseIn, baseProp)
	if !strings.HasPrefix(d0, "sha256:") || len(d0) != len("sha256:")+64 {
		t.Fatalf("unexpected digest format: %q", d0)
	}
	if dAgain := ProposalDigest(baseIn, baseProp); dAgain != d0 {
		t.Fatalf("same input must yield same digest: %q vs %q", d0, dAgain)
	}

	// nil Files and empty []string{} normalize to the same digest.
	nilFiles := baseProp
	nilFiles.Files = nil
	emptyFiles := baseProp
	emptyFiles.Files = []string{}
	if ProposalDigest(baseIn, nilFiles) != ProposalDigest(baseIn, emptyFiles) {
		t.Fatal("nil Files and empty []string{} must produce identical digest")
	}

	cases := []struct {
		name string
		in   Input
		p    Proposal
	}{
		{
			name: "only Files changed",
			in:   baseIn,
			p: Proposal{
				Target:  baseProp.Target,
				Files:   []string{"config/other.yaml"},
				Content: baseProp.Content,
				Summary: baseProp.Summary,
			},
		},
		{
			name: "only Content changed",
			in:   baseIn,
			p: Proposal{
				Target:  baseProp.Target,
				Files:   baseProp.Files,
				Content: "timeout_ms: 4000\n",
				Summary: baseProp.Summary,
			},
		},
		{
			name: "only Summary changed",
			in:   baseIn,
			p: Proposal{
				Target:  baseProp.Target,
				Files:   baseProp.Files,
				Content: baseProp.Content,
				Summary: "different summary",
			},
		},
		{
			name: "only Tool changed",
			in:   Input{Tool: "other-tool", ToolAdapter: baseIn.ToolAdapter},
			p:    baseProp,
		},
		{
			name: "only ToolAdapter changed",
			in:   Input{Tool: baseIn.Tool, ToolAdapter: "other-adapter"},
			p:    baseProp,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProposalDigest(tc.in, tc.p); got == d0 {
				t.Fatalf("%s did not change digest (both %q)", tc.name, got)
			}
		})
	}

	// Files order is preserved (not sorted).
	pOrder1 := baseProp
	pOrder1.Files = []string{"a.yaml", "b.yaml"}
	pOrder2 := baseProp
	pOrder2.Files = []string{"b.yaml", "a.yaml"}
	if ProposalDigest(baseIn, pOrder1) == ProposalDigest(baseIn, pOrder2) {
		t.Fatal("reordering Files must change digest (Files must not be sorted)")
	}

	// Boundary splits must produce distinct digests.
	splitTC1 := Proposal{Target: "ab", Files: []string{"x"}, Content: "c", Summary: "s"}
	splitTC2 := Proposal{Target: "a", Files: []string{"x"}, Content: "bc", Summary: "s"}
	if ProposalDigest(baseIn, splitTC1) == ProposalDigest(baseIn, splitTC2) {
		t.Fatal("Target/Content boundary split collision detected")
	}

	splitF1 := Proposal{Target: "t", Files: []string{"ab", "c"}, Content: "x", Summary: "s"}
	splitF2 := Proposal{Target: "t", Files: []string{"a", "bc"}, Content: "x", Summary: "s"}
	if ProposalDigest(baseIn, splitF1) == ProposalDigest(baseIn, splitF2) {
		t.Fatal("Files element boundary split collision detected")
	}
}

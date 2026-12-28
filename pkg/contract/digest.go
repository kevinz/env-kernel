package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

type canonicalProposal struct {
	Target      string   `json:"target"`
	Files       []string `json:"files"`
	Content     string   `json:"content"`
	Summary     string   `json:"summary"`
	Tool        string   `json:"tool"`
	ToolAdapter string   `json:"toolAdapter"`
}

// ProposalDigest computes the canonical SHA-256 digest ("sha256:<hex>") over
// the fixed-order JSON encoding of Target, Files (nil normalized to [], order
// preserved), Content, Summary, Tool, and ToolAdapter.
//
// Security boundary: Approval binds only this opaque digest today (no
// human-readable diff preview / blind-signing risk, no Temporal signal sender
// authentication, and no Approval TTL). See README.md and DEMO.md for the full
// honest-boundary disclosures.
func ProposalDigest(in Input, p Proposal) string {
	files := p.Files
	if files == nil {
		files = []string{}
	}
	payload, err := json.Marshal(canonicalProposal{
		Target:      p.Target,
		Files:       files,
		Content:     p.Content,
		Summary:     p.Summary,
		Tool:        in.Tool,
		ToolAdapter: in.ToolAdapter,
	})
	if err != nil {
		panic(fmt.Sprintf("contract.ProposalDigest marshal: %v", err))
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

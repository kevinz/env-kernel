package workflow

import "testing"

func TestParseLLMProposalValid(t *testing.T) {
	raw := "```json\n{\"complete\":true,\"files\":[\"config/payment.yaml\"],\"target\":\"config/payment.yaml\",\"content\":\"timeout_ms: 3000\\nretries: 2\\nfeature_flag: stable\\n\",\"summary\":\"rollback\"}\n```"
	p := parseLLMProposal(1, "openai:test", raw)
	if !p.Complete || p.Target != "config/payment.yaml" || p.Digest == "" {
		t.Fatalf("unexpected proposal: %+v", p)
	}
}

func TestParseLLMProposalGarbageIsIncomplete(t *testing.T) {
	p := parseLLMProposal(1, "openai:test", "I think we should restart it")
	if p.Complete {
		t.Fatalf("garbage must be incomplete for gate feedback: %+v", p)
	}
}

func TestParseLLMProposalWrongContentIsIncomplete(t *testing.T) {
	raw := `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 9999\n","summary":"x"}`
	p := parseLLMProposal(2, "openai:test", raw)
	if p.Complete {
		t.Fatalf("wrong rollback content must be incomplete: %+v", p)
	}
}

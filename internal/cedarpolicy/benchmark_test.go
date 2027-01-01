package cedarpolicy

import (
	"fmt"
	"strings"
	"testing"
)

func buildBenchPolicy(extraForbids int) string {
	var b strings.Builder
	b.WriteString(policyText)
	b.WriteString("\n")
	for i := 0; i < extraForbids; i++ {
		fmt.Fprintf(&b, `
@id("grant:bench:forbid-path-%d")
@reason("bench forbidden path %d")
forbid (principal, action == Action::"apply", resource)
when { context.path == "restricted/dir-%d" || context.path like "restricted/dir-%d/*" };
`, i, i, i, i)
	}
	return b.String()
}

func makePaths(n int) []string {
	paths := make([]string, n)
	for i := 0; i < n; i++ {
		paths[i] = fmt.Sprintf("config/service-%d.yaml", i)
	}
	return paths
}

func BenchmarkEvaluateCompiled(b *testing.B) {
	ruleCounts := []int{1, 50, 200}
	pathCounts := []int{1, 5, 10}
	states := []struct {
		name   string
		mutate func(*Input)
	}{
		{name: "Allow", mutate: func(in *Input) { in.Approved = true }},
		{name: "RequireApproval", mutate: func(in *Input) { in.Approved = false }},
		{name: "RejectWithFeedback", mutate: func(in *Input) { in.Approved = true; in.ProposalComplete = false }},
		{name: "Deny", mutate: func(in *Input) {
			in.Approved = true
			in.ChangedPaths = append(in.ChangedPaths[:len(in.ChangedPaths)-1], "restricted/dir-0/secret.yaml")
		}},
		{name: "DenyWorstCase5Probes", mutate: func(in *Input) {
			in.Approved = false
			in.ProposalComplete = false
			if in.FilesChanged < 2 {
				in.FilesChanged = 2
			}
			in.ChangedPaths = append(in.ChangedPaths[:len(in.ChangedPaths)-1], "restricted/dir-0/secret.yaml")
		}},
	}

	for _, rc := range ruleCounts {
		src := buildBenchPolicy(rc)
		ev, err := NewEvaluator(fmt.Sprintf("bench-%d", rc), src)
		if err != nil {
			b.Fatalf("compile bench policy (%d rules): %v", rc, err)
		}
		for _, pc := range pathCounts {
			for _, st := range states {
				name := fmt.Sprintf("rules=%d/paths=%d/%s", rc, pc, st.name)
				in := Input{
					Principal:        "payment-prod/sre-agent",
					Resource:         "payment-api-config",
					ResourceKind:     "GitRepository",
					Environment:      "prod",
					Risk:             "High",
					ProposalComplete: true,
					FilesChanged:     pc,
					ChangedPaths:     makePaths(pc),
				}
				st.mutate(&in)
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if _, err := ev.Evaluate(in); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

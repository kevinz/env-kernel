// Package providergate implements the Provider Boundary Gate:
// OBO token verification -> live binding liveness -> local Cedar evaluation ->
// authoritative quota/rate limit -> independent Provider audit & ProviderReceipt.
package providergate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
)

// PolicyBundle holds a compiled, AST-verified Provider Cedar policy set.
type PolicyBundle struct {
	CedarText string
	Digest    string
	PolicySet *cedar.PolicySet
}

// CompileExportPolicy compiles a ServiceExport's operations whitelist and
// policyBaseline tightening rules into a forbid-only Cedar PolicySet.
func CompileExportPolicy(exp model.ServiceExport) (*PolicyBundle, error) {
	maxItems := exp.Spec.PolicyBaseline.MaxItemsPerRequest
	if maxItems <= 0 {
		maxItems = 10
	}
	resourceID := exp.Namespace + "/" + exp.Name

	ops := make([]string, 0, len(exp.Spec.API.Operations))
	for _, op := range exp.Spec.API.Operations {
		trimmed := strings.TrimSpace(op.Path)
		if trimmed != "" {
			ops = append(ops, trimmed)
		}
	}
	sort.Strings(ops)

	forbids := make([]string, 0, len(exp.Spec.PolicyBaseline.ForbidOperations))
	for _, op := range exp.Spec.PolicyBaseline.ForbidOperations {
		trimmed := strings.TrimSpace(op)
		if trimmed != "" {
			forbids = append(forbids, trimmed)
		}
	}
	sort.Strings(forbids)

	var b strings.Builder
	b.WriteString(fmt.Sprintf(`@id("provider:baseline-permit")
permit (
    principal,
    action == Action::"invoke",
    resource == ServiceExport::%s
) when {
    context.itemCount <= %d
};
`, strconv.Quote(resourceID), maxItems))

	expectedForbids := 0
	if len(ops) > 0 {
		clauses := make([]string, 0, len(ops))
		for _, op := range ops {
			clauses = append(clauses, fmt.Sprintf("context.operation == %s", strconv.Quote(op)))
		}
		b.WriteString(fmt.Sprintf(`
@id("provider:exported-ops-only")
forbid (
    principal,
    action == Action::"invoke",
    resource
) unless {
    %s
};
`, strings.Join(clauses, " ||\n    ")))
		expectedForbids++
	}

	for _, op := range forbids {
		b.WriteString(fmt.Sprintf(`
@id(%s)
forbid (
    principal,
    action == Action::"invoke",
    resource
) when {
    context.operation == %s
};
`, strconv.Quote("provider:forbid-op:"+op), strconv.Quote(op)))
		expectedForbids++
	}

	text := b.String()
	ps, err := cedar.NewPolicySetFromBytes("provider-policy", []byte(text))
	if err != nil {
		return nil, fmt.Errorf("compile provider cedar policy: %w", err)
	}

	permitCount := 0
	forbidCount := 0
	for _, p := range ps.All() {
		switch p.Effect() {
		case cedar.Permit:
			permitCount++
		case cedar.Forbid:
			forbidCount++
		}
	}
	if permitCount != 1 || forbidCount != expectedForbids {
		return nil, fmt.Errorf("provider cedar invariant violated: got permits=%d forbids=%d want permits=1 forbids=%d",
			permitCount, forbidCount, expectedForbids)
	}

	return &PolicyBundle{
		CedarText: text,
		Digest:    binding.ComputeProviderPolicyDigest(exp),
		PolicySet: ps,
	}, nil
}

// Evaluate checks a single invocation against the compiled Provider Cedar policy.
// It returns (allowed, reasonCode). It never returns raw Cedar policy source.
func (p *PolicyBundle) Evaluate(principal, exportRef, operation string, itemCount int64) (bool, string) {
	if p == nil || p.PolicySet == nil {
		return false, "ProviderPolicyMissing"
	}
	req := cedar.Request{
		Principal: cedar.NewEntityUID("Agent", cedar.String(principal)),
		Action:    cedar.NewEntityUID("Action", "invoke"),
		Resource:  cedar.NewEntityUID("ServiceExport", cedar.String(exportRef)),
		Context: cedar.NewRecord(cedar.RecordMap{
			"operation": cedar.String(operation),
			"itemCount": cedar.Long(itemCount),
		}),
	}
	decision, diag := cedar.Authorize(p.PolicySet, cedar.EntityMap{}, req)
	if decision == cedar.Allow {
		return true, "OK"
	}
	if len(diag.Errors) > 0 {
		return false, "ProviderPolicyEvalError"
	}
	return false, "ProviderPolicyDenied"
}

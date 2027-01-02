// Package policycompiler compiles declarative Project / GoldenPath /
// AgentDefinition / ResourceBinding / ToolAdapter / ToolGrant inputs into a
// flattened Cedar policy document whose tightening layer contains ONLY forbid
// statements (ADR-0007).
//
// Because the embedded platform baseline policy is appended verbatim and the
// compiler never emits permit statements, Cedar's forbid-overrides-permit
// semantics algebraically enforce Allow(Baseline U Compiled) <= Allow(Baseline).
package policycompiler

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/pkg/contract"
)

const (
	// CompilerVersion identifies the policy compiler output schema recorded in Evidence.
	CompilerVersion = "v1"

	// BaselineMaxFilesChanged mirrors the immutable platform baseline limit.
	BaselineMaxFilesChanged = cedarpolicy.BaselineMaxFilesChanged

	// MaxPathRules bounds forbidPaths and allowedPaths slices to protect Temporal
	// payload size and compilation latency.
	MaxPathRules = 64

	// MaxPathPatternLen bounds a single path pattern length.
	MaxPathPatternLen = 256

	// MaxEnvironments bounds ToolGrant.spec.conditions.environments length.
	MaxEnvironments = 32

	// ReasonRelaxationRejected is returned when a declaration tries to relax
	// the immutable platform baseline.
	ReasonRelaxationRejected = "PolicyRelaxationRejected"

	// ReasonCompileFailed is returned for invalid declarations, risk violations,
	// or compiler invariant failures.
	ReasonCompileFailed = "PolicyCompileFailed"

	// ReasonReadGrantConditionUnsupported is returned when a ToolGrant matched
	// for a ReadTool step declares write-only conditions that cannot be enforced
	// on pre-Gate reads.
	ReasonReadGrantConditionUnsupported = "ReadGrantConditionUnsupported"

	// ReasonReadGrantEnvironmentDenied is returned when a ReadTool grant's
	// conditions.environments allowlist excludes the effective environment.
	ReasonReadGrantEnvironmentDenied = "ReadGrantEnvironmentDenied"

	// ReasonGrantEnvironmentDenied is returned by control-plane resolution when
	// a write ToolGrant's conditions.environments allowlist excludes the
	// effective environment.
	ReasonGrantEnvironmentDenied = "GrantEnvironmentDenied"
)

var (
	envRe          = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	identRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	entityNameRe   = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	pathPatternRe  = regexp.MustCompile(`^[A-Za-z0-9._/*-]+$`)
	riskOrderSlice = []v1alpha1.RiskLevel{
		v1alpha1.RiskLow,
		v1alpha1.RiskMedium,
		v1alpha1.RiskHigh,
		v1alpha1.RiskCritical,
	}
)

// CompileError carries a structured failure reason for PathRun status and Evidence.
type CompileError struct {
	Reason string
	Err    error
}

func (e *CompileError) Error() string { return e.Err.Error() }
func (e *CompileError) Unwrap() error { return e.Err }

func relaxationErr(format string, args ...any) error {
	return &CompileError{Reason: ReasonRelaxationRejected, Err: fmt.Errorf(format, args...)}
}

func compileErr(format string, args ...any) error {
	return &CompileError{Reason: ReasonCompileFailed, Err: fmt.Errorf(format, args...)}
}

func readCondUnsupportedErr(format string, args ...any) error {
	return &CompileError{Reason: ReasonReadGrantConditionUnsupported, Err: fmt.Errorf(format, args...)}
}

func readEnvDeniedErr(format string, args ...any) error {
	return &CompileError{Reason: ReasonReadGrantEnvironmentDenied, Err: fmt.Errorf(format, args...)}
}

// CompileInput supplies the complete control-plane snapshot needed to flatten
// and compile a PathRun's policy at digest lock time.
type CompileInput struct {
	Namespace       string
	ProjectLabel    string
	Environment     string
	NamespaceRisk   string
	GoldenPath      *v1alpha1.GoldenPath
	Agent           *v1alpha1.AgentDefinition
	ResourceBinding *v1alpha1.ResourceBinding
	ResourceKind    string // fallback when ResourceBinding.Spec.TargetRef.Kind is empty
	ReadOnly        bool   // true when GoldenPath has no Tool step
	ToolAdapter     *v1alpha1.ToolAdapter
	ToolGrant       *v1alpha1.ToolGrant
	ReadToolGrants  []*v1alpha1.ToolGrant
}

// CompiledPolicy is the immutable, verified policy bundle pinned into Temporal
// input and sealed into EvidenceBundle.
type CompiledPolicy struct {
	CedarText            string
	Digest               string
	BaselineDigest       string
	EffectiveEnvironment string
	EffectiveRisk        v1alpha1.RiskLevel
	Principal            string
	ResourceKind         string
	Resource             string
	Sources              *contract.PolicySources
}

// RiskRank maps a canonical RiskLevel to its ordinal rank (Low=1 .. Critical=4).
func RiskRank(r v1alpha1.RiskLevel) (int, bool) {
	switch r {
	case v1alpha1.RiskLow:
		return 1, true
	case v1alpha1.RiskMedium:
		return 2, true
	case v1alpha1.RiskHigh:
		return 3, true
	case v1alpha1.RiskCritical:
		return 4, true
	default:
		return 0, false
	}
}

// NormalizeRisk accepts PascalCase or lowercase risk labels (e.g. Namespace labels).
func NormalizeRisk(raw string) (v1alpha1.RiskLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low":
		return v1alpha1.RiskLow, true
	case "medium":
		return v1alpha1.RiskMedium, true
	case "high":
		return v1alpha1.RiskHigh, true
	case "critical":
		return v1alpha1.RiskCritical, true
	default:
		return "", false
	}
}

// formRiskFloor maps ResourceBinding.spec.form to its mandatory minimum risk
// tier. Missing or unknown forms fail closed.
func formRiskFloor(form v1alpha1.OwnershipForm) (v1alpha1.RiskLevel, error) {
	switch form {
	case v1alpha1.OwnershipNativeOwned:
		return "", nil
	case v1alpha1.OwnershipBound:
		return v1alpha1.RiskMedium, nil
	case v1alpha1.OwnershipSharedProvider, v1alpha1.OwnershipExternalUnowned:
		return v1alpha1.RiskHigh, nil
	default:
		return "", compileErr("invalid or missing ResourceBinding.spec.form %q", form)
	}
}

// EffectiveRisk computes max(Namespace.risk, ResourceBinding.risk,
// ResourceBinding.form floor, GoldenPath.risk, ToolAdapter.risk). Any non-empty
// invalid risk value or missing/invalid ResourceBinding.spec.form fails closed.
// At least one risk candidate must be present.
func EffectiveRisk(namespaceRisk string, binding *v1alpha1.ResourceBinding, path *v1alpha1.GoldenPath, adapter *v1alpha1.ToolAdapter) (v1alpha1.RiskLevel, error) {
	type candidate struct {
		source string
		raw    string
	}
	var cands []candidate
	if strings.TrimSpace(namespaceRisk) != "" {
		cands = append(cands, candidate{"namespace label envkernel.io/risk", namespaceRisk})
	}
	if binding != nil {
		floor, err := formRiskFloor(binding.Spec.Form)
		if err != nil {
			return "", err
		}
		if floor != "" {
			cands = append(cands, candidate{
				source: fmt.Sprintf("ResourceBinding.spec.form=%s risk floor", binding.Spec.Form),
				raw:    string(floor),
			})
		}
		if strings.TrimSpace(string(binding.Spec.Risk)) != "" {
			cands = append(cands, candidate{"ResourceBinding.spec.risk", string(binding.Spec.Risk)})
		}
	}
	if path != nil && strings.TrimSpace(string(path.Spec.Risk)) != "" {
		cands = append(cands, candidate{"GoldenPath.spec.risk", string(path.Spec.Risk)})
	}
	if adapter != nil && strings.TrimSpace(string(adapter.Spec.Risk)) != "" {
		cands = append(cands, candidate{"ToolAdapter.spec.risk", string(adapter.Spec.Risk)})
	}
	if len(cands) == 0 {
		return "", compileErr("effective risk cannot be determined: all risk sources are empty")
	}
	var best v1alpha1.RiskLevel
	bestRank := 0
	for _, c := range cands {
		norm, ok := NormalizeRisk(c.raw)
		if !ok {
			return "", compileErr("invalid risk level %q from %s", c.raw, c.source)
		}
		rank, _ := RiskRank(norm)
		if rank > bestRank {
			bestRank = rank
			best = norm
		}
	}
	return best, nil
}

// validateResourceBindingForm enforces structural invariants for each
// ResourceBinding ownership form. Missing/unknown forms fail closed.
func validateResourceBindingForm(binding *v1alpha1.ResourceBinding) error {
	switch binding.Spec.Form {
	case v1alpha1.OwnershipNativeOwned, v1alpha1.OwnershipBound:
		return nil
	case v1alpha1.OwnershipSharedProvider:
		if binding.Spec.ProviderRef == nil || strings.TrimSpace(binding.Spec.ProviderRef.Name) == "" {
			return compileErr("ResourceBinding %q with form=%s requires non-empty spec.providerRef.name",
				binding.Name, binding.Spec.Form)
		}
		return nil
	case v1alpha1.OwnershipExternalUnowned:
		if strings.TrimSpace(binding.Spec.ExternalID) == "" {
			return compileErr("ResourceBinding %q with form=%s requires non-empty spec.externalID",
				binding.Name, binding.Spec.Form)
		}
		return nil
	default:
		return compileErr("invalid or missing ResourceBinding.spec.form %q", binding.Spec.Form)
	}
}

// Compile flattens control-plane declarations into a verified Cedar PolicySet
// containing the immutable platform baseline plus forbid-only tightening rules.
func Compile(in CompileInput) (CompiledPolicy, error) {
	if strings.TrimSpace(in.Namespace) == "" {
		return CompiledPolicy{}, compileErr("namespace is required")
	}
	if in.GoldenPath == nil {
		return CompiledPolicy{}, compileErr("goldenPath is required")
	}
	if in.Agent == nil {
		return CompiledPolicy{}, compileErr("agent is required")
	}
	if in.ResourceBinding == nil {
		return CompiledPolicy{}, compileErr("resourceBinding is required")
	}
	if err := validateResourceBindingForm(in.ResourceBinding); err != nil {
		return CompiledPolicy{}, err
	}
	if in.ReadOnly && (in.ToolAdapter != nil || in.ToolGrant != nil) {
		return CompiledPolicy{}, compileErr("read-only compile input must not specify toolAdapter or toolGrant")
	}

	effectiveEnv := strings.TrimSpace(in.Environment)
	if effectiveEnv == "" {
		effectiveEnv = "prod"
	}
	if !envRe.MatchString(effectiveEnv) {
		return CompiledPolicy{}, compileErr("invalid environment %q", effectiveEnv)
	}

	effectiveRisk, err := EffectiveRisk(in.NamespaceRisk, in.ResourceBinding, in.GoldenPath, in.ToolAdapter)
	if err != nil {
		return CompiledPolicy{}, err
	}
	effectiveRank, _ := RiskRank(effectiveRisk)

	// Enforce AgentDefinition.spec.maxRisk when declared (CRD schema requires it;
	// leaving empty tolerated only for minimal legacy unit-test fixtures).
	if strings.TrimSpace(string(in.Agent.Spec.MaxRisk)) != "" {
		agentRisk, ok := NormalizeRisk(string(in.Agent.Spec.MaxRisk))
		if !ok {
			return CompiledPolicy{}, compileErr("invalid agent maxRisk %q", in.Agent.Spec.MaxRisk)
		}
		agentRank, _ := RiskRank(agentRisk)
		if agentRank < effectiveRank {
			return CompiledPolicy{}, compileErr("agent %q maxRisk %q is below effectiveRisk %q",
				in.Agent.Name, in.Agent.Spec.MaxRisk, effectiveRisk)
		}
	}

	agentSA := in.Agent.Spec.ServiceAccount
	if agentSA == "" {
		agentSA = in.Agent.Name
	}
	principal := in.Namespace + "/" + agentSA
	if !entityNameRe.MatchString(principal) {
		return CompiledPolicy{}, compileErr("invalid principal %q", principal)
	}

	resourceKind := in.ResourceBinding.Spec.TargetRef.Kind
	if resourceKind == "" {
		resourceKind = in.ResourceKind
	}
	if !identRe.MatchString(resourceKind) {
		return CompiledPolicy{}, compileErr("invalid resourceKind %q", resourceKind)
	}

	resource := in.ResourceBinding.Spec.TargetRef.Name
	if resource == "" {
		resource = in.ResourceBinding.Name
	}
	if !entityNameRe.MatchString(resource) {
		return CompiledPolicy{}, compileErr("invalid resource %q", resource)
	}

	var b strings.Builder
	b.WriteString(strings.TrimSpace(cedarpolicy.BaselinePolicy()))
	b.WriteString("\n\n// --- Compiled tightening layer (forbid-only, ADR-0007) ---\n")

	expectedForbids := 0
	writeForbidForAction := func(id, reason, actionClause, clause string) {
		b.WriteString("\n@id(")
		b.WriteString(strconv.Quote(id))
		b.WriteString(")\n@reason(")
		b.WriteString(strconv.Quote(reason))
		b.WriteString(")\nforbid (\n    principal,\n    ")
		b.WriteString(actionClause)
		b.WriteString(",\n    resource\n)")
		if clause != "" {
			b.WriteByte(' ')
			b.WriteString(clause)
		}
		b.WriteString(";\n")
		expectedForbids++
	}
	writeApplyForbid := func(id, reason, clause string) {
		writeForbidForAction(id, reason, `action == Action::"apply"`, clause)
	}
	writeAllActionsForbid := func(id, reason, clause string) {
		writeForbidForAction(id, reason, `action in [Action::"apply", Action::"propose"]`, clause)
	}

	// Exact principal and resource scope binding (eliminates wildcards).
	writeAllActionsForbid(
		"compiled:scope",
		fmt.Sprintf("principal/resource scope locked to %s -> %s::%s", principal, resourceKind, resource),
		fmt.Sprintf("unless {\n    principal == Agent::%s &&\n    resource == %s::%s\n}",
			strconv.Quote(principal), resourceKind, strconv.Quote(resource)),
	)

	// Flattened effective risk and environment (cannot be downgraded at runtime).
	writeAllActionsForbid(
		"compiled:effective-risk",
		fmt.Sprintf("effective risk/environment locked to %s/%s", effectiveRisk, effectiveEnv),
		fmt.Sprintf("unless {\n    context.risk == %s &&\n    context.environment == %s\n}",
			strconv.Quote(string(effectiveRisk)), strconv.Quote(effectiveEnv)),
	)

	// Bidirectional action mutual exclusion: a read-only policy can never
	// authorize apply, and a write-path policy can never authorize propose.
	if in.ReadOnly {
		writeApplyForbid(
			"compiled:forbid-apply-on-readonly-path",
			"read-only path forbids apply action",
			"",
		)
	} else {
		writeForbidForAction(
			"compiled:forbid-propose-on-write-path",
			"write path forbids read-only propose action",
			`action == Action::"propose"`,
			"",
		)
	}

	// Ownership form tightening: SharedProvider and ExternalUnowned always
	// require human approval for apply even when declared risk is Low or
	// environment is non-prod.
	switch in.ResourceBinding.Spec.Form {
	case v1alpha1.OwnershipSharedProvider:
		writeApplyForbid(
			"compiled:form-shared-provider-require-approval",
			fmt.Sprintf("ResourceBinding %s has form=%s which requires human approval", in.ResourceBinding.Name, in.ResourceBinding.Spec.Form),
			"when {\n    context.approved == false\n}",
		)
	case v1alpha1.OwnershipExternalUnowned:
		writeApplyForbid(
			"compiled:form-external-unowned-require-approval",
			fmt.Sprintf("ResourceBinding %s has form=%s which requires human approval", in.ResourceBinding.Name, in.ResourceBinding.Spec.Form),
			"when {\n    context.approved == false\n}",
		)
	}

	var readGrantSources []contract.PolicyGrantSource
	seenReadGrants := map[string]struct{}{}
	for _, rg := range in.ReadToolGrants {
		if rg == nil {
			continue
		}
		if _, dup := seenReadGrants[rg.Name]; dup {
			continue
		}
		seenReadGrants[rg.Name] = struct{}{}
		if !envRe.MatchString(rg.Name) {
			return CompiledPolicy{}, compileErr("invalid read toolGrant name %q", rg.Name)
		}
		rgRisk, ok := NormalizeRisk(string(rg.Spec.MaxRisk))
		if !ok {
			return CompiledPolicy{}, compileErr("invalid read toolGrant %q maxRisk %q", rg.Name, rg.Spec.MaxRisk)
		}
		rgRank, _ := RiskRank(rgRisk)
		if rgRank < effectiveRank {
			return CompiledPolicy{}, compileErr("read toolGrant %q maxRisk %q is below effectiveRisk %q",
				rg.Name, rg.Spec.MaxRisk, effectiveRisk)
		}

		var rgCondSnap *contract.PolicyConditionsSnapshot
		if rg.Spec.Conditions != nil {
			cond := rg.Spec.Conditions
			if cond.RequireApproval != nil {
				if !*cond.RequireApproval {
					return CompiledPolicy{}, relaxationErr(
						"read toolGrant %q sets conditions.requireApproval=false, which attempts to relax the platform baseline; omit the field to inherit the baseline or set it to true to tighten", rg.Name)
				}
				return CompiledPolicy{}, readCondUnsupportedErr(
					"read toolGrant %q sets conditions.requireApproval=true, unsupported for ReadTool (runs before Gate/Approval); split into dedicated read and apply ToolGrants", rg.Name)
			}
			if cond.MaxFilesChanged != nil {
				if *cond.MaxFilesChanged > BaselineMaxFilesChanged {
					return CompiledPolicy{}, relaxationErr(
						"read toolGrant %q sets conditions.maxFilesChanged=%d exceeding platform baseline %d",
						rg.Name, *cond.MaxFilesChanged, BaselineMaxFilesChanged)
				}
				return CompiledPolicy{}, readCondUnsupportedErr(
					"read toolGrant %q sets conditions.maxFilesChanged=%d, unsupported for ReadTool (reads mutate 0 files); split into dedicated read and apply ToolGrants", rg.Name, *cond.MaxFilesChanged)
			}
			if len(cond.ForbidPaths) > 0 {
				return CompiledPolicy{}, readCondUnsupportedErr(
					"read toolGrant %q sets conditions.forbidPaths, unsupported for ReadTool (read scope is enforced by ToolAdapter.spec.config); split into dedicated read and apply ToolGrants", rg.Name)
			}
			if len(cond.AllowedPaths) > 0 {
				for i, rawPat := range cond.AllowedPaths {
					pat, err := validatePathPattern(rawPat)
					if err != nil {
						return CompiledPolicy{}, compileErr("read toolGrant %q allowedPaths[%d]: %v", rg.Name, i, err)
					}
					if targetsSecrets(pat) {
						return CompiledPolicy{}, relaxationErr(
							"read toolGrant %q allowedPaths[%d]=%q attempts to allow secrets/** prohibited by platform baseline",
							rg.Name, i, rawPat)
					}
				}
				return CompiledPolicy{}, readCondUnsupportedErr(
					"read toolGrant %q sets conditions.allowedPaths, unsupported for ReadTool (read scope is enforced by ToolAdapter.spec.config); split into dedicated read and apply ToolGrants", rg.Name)
			}
			if len(cond.Environments) > MaxEnvironments {
				return CompiledPolicy{}, compileErr("read toolGrant %q environments exceeds limit %d", rg.Name, MaxEnvironments)
			}
			if len(cond.Environments) > 0 {
				envs := make([]string, 0, len(cond.Environments))
				seen := map[string]struct{}{}
				for i, rawEnv := range cond.Environments {
					ev := strings.TrimSpace(rawEnv)
					if ev == "" || !envRe.MatchString(ev) {
						return CompiledPolicy{}, compileErr("read toolGrant %q conditions.environments[%d]=%q is invalid (must match ^[A-Za-z0-9._-]+$)", rg.Name, i, rawEnv)
					}
					if _, dup := seen[ev]; !dup {
						seen[ev] = struct{}{}
						envs = append(envs, ev)
					}
				}
				sort.Strings(envs)
				if !slices.Contains(envs, effectiveEnv) {
					return CompiledPolicy{}, readEnvDeniedErr(
						"read toolGrant %q environments %v do not permit effective environment %q",
						rg.Name, envs, effectiveEnv)
				}
				clauses := make([]string, 0, len(envs))
				for _, ev := range envs {
					clauses = append(clauses, fmt.Sprintf("context.environment == %s", strconv.Quote(ev)))
				}
				writeAllActionsForbid(
					fmt.Sprintf("read-grant:%s:environments", rg.Name),
					fmt.Sprintf("read toolGrant %s restricts environments to %s", rg.Name, strings.Join(envs, ",")),
					fmt.Sprintf("unless {\n    %s\n}", strings.Join(clauses, " ||\n    ")),
				)
				rgCondSnap = &contract.PolicyConditionsSnapshot{Environments: envs}
			}
		}

		readGrantSources = append(readGrantSources, contract.PolicyGrantSource{
			Name:            rg.Name,
			UID:             string(rg.UID),
			Generation:      rg.Generation,
			ResourceVersion: rg.ResourceVersion,
			MaxRisk:         string(rgRisk),
			ExpiresAt:       rg.Spec.ExpiresAt,
			Conditions:      rgCondSnap,
		})
	}

	var grantSource *contract.PolicyGrantSource
	if in.ToolGrant != nil {
		g := in.ToolGrant
		if !envRe.MatchString(g.Name) {
			return CompiledPolicy{}, compileErr("invalid toolGrant name %q", g.Name)
		}
		grantRisk, ok := NormalizeRisk(string(g.Spec.MaxRisk))
		if !ok {
			return CompiledPolicy{}, compileErr("invalid toolGrant %q maxRisk %q", g.Name, g.Spec.MaxRisk)
		}
		grantRank, _ := RiskRank(grantRisk)
		if grantRank < effectiveRank {
			return CompiledPolicy{}, compileErr("toolGrant %q maxRisk %q is below effectiveRisk %q",
				g.Name, g.Spec.MaxRisk, effectiveRisk)
		}

		// Enumerate permitted risk levels up to grant.Spec.MaxRisk.
		allowedRisks := make([]string, 0, grantRank)
		for _, lvl := range riskOrderSlice {
			r, _ := RiskRank(lvl)
			if r <= grantRank {
				allowedRisks = append(allowedRisks, fmt.Sprintf("context.risk == %s", strconv.Quote(string(lvl))))
			}
		}
		writeApplyForbid(
			fmt.Sprintf("grant:%s:max-risk", g.Name),
			fmt.Sprintf("toolGrant %s caps risk at %s", g.Name, grantRisk),
			fmt.Sprintf("unless {\n    %s\n}", strings.Join(allowedRisks, " ||\n    ")),
		)

		var condSnap *contract.PolicyConditionsSnapshot
		if g.Spec.Conditions != nil {
			cond := g.Spec.Conditions
			condSnap = &contract.PolicyConditionsSnapshot{}
			if cond.RequireApproval != nil {
				v := *cond.RequireApproval
				condSnap.RequireApproval = &v
			}
			if cond.MaxFilesChanged != nil {
				v := *cond.MaxFilesChanged
				condSnap.MaxFilesChanged = &v
			}

			// 1. environments whitelist
			if len(cond.Environments) > MaxEnvironments {
				return CompiledPolicy{}, compileErr("toolGrant %q environments exceeds limit %d", g.Name, MaxEnvironments)
			}
			if len(cond.Environments) > 0 {
				envs := make([]string, 0, len(cond.Environments))
				seen := map[string]struct{}{}
				for i, rawEnv := range cond.Environments {
					ev := strings.TrimSpace(rawEnv)
					if ev == "" || !envRe.MatchString(ev) {
						return CompiledPolicy{}, compileErr("toolGrant %q conditions.environments[%d]=%q is invalid (must match ^[A-Za-z0-9._-]+$)", g.Name, i, rawEnv)
					}
					if _, dup := seen[ev]; !dup {
						seen[ev] = struct{}{}
						envs = append(envs, ev)
					}
				}
				sort.Strings(envs)
				condSnap.Environments = envs
				clauses := make([]string, 0, len(envs))
				for _, ev := range envs {
					clauses = append(clauses, fmt.Sprintf("context.environment == %s", strconv.Quote(ev)))
				}
				writeApplyForbid(
					fmt.Sprintf("grant:%s:environments", g.Name),
					fmt.Sprintf("toolGrant %s restricts environments to %s", g.Name, strings.Join(envs, ",")),
					fmt.Sprintf("unless {\n    %s\n}", strings.Join(clauses, " ||\n    ")),
				)
			}

			// 2. requireApproval (true tightens; false attempts to relax baseline -> reject)
			if cond.RequireApproval != nil {
				if !*cond.RequireApproval {
					return CompiledPolicy{}, relaxationErr(
						"toolGrant %q sets conditions.requireApproval=false, which attempts to relax the platform baseline; omit the field to inherit the baseline or set it to true to tighten", g.Name)
				}
				writeApplyForbid(
					fmt.Sprintf("grant:%s:require-approval", g.Name),
					fmt.Sprintf("toolGrant %s requires human approval", g.Name),
					"when {\n    context.approved == false\n}",
				)
			}

			// 3. maxFilesChanged (must be in [1, BaselineMaxFilesChanged])
			if cond.MaxFilesChanged != nil {
				n := *cond.MaxFilesChanged
				if n > BaselineMaxFilesChanged {
					return CompiledPolicy{}, relaxationErr(
						"toolGrant %q sets conditions.maxFilesChanged=%d exceeding platform baseline %d",
						g.Name, n, BaselineMaxFilesChanged)
				}
				if n < 1 {
					return CompiledPolicy{}, compileErr(
						"toolGrant %q sets invalid conditions.maxFilesChanged=%d (must be >= 1)", g.Name, n)
				}
				writeApplyForbid(
					fmt.Sprintf("grant:%s:max-files", g.Name),
					fmt.Sprintf("toolGrant %s caps filesChanged at %d", g.Name, n),
					fmt.Sprintf("when {\n    context.filesChanged > %d\n}", n),
				)
			}

			// 4. forbidPaths (normalized, deduplicated, deterministically sorted,
			// and unioned with baseline secrets forbid)
			if len(cond.ForbidPaths) > MaxPathRules {
				return CompiledPolicy{}, compileErr("toolGrant %q forbidPaths exceeds limit %d", g.Name, MaxPathRules)
			}
			if len(cond.ForbidPaths) > 0 {
				normForbids := make([]string, 0, len(cond.ForbidPaths))
				seenForbids := make(map[string]struct{}, len(cond.ForbidPaths))
				for i, rawPat := range cond.ForbidPaths {
					pat, err := validatePathPattern(rawPat)
					if err != nil {
						return CompiledPolicy{}, compileErr("toolGrant %q forbidPaths[%d]: %v", g.Name, i, err)
					}
					if _, dup := seenForbids[pat]; !dup {
						seenForbids[pat] = struct{}{}
						normForbids = append(normForbids, pat)
					}
				}
				sort.Strings(normForbids)
				condSnap.ForbidPaths = normForbids
				for i, pat := range normForbids {
					writeApplyForbid(
						fmt.Sprintf("grant:%s:forbid-path-%d", g.Name, i),
						fmt.Sprintf("toolGrant %s forbids path %s", g.Name, pat),
						fmt.Sprintf("when {\n    %s\n}", pathMatchExpr(pat)),
					)
				}
			}

			// 5. allowedPaths (normalized, deduplicated, deterministically sorted
			// non-empty whitelist; empty context.path fails closed; targeting
			// secrets is rejected as a baseline relaxation attempt)
			if len(cond.AllowedPaths) > MaxPathRules {
				return CompiledPolicy{}, compileErr("toolGrant %q allowedPaths exceeds limit %d", g.Name, MaxPathRules)
			}
			if len(cond.AllowedPaths) > 0 {
				normAllowed := make([]string, 0, len(cond.AllowedPaths))
				seenAllowed := make(map[string]struct{}, len(cond.AllowedPaths))
				for i, rawPat := range cond.AllowedPaths {
					pat, err := validatePathPattern(rawPat)
					if err != nil {
						return CompiledPolicy{}, compileErr("toolGrant %q allowedPaths[%d]: %v", g.Name, i, err)
					}
					if targetsSecrets(pat) {
						return CompiledPolicy{}, relaxationErr(
							"toolGrant %q allowedPaths[%d]=%q attempts to allow secrets/** prohibited by platform baseline",
							g.Name, i, rawPat)
					}
					if _, dup := seenAllowed[pat]; !dup {
						seenAllowed[pat] = struct{}{}
						normAllowed = append(normAllowed, pat)
					}
				}
				sort.Strings(normAllowed)
				condSnap.AllowedPaths = normAllowed
				exprs := make([]string, 0, len(normAllowed))
				for _, pat := range normAllowed {
					exprs = append(exprs, "("+pathMatchExpr(pat)+")")
				}
				writeApplyForbid(
					fmt.Sprintf("grant:%s:allowed-paths", g.Name),
					fmt.Sprintf("toolGrant %s restricts paths to allowlist [%s] (* matches across / recursively; exclude subtrees via forbidPaths)", g.Name, strings.Join(normAllowed, ", ")),
					fmt.Sprintf("unless {\n    context.path != \"\" &&\n    (%s)\n}", strings.Join(exprs, " ||\n    ")),
				)
			}
		}

		grantSource = &contract.PolicyGrantSource{
			Name:            g.Name,
			UID:             string(g.UID),
			Generation:      g.Generation,
			ResourceVersion: g.ResourceVersion,
			MaxRisk:         string(grantRisk),
			ExpiresAt:       g.Spec.ExpiresAt,
			Conditions:      condSnap,
		}
	}

	cedarText := b.String()

	// Post-compile AST invariant verification: re-parse via cedar-go and verify
	// the exact two baseline permits (permit-apply, permit-propose) and exact
	// expected forbid count.
	ps, err := cedar.NewPolicySetFromBytes("compiled", []byte(cedarText))
	if err != nil {
		return CompiledPolicy{}, compileErr("compiled cedar policy failed parse verification: %v", err)
	}
	idKey, err := cedar.NewAnnotationKey("id")
	if err != nil {
		return CompiledPolicy{}, compileErr("init id annotation key: %v", err)
	}
	permitIDs := map[string]struct{}{}
	permitCount := 0
	forbidCount := 0
	for _, p := range ps.All() {
		switch p.Effect() {
		case cedar.Permit:
			permitCount++
			permitIDs[string(p.Annotations()[idKey])] = struct{}{}
		case cedar.Forbid:
			forbidCount++
		default:
			return CompiledPolicy{}, compileErr("unexpected policy effect %v in compiled output", p.Effect())
		}
	}
	wantForbids := cedarpolicy.BaselineForbidCount + expectedForbids
	_, hasApply := permitIDs["permit-apply"]
	_, hasPropose := permitIDs["permit-propose"]
	if permitCount != cedarpolicy.BaselinePermitCount || len(permitIDs) != cedarpolicy.BaselinePermitCount || !hasApply || !hasPropose || forbidCount != wantForbids {
		return CompiledPolicy{}, compileErr(
			"compiled policy invariant violated: got permits=%d (ids=%v) forbids=%d, want permits=%d (permit-apply,permit-propose) forbids=%d",
			permitCount, permitIDs, forbidCount, cedarpolicy.BaselinePermitCount, wantForbids)
	}

	var adapterSrc *contract.PolicyObjectSource
	if in.ToolAdapter != nil {
		adapterSrc = &contract.PolicyObjectSource{
			Name:       in.ToolAdapter.Name,
			UID:        string(in.ToolAdapter.UID),
			Generation: in.ToolAdapter.Generation,
			Risk:       string(in.ToolAdapter.Spec.Risk),
		}
	}

	sources := &contract.PolicySources{
		CompilerVersion:      CompilerVersion,
		EffectiveEnvironment: effectiveEnv,
		EffectiveRisk:        string(effectiveRisk),
		Project: contract.PolicyProjectSource{
			Namespace:    in.Namespace,
			ProjectLabel: in.ProjectLabel,
			Environment:  effectiveEnv,
			RiskLabel:    in.NamespaceRisk,
		},
		GoldenPath: contract.PolicyObjectSource{
			Name:       in.GoldenPath.Name,
			UID:        string(in.GoldenPath.UID),
			Generation: in.GoldenPath.Generation,
			Risk:       string(in.GoldenPath.Spec.Risk),
		},
		ResourceBinding: contract.PolicyObjectSource{
			Name:       in.ResourceBinding.Name,
			UID:        string(in.ResourceBinding.UID),
			Generation: in.ResourceBinding.Generation,
			Risk:       string(in.ResourceBinding.Spec.Risk),
			Form:       string(in.ResourceBinding.Spec.Form),
			TargetKind: resourceKind,
			TargetName: resource,
		},
		Agent: contract.PolicyObjectSource{
			Name:           in.Agent.Name,
			UID:            string(in.Agent.UID),
			Generation:     in.Agent.Generation,
			ServiceAccount: agentSA,
			MaxRisk:        string(in.Agent.Spec.MaxRisk),
		},
		ToolAdapter:    adapterSrc,
		ToolGrant:      grantSource,
		ReadToolGrants: readGrantSources,
	}

	return CompiledPolicy{
		CedarText:            cedarText,
		Digest:               cedarpolicy.Digest(cedarText),
		BaselineDigest:       cedarpolicy.PolicyDigest(),
		EffectiveEnvironment: effectiveEnv,
		EffectiveRisk:        effectiveRisk,
		Principal:            principal,
		ResourceKind:         resourceKind,
		Resource:             resource,
		Sources:              sources,
	}, nil
}

func validatePathPattern(raw string) (string, error) {
	pat := strings.TrimSpace(raw)
	if pat == "" {
		return "", fmt.Errorf("empty path pattern")
	}
	if len(pat) > MaxPathPatternLen {
		return "", fmt.Errorf("path pattern length %d exceeds limit %d", len(pat), MaxPathPatternLen)
	}
	if !pathPatternRe.MatchString(pat) {
		return "", fmt.Errorf("invalid characters in path pattern %q", raw)
	}
	if strings.HasPrefix(pat, "/") {
		return "", fmt.Errorf("absolute path pattern not allowed: %q", raw)
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == ".." {
			return "", fmt.Errorf("parent traversal not allowed in path pattern %q", raw)
		}
	}
	for strings.Contains(pat, "**") {
		pat = strings.ReplaceAll(pat, "**", "*")
	}
	clean := path.Clean(pat)
	clean = strings.TrimPrefix(clean, "./")
	for strings.Contains(clean, "**") {
		clean = strings.ReplaceAll(clean, "**", "*")
	}
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("invalid path pattern %q", raw)
	}
	return clean, nil
}

func pathMatchExpr(pat string) string {
	if strings.HasSuffix(pat, "/") {
		dir := strings.TrimSuffix(pat, "/")
		return fmt.Sprintf("context.path == %s || context.path like %s",
			strconv.Quote(dir), strconv.Quote(dir+"/*"))
	}
	if strings.Contains(pat, "*") {
		return fmt.Sprintf("context.path like %s", strconv.Quote(pat))
	}
	return fmt.Sprintf("context.path == %s || context.path like %s",
		strconv.Quote(pat), strconv.Quote(pat+"/*"))
}

func targetsSecrets(pat string) bool {
	lower := strings.ToLower(strings.TrimSuffix(pat, "/"))
	if star := strings.IndexByte(lower, '*'); star >= 0 && strings.HasPrefix("secrets/", lower[:star]) {
		return true
	}
	for i, seg := range strings.Split(lower, "/") {
		if seg == "secrets" || strings.Contains(seg, "secrets") {
			return true
		}
		if i == 0 {
			if ok, _ := path.Match(seg, "secrets"); ok {
				return true
			}
			continue
		}
		if seg != "*" {
			if ok, _ := path.Match(seg, "secrets"); ok {
				return true
			}
			if star := strings.IndexByte(seg, '*'); star > 0 && strings.HasPrefix("secrets", seg[:star]) {
				return true
			}
		}
	}
	return false
}

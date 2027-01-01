// Data-plane authorization for operations leaving the Kubernetes API server.
// Control-plane authorization remains Kubernetes RBAC; Cedar only evaluates
// Principal + Action + Resource + Context for the residual runtime operation.

@id("forbid-secrets")
@reason("proposal touches secrets/**")
forbid (
    principal,
    action in [Action::"apply", Action::"propose"],
    resource
) when {
    context.touchesSecrets == true ||
    context.path == "secrets" ||
    context.path like "secrets/*" ||
    context.path like "*/secrets" ||
    context.path like "*/secrets/*"
};

// Baseline permit is domain-free: any Project agent may apply to its
// bound resource when the deterministic context checks pass. Projects
// tighten this with their own policy packages (extension point); the
// baseline itself must not accumulate per-project/domain permits.
@id("permit-apply")
@reason("apply permitted by baseline policy")
permit (
    principal,
    action == Action::"apply",
    resource
) when {
    context.touchesSecrets == false &&
    context.proposalComplete == true &&
    context.filesChanged <= 10 &&
    (
        context.environment != "prod" ||
        context.risk == "Low" ||
        context.risk == "Medium" ||
        context.approved == true
    )
};

// Read-only proposal permit: allows diagnosis paths (no Tool step) on any
// environment and risk tier when deterministic proposal and secrets checks
// pass. Mutual-exclusion forbids emitted by policycompiler ensure this action
// can never authorize a write-path apply.
@id("permit-propose")
@reason("read-only proposal permitted by baseline policy")
permit (
    principal,
    action == Action::"propose",
    resource
) when {
    context.touchesSecrets == false &&
    context.proposalComplete == true &&
    context.filesChanged <= 10
};

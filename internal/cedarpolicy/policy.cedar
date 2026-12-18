// Data-plane authorization for operations leaving the Kubernetes API server.
// Control-plane authorization remains Kubernetes RBAC; Cedar only evaluates
// Principal + Action + Resource + Context for the residual runtime operation.

forbid (
    principal,
    action == Action::"apply",
    resource
) when {
    context.touchesSecrets == true
};

permit (
    principal == Agent::"payment-prod/sre-agent",
    action == Action::"apply",
    resource == GitRepository::"payment-api-config"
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

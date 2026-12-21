package workflow

const (
	TaskQueue      = "envkernel-pathruns"
	ApprovalSignal = "approval"
	StatusQuery    = "status"
)

type Input struct {
	PathRunID   string
	Scenario    string // normal | secrets | correction
	RepoPath    string
	EvidenceDir string
	Environment string
	Risk        string
	// Agent body selection. The Golden Path, gate, approval and executor are
	// unchanged when this switches between mock and a real model endpoint.
	AgentProvider string // mock | openai
	ModelEndpoint string
	Model         string
	// Extension-point identity for the data-plane gate. The controller
	// derives these from AgentDefinition + ResourceBinding; the kernel
	// policy stays domain-free (no per-project permits baked in).
	Principal    string // e.g. analytics-prod/data-agent
	Resource     string // e.g. orders-daily
	ResourceKind string // e.g. Dataset | GitRepository
	// Tool adapter routing. Empty ToolTaskQueue = kernel worker queue;
	// an extension registers its apply/verify activities on its own
	// Temporal task queue and the Golden Path/PathRun names it here.
	Tool          string
	ToolTaskQueue string
	// Structured proposal supplied by the trigger/context bundle for the
	// mock body. A real agent body generates the same Proposal shape;
	// the kernel never learns domain content.
	ProposalTarget  string
	ProposalContent string
	ProposalSummary string
}

type Proposal struct {
	Attempt  int
	Complete bool
	Files    []string
	Target   string
	Content  string
	Summary  string
	Digest   string
	Source   string // mock | openai:<model>
}

type GateResult struct {
	Decision string
	Reasons  []string
}

type ApplyResult struct {
	Commit    string
	Operation string
	Duplicate bool
}

type Output struct {
	PathRunID string
	Phase     string // Succeeded | Failed | Denied
	History   []string
	Commit    string
	Duplicate bool
	Evidence  string
	Digest    string
}

type Approval struct {
	Approved bool
	By       string
	Reason   string
}

type State struct {
	Phase   string
	Step    string
	History []string
}

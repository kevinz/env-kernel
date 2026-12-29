package workflow

import (
	"strconv"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"envkernel.io/kernel/pkg/contract"
)

type histBuilder struct {
	t      *testing.T
	dc     converter.DataConverter
	events []*historypb.HistoryEvent
	nextID int64
	ts     time.Time
}

func newHistBuilder(t *testing.T, wfName string, input any) *histBuilder {
	t.Helper()
	b := &histBuilder{
		t:      t,
		dc:     converter.GetDefaultDataConverter(),
		nextID: 1,
		ts:     time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC),
	}
	b.add(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
		WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
			WorkflowType: &commonpb.WorkflowType{Name: wfName},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: contract.TaskQueue},
			Input:        b.payload(input),
		},
	})
	return b
}

func (b *histBuilder) payload(vals ...any) *commonpb.Payloads {
	b.t.Helper()
	p, err := b.dc.ToPayloads(vals...)
	if err != nil {
		b.t.Fatalf("encode payloads: %v", err)
	}
	return p
}

func (b *histBuilder) add(typ enumspb.EventType, attrs any) int64 {
	id := b.nextID
	b.nextID++
	b.ts = b.ts.Add(10 * time.Millisecond)
	ev := &historypb.HistoryEvent{
		EventId:   id,
		EventTime: timestamppb.New(b.ts),
		EventType: typ,
	}
	switch a := attrs.(type) {
	case *historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_WorkflowTaskStartedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_ActivityTaskScheduledEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_ActivityTaskStartedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_ActivityTaskCompletedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_TimerStartedEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_TimerCanceledEventAttributes:
		ev.Attributes = a
	case *historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes:
		ev.Attributes = a
	default:
		b.t.Fatalf("unsupported attr type %T", attrs)
	}
	b.events = append(b.events, ev)
	return id
}

func (b *histBuilder) workflowTask() int64 {
	sched := b.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
		WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{
			TaskQueue: &taskqueuepb.TaskQueue{Name: contract.TaskQueue},
		},
	})
	started := b.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED, &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
		WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{
			ScheduledEventId: sched,
		},
	})
	return b.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
		WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: sched,
			StartedEventId:   started,
		},
	})
}

func (b *histBuilder) activity(wtCompletedID int64, name, queue string, result any) {
	if queue == "" {
		queue = contract.TaskQueue
	}
	schedID := b.nextID
	sched := b.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:                   strconv.FormatInt(schedID, 10),
			ActivityType:                 &commonpb.ActivityType{Name: name},
			TaskQueue:                    &taskqueuepb.TaskQueue{Name: queue},
			WorkflowTaskCompletedEventId: wtCompletedID,
		},
	})
	started := b.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED, &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{
		ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{
			ScheduledEventId: sched,
		},
	})
	b.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
		ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{
			ScheduledEventId: sched,
			StartedEventId:   started,
			Result:           b.payload(result),
		},
	})
}

func (b *histBuilder) activityScheduledOnly(wtCompletedID int64, name, queue string) int64 {
	if queue == "" {
		queue = contract.TaskQueue
	}
	schedID := b.nextID
	return b.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:                   strconv.FormatInt(schedID, 10),
			ActivityType:                 &commonpb.ActivityType{Name: name},
			TaskQueue:                    &taskqueuepb.TaskQueue{Name: queue},
			WorkflowTaskCompletedEventId: wtCompletedID,
		},
	})
}

func (b *histBuilder) activityCancelRequested(wtCompletedID, scheduledID int64) {
	b.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED, &historypb.HistoryEvent_ActivityTaskCancelRequestedEventAttributes{
		ActivityTaskCancelRequestedEventAttributes: &historypb.ActivityTaskCancelRequestedEventAttributes{
			ScheduledEventId:             scheduledID,
			WorkflowTaskCompletedEventId: wtCompletedID,
		},
	})
}

func (b *histBuilder) signal(name string, payload any) {
	b.add(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
		WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{
			SignalName: name,
			Input:      b.payload(payload),
		},
	})
}

func (b *histBuilder) timerStarted(wtCompletedID int64, timerID string, d time.Duration) int64 {
	return b.add(enumspb.EVENT_TYPE_TIMER_STARTED, &historypb.HistoryEvent_TimerStartedEventAttributes{
		TimerStartedEventAttributes: &historypb.TimerStartedEventAttributes{
			TimerId:                      timerID,
			StartToFireTimeout:           durationpb.New(d),
			WorkflowTaskCompletedEventId: wtCompletedID,
		},
	})
}

func (b *histBuilder) timerCanceled(wtCompletedID, startedID int64, timerID string) {
	b.add(enumspb.EVENT_TYPE_TIMER_CANCELED, &historypb.HistoryEvent_TimerCanceledEventAttributes{
		TimerCanceledEventAttributes: &historypb.TimerCanceledEventAttributes{
			TimerId:                      timerID,
			StartedEventId:               startedID,
			WorkflowTaskCompletedEventId: wtCompletedID,
		},
	})
}

func (b *histBuilder) complete(wtCompletedID int64, out contract.Output) *historypb.History {
	b.add(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
		WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{
			WorkflowTaskCompletedEventId: wtCompletedID,
			Result:                       b.payload(out),
		},
	})
	return &historypb.History{Events: b.events}
}

func replay(t *testing.T, hist *historypb.History) {
	t.Helper()
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(PathRunWorkflow)
	if err := replayer.ReplayWorkflowHistory(nil, hist); err != nil {
		t.Fatalf("WorkflowReplayer non-determinism or error: %v", err)
	}
}

func TestWorkflowReplayerDeterminism(t *testing.T) {
	t.Run("read-only path", func(t *testing.T) {
		in := contract.Input{
			PathRunID:     "rp-readonly",
			EvidenceDir:   t.TempDir(),
			Environment:   "dev",
			Risk:          "Low",
			AgentProvider: "mock",
			Principal:     "ns/agent",
			Resource:      "res",
			ResourceKind:  "GitRepository",
			Steps: []contract.StepSpec{
				{Name: "read-1", Type: contract.StepTypeReadTool, Ref: "rd", ToolTaskQueue: "q-read", ToolGrant: "g-read"},
				{Name: "propose", Type: contract.StepTypeAgent},
				{Name: "gate", Type: contract.StepTypeGate},
			},
		}
		readData := "ok"
		prop := contract.Proposal{Attempt: 1, Complete: true, Target: "a.yaml", Files: []string{"a.yaml"}, Content: "x: 1\n", Source: "mock"}
		prop.Digest = contract.ProposalDigest(in, prop)
		out := contract.Output{PathRunID: in.PathRunID, Phase: "Succeeded"}

		b := newHistBuilder(t, "PathRunWorkflow", in)
		wt := b.workflowTask()
		b.activity(wt, contract.ActivityRead, "q-read", contract.ReadResult{Summary: "ok", Data: readData, Digest: contract.BytesDigest([]byte(readData))})
		wt = b.workflowTask()
		b.activity(wt, "AgentProposal", "", prop)
		wt = b.workflowTask()
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "Allow"})
		wt = b.workflowTask()
		b.activity(wt, "WriteEvidence", "", out)
		wt = b.workflowTask()
		replay(t, b.complete(wt, out))
	})

	t.Run("write path with approval", func(t *testing.T) {
		in := contract.Input{
			PathRunID:     "rp-write",
			EvidenceDir:   t.TempDir(),
			Environment:   "prod",
			Risk:          "High",
			AgentProvider: "mock",
			Principal:     "ns/agent",
			Resource:      "res",
			ResourceKind:  "GitRepository",
			Tool:          "wt",
			ToolGrant:     "g-apply",
			RequestedBy:   "alice",
			Steps: []contract.StepSpec{
				{Name: "read-1", Type: contract.StepTypeReadTool, Ref: "rd", ToolTaskQueue: "q-read", ToolGrant: "g-read"},
				{Name: "propose", Type: contract.StepTypeAgent},
				{Name: "gate", Type: contract.StepTypeGate},
				{Name: "approve", Type: contract.StepTypeApproval},
				{Name: "apply", Type: contract.StepTypeTool, Ref: "wt", ToolTaskQueue: "q-apply", ToolGrant: "g-apply"},
				{Name: "verify", Type: contract.StepTypeVerify},
			},
		}
		readData := "cfg"
		prop := contract.Proposal{Attempt: 1, Complete: true, Target: "a.yaml", Files: []string{"a.yaml"}, Content: "x: 1\n", Source: "mock"}
		prop.Digest = contract.ProposalDigest(in, prop)
		preview := contract.BuildProposalPreview(in, prop)
		previewDigest := contract.PreviewDigest(preview)
		out := contract.Output{PathRunID: in.PathRunID, Phase: "Succeeded", Revision: "rev-1"}

		b := newHistBuilder(t, "PathRunWorkflow", in)
		wt := b.workflowTask()
		b.activity(wt, contract.ActivityRead, "q-read", contract.ReadResult{Summary: "cfg", Data: readData, Digest: contract.BytesDigest([]byte(readData))})
		wt = b.workflowTask()
		b.activity(wt, "AgentProposal", "", prop)
		wt = b.workflowTask()
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "RequireApproval"})
		wt = b.workflowTask()
		deadlineStr := b.ts.Add(contract.DefaultApprovalTTL).UTC().Format(time.RFC3339)
		timerID := strconv.FormatInt(b.nextID, 10)
		timerStartedID := b.timerStarted(wt, timerID, contract.DefaultApprovalTTL)
		b.signal(contract.ApprovalSignal, contract.Approval{
			Approved:       true,
			By:             "approver",
			ProposalDigest: prop.Digest,
			PreviewDigest:  previewDigest,
			ExpiresAt:      deadlineStr,
		})
		wt = b.workflowTask()
		b.activity(wt, "VerifyApprovalSignature", "", contract.VerifySignatureResult{Valid: true})
		wt = b.workflowTask()
		b.timerCanceled(wt, timerStartedID, timerID)
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "Allow"})
		wt = b.workflowTask()
		b.activity(wt, contract.ActivityApply, "q-apply", contract.ApplyResult{Revision: "rev-1"})
		wt = b.workflowTask()
		b.activity(wt, contract.ActivityVerify, "q-apply", contract.VerifyResult{OK: true, Detail: "ok"})
		wt = b.workflowTask()
		b.activity(wt, "WriteEvidence", "", out)
		wt = b.workflowTask()
		replay(t, b.complete(wt, out))
	})

	t.Run("correction loop RejectWithFeedback", func(t *testing.T) {
		in := contract.Input{
			PathRunID:     "rp-corr",
			EvidenceDir:   t.TempDir(),
			Environment:   "dev",
			Risk:          "Low",
			AgentProvider: "mock",
			Principal:     "ns/agent",
			Resource:      "res",
			ResourceKind:  "GitRepository",
			Steps: []contract.StepSpec{
				{Name: "propose", Type: contract.StepTypeAgent},
				{Name: "gate", Type: contract.StepTypeGate},
			},
		}
		p1 := contract.Proposal{Attempt: 1, Complete: false, Target: "a.yaml", Files: []string{"a.yaml"}, Source: "mock"}
		p1.Digest = contract.ProposalDigest(in, p1)
		p2 := contract.Proposal{Attempt: 2, Complete: true, Target: "a.yaml", Files: []string{"a.yaml"}, Content: "x: 1\n", Source: "mock"}
		p2.Digest = contract.ProposalDigest(in, p2)
		out := contract.Output{PathRunID: in.PathRunID, Phase: "Succeeded"}

		b := newHistBuilder(t, "PathRunWorkflow", in)
		wt := b.workflowTask()
		b.activity(wt, "AgentProposal", "", p1)
		wt = b.workflowTask()
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "RejectWithFeedback", Reasons: []string{"incomplete"}})
		wt = b.workflowTask()
		b.activity(wt, "AgentProposal", "", p2)
		wt = b.workflowTask()
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "Allow"})
		wt = b.workflowTask()
		b.activity(wt, "WriteEvidence", "", out)
		wt = b.workflowTask()
		replay(t, b.complete(wt, out))
	})

	t.Run("emergency stop while WaitingApproval", func(t *testing.T) {
		in := contract.Input{
			PathRunID:     "rp-stop-approval",
			EvidenceDir:   t.TempDir(),
			Environment:   "prod",
			Risk:          "High",
			AgentProvider: "mock",
			Principal:     "ns/agent",
			Resource:      "res",
			ResourceKind:  "GitRepository",
			Tool:          "wt",
			ToolGrant:     "g-apply",
			RequestedBy:   "alice",
			Steps: []contract.StepSpec{
				{Name: "propose", Type: contract.StepTypeAgent},
				{Name: "gate", Type: contract.StepTypeGate},
				{Name: "approve", Type: contract.StepTypeApproval},
				{Name: "apply", Type: contract.StepTypeTool, Ref: "wt", ToolTaskQueue: "q-apply", ToolGrant: "g-apply"},
			},
		}
		prop := contract.Proposal{Attempt: 1, Complete: true, Target: "a.yaml", Files: []string{"a.yaml"}, Content: "x: 1\n", Source: "mock"}
		prop.Digest = contract.ProposalDigest(in, prop)
		out := contract.Output{
			PathRunID:  in.PathRunID,
			Phase:      "Cancelled",
			CancelStep: "EmergencyStopped",
		}

		b := newHistBuilder(t, "PathRunWorkflow", in)
		wt := b.workflowTask()
		b.activity(wt, "AgentProposal", "", prop)
		wt = b.workflowTask()
		b.activity(wt, "CedarEvaluate", "", contract.GateResult{Decision: "RequireApproval"})
		wt = b.workflowTask()
		timerID := strconv.FormatInt(b.nextID, 10)
		timerStartedID := b.timerStarted(wt, timerID, contract.DefaultApprovalTTL)
		b.signal(contract.EmergencyStopSignal, contract.EmergencyStop{
			RequestedBy: "demo-human",
			Reason:      "abort during approval",
			Signature:   "hmac-sha256:placeholder",
		})
		wt = b.workflowTask()
		b.activity(wt, "VerifyEmergencyStopSignature", "", contract.VerifySignatureResult{Valid: true})
		wt = b.workflowTask()
		b.timerCanceled(wt, timerStartedID, timerID)
		b.activity(wt, "WriteEvidence", "", out)
		wt = b.workflowTask()
		replay(t, b.complete(wt, out))
	})

	t.Run("emergency stop cancels in-flight AgentProposal", func(t *testing.T) {
		in := contract.Input{
			PathRunID:     "rp-stop-inflight",
			EvidenceDir:   t.TempDir(),
			Environment:   "prod",
			Risk:          "High",
			AgentProvider: "mock",
			Principal:     "ns/agent",
			Resource:      "res",
			ResourceKind:  "GitRepository",
			Tool:          "wt",
			ToolGrant:     "g-apply",
			RequestedBy:   "alice",
			Steps: []contract.StepSpec{
				{Name: "propose", Type: contract.StepTypeAgent},
				{Name: "gate", Type: contract.StepTypeGate},
				{Name: "approve", Type: contract.StepTypeApproval},
				{Name: "apply", Type: contract.StepTypeTool, Ref: "wt", ToolTaskQueue: "q-apply", ToolGrant: "g-apply"},
			},
		}
		out := contract.Output{
			PathRunID:  in.PathRunID,
			Phase:      "Cancelled",
			CancelStep: "EmergencyStopped",
		}

		b := newHistBuilder(t, "PathRunWorkflow", in)
		wt := b.workflowTask()
		schedID := b.activityScheduledOnly(wt, "AgentProposal", "")
		b.signal(contract.EmergencyStopSignal, contract.EmergencyStop{
			RequestedBy: "demo-human",
			Reason:      "model stuck",
			Signature:   "hmac-sha256:placeholder",
		})
		wt = b.workflowTask()
		b.activity(wt, "VerifyEmergencyStopSignature", "", contract.VerifySignatureResult{Valid: true})
		wt = b.workflowTask()
		b.activityCancelRequested(wt, schedID)
		b.activity(wt, "WriteEvidence", "", out)
		wt = b.workflowTask()
		replay(t, b.complete(wt, out))
	})
}

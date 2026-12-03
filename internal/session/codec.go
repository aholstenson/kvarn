package session

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/aholstenson/kvarn/internal/agent/cost"
)

// Durable event kinds. Only these are persisted to the event log; every other
// event is broadcast live-only. Keep this set in sync with the Store
// conformance suite and the codec switch below.
//
// kindAgentTurn is the one kind a payload can decline: the responding phase is
// a live-only marker that the wait on the provider is over, and history has the
// started/ended pair to measure between.
const (
	kindStateChange     = "state_change"
	kindAgentMessage    = "agent_message"
	kindAgentToolUse    = "agent_tool_use"
	kindAgentToolResult = "agent_tool_result"
	kindStepResult      = "step_result"
	kindCost            = "cost"
	kindPullRequest     = "pull_request"
	kindVMInfo          = "vm_info"
	kindAgentTurn       = "agent_turn"
	kindAgentRetry      = "agent_retry"
	kindSubAgent        = "sub_agent"
	kindUserMessage     = "user_message"
	kindInputRequested  = "input_requested"
	kindTurn            = "turn"
	kindLifecycle       = "lifecycle"
	kindCheckpoint      = "checkpoint"
	kindBudget          = "budget"
	// kindBootTiming is declared in boottiming.go, kindPreview in
	// preview.go and kindSubmitResult in submit.go, each with its event.
)

// TurnEventKind is the durable kind of a TurnEvent. Exported for stores that
// look up the newest turn of a session in their own query; see
// InterruptedTurn.
const TurnEventKind = kindTurn

// payloadCap bounds the serialized size of a single persisted event payload.
// Live watchers still receive the full untruncated event; only the durable
// copy is trimmed so a single huge tool result can't bloat the database.
const payloadCap = 256 * 1024

// truncationMarker is appended to a string field that was trimmed to satisfy
// payloadCap. Paired with a `truncated` marker on the payload.
const truncationMarker = "…[truncated]"

// ToMicros / FromMicros convert between time.Time and the unix-microsecond UTC
// integer the session store persists. Centralised here so both stores (and the
// sqlite subpackage) agree on the wire representation of timestamps.
func ToMicros(t time.Time) int64    { return t.UTC().UnixMicro() }
func FromMicros(us int64) time.Time { return time.UnixMicro(us).UTC() }

// Row is the persisted column-for-column representation of a Session. Both
// stores round-trip sessions through SessionToRow/RowToSession so the cost-JSON
// encoding is exercised identically everywhere.
type Row struct {
	ID              string
	ProjectName     string
	Prompt          string
	Mode            string
	ModeSpecJSON    string
	ValidationJSON  string
	Result          string
	State           string
	Message         string
	Error           string
	PullRequestURL  string
	PRRef           string
	HeadBranch      string
	BaseBranch      string
	ParentSessionID string
	CostJSON        string
	CreatedAt       int64 // unix micros UTC
	UpdatedAt       int64 // unix micros UTC
	KeyID           string
	Priority        int
	Attempts        int
	QueuedAt        int64 // unix micros UTC
	IdempotencyKey  string
	Continuation    bool
	// MetadataJSON is the caller's annotations as a JSON object, "{}" when there
	// are none. Stored as one document rather than a side table because nothing
	// below the request boundary interprets a key: the pairs are written once
	// and read back whole.
	MetadataJSON string
	// AttachmentsJSON describes the submission's attachments as a JSON array,
	// "[]" when there are none. Only the description lives on the row; the
	// content is stored apart, keyed by digest, so reading a session never
	// reads the bytes.
	AttachmentsJSON string
	// PRWrittenJSON is the pull request text the session last wrote, as a JSON
	// object, or "" when it wrote none.
	PRWrittenJSON string
	Interactive   bool
	// BudgetMaxUSD is the raised session total, 0 when none. Only
	// Store.SetBudget writes it after creation.
	BudgetMaxUSD float64
	// PreviewRequest is what the submission asked for the session's preview.
	// PreviewDecision and PreviewLabel are the decision the first boot made;
	// only Store.DecidePreview writes them.
	PreviewRequest  string
	PreviewDecision string
	PreviewLabel    string
}

// SessionToRow converts a Session into its persisted Row form, marshalling the
// cost report and the metadata to JSON.
func SessionToRow(s *Session) (Row, error) {
	costJSON := "{}"
	if b, err := json.Marshal(s.Cost); err != nil {
		return Row{}, fmt.Errorf("marshal cost: %w", err)
	} else {
		costJSON = string(b)
	}
	metadataJSON := "{}"
	if len(s.Metadata) > 0 {
		b, err := json.Marshal(s.Metadata)
		if err != nil {
			return Row{}, fmt.Errorf("marshal metadata: %w", err)
		}
		metadataJSON = string(b)
	}
	attachmentsJSON := "[]"
	if len(s.Attachments) > 0 {
		b, err := json.Marshal(s.Attachments)
		if err != nil {
			return Row{}, fmt.Errorf("marshal attachments: %w", err)
		}
		attachmentsJSON = string(b)
	}
	prWrittenJSON := ""
	if s.PullRequestWritten != nil {
		b, err := json.Marshal(s.PullRequestWritten)
		if err != nil {
			return Row{}, fmt.Errorf("marshal pull request text: %w", err)
		}
		prWrittenJSON = string(b)
	}
	return Row{
		ID:              s.ID,
		ProjectName:     s.ProjectName,
		Prompt:          s.Prompt,
		Mode:            s.Mode,
		ModeSpecJSON:    s.ModeSpecJSON,
		ValidationJSON:  s.ValidationJSON,
		Result:          s.Result,
		State:           string(s.State),
		Message:         s.Message,
		Error:           s.Error,
		PullRequestURL:  s.PullRequestURL,
		PRRef:           s.PRRef,
		HeadBranch:      s.HeadBranch,
		BaseBranch:      s.BaseBranch,
		ParentSessionID: s.ParentSessionID,
		CostJSON:        costJSON,
		CreatedAt:       ToMicros(s.CreatedAt),
		UpdatedAt:       ToMicros(s.UpdatedAt),
		KeyID:           s.KeyID,
		Priority:        s.Priority,
		Attempts:        s.Attempts,
		QueuedAt:        ToMicros(s.QueuedAt),
		IdempotencyKey:  s.IdempotencyKey,
		Continuation:    s.Continuation,
		MetadataJSON:    metadataJSON,
		AttachmentsJSON: attachmentsJSON,
		PRWrittenJSON:   prWrittenJSON,
		Interactive:     s.Interactive,
		BudgetMaxUSD:    s.BudgetMaxUSD,
		PreviewRequest:  string(s.PreviewRequest),
		PreviewDecision: string(s.PreviewDecision),
		PreviewLabel:    s.PreviewLabel,
	}, nil
}

// RowToSession reconstructs a Session from its persisted Row form,
// unmarshalling the cost report and the metadata from JSON.
func RowToSession(r Row) (*Session, error) {
	var report cost.Report
	if r.CostJSON != "" && r.CostJSON != "{}" {
		if err := json.Unmarshal([]byte(r.CostJSON), &report); err != nil {
			return nil, fmt.Errorf("unmarshal cost: %w", err)
		}
	}
	var metadata map[string]string
	if r.MetadataJSON != "" && r.MetadataJSON != "{}" {
		if err := json.Unmarshal([]byte(r.MetadataJSON), &metadata); err != nil {
			return nil, fmt.Errorf("unmarshal metadata: %w", err)
		}
	}
	var attachments []Attachment
	if r.AttachmentsJSON != "" && r.AttachmentsJSON != "[]" {
		if err := json.Unmarshal([]byte(r.AttachmentsJSON), &attachments); err != nil {
			return nil, fmt.Errorf("unmarshal attachments: %w", err)
		}
	}
	var prWritten *PullRequestText
	if r.PRWrittenJSON != "" {
		prWritten = &PullRequestText{}
		if err := json.Unmarshal([]byte(r.PRWrittenJSON), prWritten); err != nil {
			return nil, fmt.Errorf("unmarshal pull request text: %w", err)
		}
	}
	return &Session{
		ID:              r.ID,
		ProjectName:     r.ProjectName,
		Prompt:          r.Prompt,
		Mode:            r.Mode,
		ModeSpecJSON:    r.ModeSpecJSON,
		ValidationJSON:  r.ValidationJSON,
		Result:          r.Result,
		State:           State(r.State),
		Message:         r.Message,
		Error:           r.Error,
		PullRequestURL:  r.PullRequestURL,
		PRRef:           r.PRRef,
		HeadBranch:      r.HeadBranch,
		BaseBranch:      r.BaseBranch,
		ParentSessionID: r.ParentSessionID,
		Cost:            report,
		CreatedAt:       FromMicros(r.CreatedAt),
		UpdatedAt:       FromMicros(r.UpdatedAt),
		KeyID:           r.KeyID,
		Priority:        r.Priority,
		Attempts:        r.Attempts,
		QueuedAt:        FromMicros(r.QueuedAt),
		IdempotencyKey:  r.IdempotencyKey,
		Continuation:    r.Continuation,
		Metadata:        metadata,
		Attachments:     attachments,

		PullRequestWritten: prWritten,
		Interactive:        r.Interactive,
		BudgetMaxUSD:       r.BudgetMaxUSD,
		PreviewRequest:     PreviewChoice(r.PreviewRequest),
		PreviewDecision:    PreviewChoice(r.PreviewDecision),
		PreviewLabel:       r.PreviewLabel,
	}, nil
}

// EncodeStateChange returns the durable (kind, payload) for a session's current
// state. Store implementations use it when synthesising the state_change events
// that ReconcileNonTerminal appends.
func EncodeStateChange(s *Session) (kind string, payload []byte, err error) {
	kind, payload, _, err = encodeEvent(StateChangeEvent{Session: s})
	return kind, payload, err
}

// EncodeUserMessage returns the durable (kind, payload) for a user message.
// The Manager uses it to build the MessageAppend it hands to the store.
func EncodeUserMessage(e UserMessageEvent) (kind string, payload []byte, err error) {
	kind, payload, _, err = encodeEvent(e)
	return kind, payload, err
}

// InterruptedTurn closes a turn that a dead orchestrator left open. Given the
// payload of the newest TurnEventKind event of a session (nil when it has
// none), it reports whether that event opened a turn that never ended and, if
// so, returns the durable (kind, payload) of the TurnEnded event that records
// the turn as interrupted with reason as its error. Both stores call it from
// ReconcileStartup, so they agree on what an open turn is.
func InterruptedTurn(sessionID string, lastTurnPayload []byte, reason string) (kind string, payload []byte, ok bool, err error) {
	if lastTurnPayload == nil {
		return "", nil, false, nil
	}
	var last turnPayload
	if err := json.Unmarshal(lastTurnPayload, &last); err != nil {
		return "", nil, false, fmt.Errorf("decode turn event: %w", err)
	}
	if TurnPhase(last.Phase) != TurnStarted {
		return "", nil, false, nil
	}
	kind, payload, _, err = encodeEvent(TurnEvent{
		SessionID: sessionID,
		Phase:     TurnEnded,
		Turn:      last.Turn,
		Outcome:   TurnOutcomeInterrupted,
		Error:     reason,
	})
	if err != nil {
		return "", nil, false, err
	}
	return kind, payload, true, nil
}

// ---- Event payloads ----

type stateChangePayload struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	State     string `json:"state"`
	Message   string `json:"message"`
	Error     string `json:"error,omitempty"`
}

type agentMessagePayload struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id,omitempty"`
	Text      string `json:"text"`
	Final     bool   `json:"final"`
}

type agentToolUsePayload struct {
	SessionID     string `json:"session_id"`
	AgentID       string `json:"agent_id,omitempty"`
	ToolID        string `json:"tool_id"`
	ArgumentsJSON string `json:"arguments_json"`
}

type agentToolResultPayload struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id,omitempty"`
	ToolID    string `json:"tool_id"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	Truncated bool   `json:"truncated,omitempty"`
}

type agentTurnPayload struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id,omitempty"`
	Phase     int    `json:"phase"`
	Step      int    `json:"step"`
	Model     string `json:"model,omitempty"`
	Final     bool   `json:"final,omitempty"`
}

type agentRetryPayload struct {
	SessionID   string `json:"session_id"`
	AgentID     string `json:"agent_id,omitempty"`
	Step        int    `json:"step"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	DelayMs     int64  `json:"delay_ms"`
	StatusCode  int    `json:"status_code,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Error       string `json:"error,omitempty"`
}

type subAgentPayload struct {
	SessionID   string `json:"session_id"`
	AgentID     string `json:"agent_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Phase       int    `json:"phase"`
	Model       string `json:"model,omitempty"`
	Steps       int    `json:"steps,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`
	Error       string `json:"error,omitempty"`
}

type stepResultPayload struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Phase     int    `json:"phase"`
	ExitCode  int32  `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Passed    bool   `json:"passed"`
	Skipped   bool   `json:"skipped"`
	Truncated bool   `json:"truncated,omitempty"`
}

type costPayload struct {
	SessionID string      `json:"session_id"`
	Kind      int         `json:"kind"`
	Report    cost.Report `json:"report"`
	Limit     cost.Limit  `json:"limit"`
}

type pullRequestPayload struct {
	SessionID string `json:"session_id"`
	URL       string `json:"url"`
	Ref       string `json:"ref"`
	Branch    string `json:"branch"`
}

// UnmarshalJSON accepts both the current string `ref` and the numeric `number`
// written before the PR identifier became forge-opaque, so history recorded by
// an older build stays replayable. Encoding always emits `ref`.
func (p *pullRequestPayload) UnmarshalJSON(data []byte) error {
	var raw struct {
		SessionID string `json:"session_id"`
		URL       string `json:"url"`
		Ref       string `json:"ref"`
		Number    *int   `json:"number"`
		Branch    string `json:"branch"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.SessionID = raw.SessionID
	p.URL = raw.URL
	p.Branch = raw.Branch
	p.Ref = raw.Ref
	if p.Ref == "" && raw.Number != nil {
		p.Ref = strconv.Itoa(*raw.Number)
	}
	return nil
}

type vmInfoPayload struct {
	SessionID   string `json:"session_id"`
	CpuCount    int32  `json:"cpu_count"`
	CpuModel    string `json:"cpu_model"`
	MemTotalMB  int64  `json:"mem_total_mb"`
	MemAvailMB  int64  `json:"mem_avail_mb"`
	DiskUsedMB  int64  `json:"disk_used_mb"`
	DiskTotalMB int64  `json:"disk_total_mb"`
}

type userMessagePayload struct {
	SessionID      string       `json:"session_id"`
	Text           string       `json:"text"`
	Attachments    []Attachment `json:"attachments,omitempty"`
	KeyID          string       `json:"key_id,omitempty"`
	IdempotencyKey string       `json:"idempotency_key,omitempty"`
	Truncated      bool         `json:"truncated,omitempty"`
}

type inputRequestedPayload struct {
	SessionID string   `json:"session_id"`
	Turn      int      `json:"turn"`
	Question  string   `json:"question"`
	Choices   []string `json:"choices,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

type turnPayload struct {
	SessionID string `json:"session_id"`
	Phase     int    `json:"phase"`
	Turn      int    `json:"turn"`
	Outcome   int    `json:"outcome,omitempty"`
	Error     string `json:"error,omitempty"`
}

type lifecyclePayload struct {
	SessionID  string `json:"session_id"`
	Phase      int    `json:"phase"`
	Method     int    `json:"method"`
	DurationMs int64  `json:"duration_ms"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
}

type checkpointPayload struct {
	SessionID    string `json:"session_id"`
	Turn         int    `json:"turn"`
	Commit       string `json:"commit"`
	ChangedFiles int    `json:"changed_files"`
}

type budgetPayload struct {
	SessionID        string  `json:"session_id"`
	Kind             int     `json:"kind"`
	SpentUSD         float64 `json:"spent_usd"`
	LimitUSD         float64 `json:"limit_usd"`
	PreviousLimitUSD float64 `json:"previous_limit_usd,omitempty"`
	CeilingUSD       float64 `json:"ceiling_usd"`
	TurnSpentUSD     float64 `json:"turn_spent_usd,omitempty"`
	TurnLimitUSD     float64 `json:"turn_limit_usd,omitempty"`
	Turn             int     `json:"turn,omitempty"`
	KeyID            string  `json:"key_id,omitempty"`
}

// encodeEvent maps a session Event to its durable (kind, payload). The boolean
// return is false for events that are broadcast live-only (ephemeral) — the
// caller must not persist those. Payloads are capped at payloadCap.
func encodeEvent(e Event) (kind string, payload []byte, durable bool, err error) {
	switch ev := e.(type) {
	case StateChangeEvent:
		p := stateChangePayload{
			SessionID: ev.Session.ID,
			Project:   ev.Session.ProjectName,
			State:     string(ev.Session.State),
			Message:   ev.Session.Message,
			Error:     ev.Session.Error,
		}
		b, err := json.Marshal(p)
		return kindStateChange, b, true, err
	case AgentMessageEvent:
		p := agentMessagePayload{
			SessionID: ev.SessionID,
			AgentID:   ev.AgentID,
			Text:      ev.Text,
			Final:     ev.Final,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Text = trimField(p.Text, remaining)
		})
		return kindAgentMessage, b, true, err
	case AgentToolUseEvent:
		p := agentToolUsePayload{
			SessionID:     ev.SessionID,
			AgentID:       ev.AgentID,
			ToolID:        ev.ToolID,
			ArgumentsJSON: ev.ArgumentsJSON,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.ArgumentsJSON = trimField(p.ArgumentsJSON, remaining)
		})
		return kindAgentToolUse, b, true, err
	case AgentToolResultEvent:
		p := agentToolResultPayload{
			SessionID: ev.SessionID,
			AgentID:   ev.AgentID,
			ToolID:    ev.ToolID,
			Result:    ev.Result,
			IsError:   ev.IsError,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Result = trimField(p.Result, remaining)
			p.Truncated = true
		})
		return kindAgentToolResult, b, true, err
	case AgentTurnEvent:
		p := agentTurnPayload{
			SessionID: ev.SessionID,
			AgentID:   ev.AgentID,
			Phase:     int(ev.Phase),
			Step:      ev.Step,
			Model:     ev.Model,
			Final:     ev.Final,
		}
		b, err := json.Marshal(p)
		return kindAgentTurn, b, ev.Phase != AgentTurnResponding, err
	case AgentRetryEvent:
		p := agentRetryPayload{
			SessionID:   ev.SessionID,
			AgentID:     ev.AgentID,
			Step:        ev.Step,
			Attempt:     ev.Attempt,
			MaxAttempts: ev.MaxAttempts,
			DelayMs:     ev.Delay.Milliseconds(),
			StatusCode:  ev.StatusCode,
			Provider:    ev.Provider,
			Model:       ev.Model,
			Error:       ev.Error,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Error = trimField(p.Error, remaining)
		})
		return kindAgentRetry, b, true, err
	case SubAgentEvent:
		p := subAgentPayload{
			SessionID:   ev.SessionID,
			AgentID:     ev.AgentID,
			Name:        ev.Name,
			Description: ev.Description,
			Phase:       int(ev.Phase),
			Model:       ev.Model,
			Steps:       ev.Steps,
			DurationMs:  ev.Duration.Milliseconds(),
			Error:       ev.Error,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			// The description is the parent's own words and short; the error
			// is what can grow without bound.
			p.Error = trimField(p.Error, remaining)
		})
		return kindSubAgent, b, true, err
	case StepResultEvent:
		p := stepResultPayload{
			SessionID: ev.SessionID,
			Name:      ev.Name,
			Phase:     int(ev.Phase),
			ExitCode:  ev.ExitCode,
			Stdout:    ev.Stdout,
			Stderr:    ev.Stderr,
			Passed:    ev.Passed,
			Skipped:   ev.Skipped,
		}
		// Trim stdout first, then stderr if still over budget; split the
		// remaining allowance between them.
		b, err := marshalCapped(&p, func(remaining int) {
			half := remaining / 2
			p.Stdout = trimField(p.Stdout, half)
			p.Stderr = trimField(p.Stderr, remaining-half)
			p.Truncated = true
		})
		return kindStepResult, b, true, err
	case CostEvent:
		p := costPayload{
			SessionID: ev.SessionID,
			Kind:      int(ev.Kind),
			Report:    ev.Report,
			Limit:     ev.Limit,
		}
		b, err := json.Marshal(p)
		return kindCost, b, true, err
	case PullRequestEvent:
		p := pullRequestPayload{
			SessionID: ev.SessionID,
			URL:       ev.URL,
			Ref:       ev.Ref,
			Branch:    ev.Branch,
		}
		b, err := json.Marshal(p)
		return kindPullRequest, b, true, err
	case VmInfoEvent:
		p := vmInfoPayload{
			SessionID:   ev.SessionID,
			CpuCount:    ev.CpuCount,
			CpuModel:    ev.CpuModel,
			MemTotalMB:  ev.MemTotalMB,
			MemAvailMB:  ev.MemAvailMB,
			DiskUsedMB:  ev.DiskUsedMB,
			DiskTotalMB: ev.DiskTotalMB,
		}
		b, err := json.Marshal(p)
		return kindVMInfo, b, true, err
	case UserMessageEvent:
		p := userMessagePayload{
			SessionID:      ev.SessionID,
			Text:           ev.Text,
			Attachments:    describeAttachments(ev.Attachments),
			KeyID:          ev.KeyID,
			IdempotencyKey: ev.IdempotencyKey,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Text = trimField(p.Text, remaining)
			p.Truncated = true
		})
		return kindUserMessage, b, true, err
	case InputRequestedEvent:
		p := inputRequestedPayload{
			SessionID: ev.SessionID,
			Turn:      ev.Turn,
			Question:  ev.Question,
			Choices:   ev.Choices,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			// The choices are short labels; the question is the agent's own
			// text and can grow without bound.
			p.Question = trimField(p.Question, remaining)
			p.Truncated = true
		})
		return kindInputRequested, b, true, err
	case TurnEvent:
		p := turnPayload{
			SessionID: ev.SessionID,
			Phase:     int(ev.Phase),
			Turn:      ev.Turn,
			Outcome:   int(ev.Outcome),
			Error:     ev.Error,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Error = trimField(p.Error, remaining)
		})
		return kindTurn, b, true, err
	case LifecycleEvent:
		p := lifecyclePayload{
			SessionID:  ev.SessionID,
			Phase:      int(ev.Phase),
			Method:     int(ev.Method),
			DurationMs: ev.Duration.Milliseconds(),
			Reason:     ev.Reason,
			Error:      ev.Error,
		}
		b, err := marshalCapped(&p, func(remaining int) {
			p.Error = trimField(p.Error, remaining)
		})
		return kindLifecycle, b, true, err
	case CheckpointEvent:
		p := checkpointPayload{
			SessionID:    ev.SessionID,
			Turn:         ev.Turn,
			Commit:       ev.Commit,
			ChangedFiles: ev.ChangedFiles,
		}
		b, err := json.Marshal(p)
		return kindCheckpoint, b, true, err
	case BudgetEvent:
		b, err := json.Marshal(budgetPayload{
			SessionID:        ev.SessionID,
			Kind:             int(ev.Kind),
			SpentUSD:         ev.SpentUSD,
			LimitUSD:         ev.LimitUSD,
			PreviousLimitUSD: ev.PreviousLimitUSD,
			CeilingUSD:       ev.CeilingUSD,
			TurnSpentUSD:     ev.TurnSpentUSD,
			TurnLimitUSD:     ev.TurnLimitUSD,
			Turn:             ev.Turn,
			KeyID:            ev.KeyID,
		})
		return kindBudget, b, true, err
	case BootTimingEvent:
		b, err := encodeBootTiming(ev)
		return kindBootTiming, b, true, err
	case PreviewEvent:
		b, err := encodePreview(ev)
		return kindPreview, b, true, err
	case SubmitResultEvent:
		b, err := encodeSubmitResult(ev)
		return kindSubmitResult, b, true, err
	default:
		return "", nil, false, nil
	}
}

// decodeEvent reconstructs a session Event from its persisted (kind, payload).
// Used for replaying history to watchers and for polling.
func decodeEvent(kind string, payload []byte) (Event, error) {
	switch kind {
	case kindStateChange:
		var p stateChangePayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return StateChangeEvent{Session: &Session{
			ID:          p.SessionID,
			ProjectName: p.Project,
			State:       State(p.State),
			Message:     p.Message,
			Error:       p.Error,
		}}, nil
	case kindAgentMessage:
		var p agentMessagePayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return AgentMessageEvent{SessionID: p.SessionID, AgentID: p.AgentID, Text: p.Text, Final: p.Final}, nil
	case kindAgentToolUse:
		var p agentToolUsePayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return AgentToolUseEvent{SessionID: p.SessionID, AgentID: p.AgentID, ToolID: p.ToolID, ArgumentsJSON: p.ArgumentsJSON}, nil
	case kindAgentToolResult:
		var p agentToolResultPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return AgentToolResultEvent{SessionID: p.SessionID, AgentID: p.AgentID, ToolID: p.ToolID, Result: p.Result, IsError: p.IsError}, nil
	case kindAgentTurn:
		var p agentTurnPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return AgentTurnEvent{
			SessionID: p.SessionID,
			AgentID:   p.AgentID,
			Phase:     AgentTurnPhase(p.Phase),
			Step:      p.Step,
			Model:     p.Model,
			Final:     p.Final,
		}, nil
	case kindAgentRetry:
		var p agentRetryPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return AgentRetryEvent{
			SessionID:   p.SessionID,
			AgentID:     p.AgentID,
			Step:        p.Step,
			Attempt:     p.Attempt,
			MaxAttempts: p.MaxAttempts,
			Delay:       time.Duration(p.DelayMs) * time.Millisecond,
			StatusCode:  p.StatusCode,
			Provider:    p.Provider,
			Model:       p.Model,
			Error:       p.Error,
		}, nil
	case kindSubAgent:
		var p subAgentPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return SubAgentEvent{
			SessionID:   p.SessionID,
			AgentID:     p.AgentID,
			Name:        p.Name,
			Description: p.Description,
			Phase:       SubAgentPhase(p.Phase),
			Model:       p.Model,
			Steps:       p.Steps,
			Duration:    time.Duration(p.DurationMs) * time.Millisecond,
			Error:       p.Error,
		}, nil
	case kindStepResult:
		var p stepResultPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return StepResultEvent{
			SessionID: p.SessionID,
			Name:      p.Name,
			Phase:     StepPhase(p.Phase),
			ExitCode:  p.ExitCode,
			Stdout:    p.Stdout,
			Stderr:    p.Stderr,
			Passed:    p.Passed,
			Skipped:   p.Skipped,
		}, nil
	case kindCost:
		var p costPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return CostEvent{SessionID: p.SessionID, Kind: CostUpdateKind(p.Kind), Report: p.Report, Limit: p.Limit}, nil
	case kindPullRequest:
		var p pullRequestPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return PullRequestEvent{SessionID: p.SessionID, URL: p.URL, Ref: p.Ref, Branch: p.Branch}, nil
	case kindVMInfo:
		var p vmInfoPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return VmInfoEvent{
			SessionID:   p.SessionID,
			CpuCount:    p.CpuCount,
			CpuModel:    p.CpuModel,
			MemTotalMB:  p.MemTotalMB,
			MemAvailMB:  p.MemAvailMB,
			DiskUsedMB:  p.DiskUsedMB,
			DiskTotalMB: p.DiskTotalMB,
		}, nil
	case kindUserMessage:
		var p userMessagePayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return UserMessageEvent{
			SessionID:      p.SessionID,
			Text:           p.Text,
			Attachments:    p.Attachments,
			KeyID:          p.KeyID,
			IdempotencyKey: p.IdempotencyKey,
		}, nil
	case kindInputRequested:
		var p inputRequestedPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return InputRequestedEvent{
			SessionID: p.SessionID,
			Turn:      p.Turn,
			Question:  p.Question,
			Choices:   p.Choices,
		}, nil
	case kindTurn:
		var p turnPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return TurnEvent{
			SessionID: p.SessionID,
			Phase:     TurnPhase(p.Phase),
			Turn:      p.Turn,
			Outcome:   TurnOutcome(p.Outcome),
			Error:     p.Error,
		}, nil
	case kindLifecycle:
		var p lifecyclePayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return LifecycleEvent{
			SessionID: p.SessionID,
			Phase:     LifecyclePhase(p.Phase),
			Method:    LifecycleMethod(p.Method),
			Duration:  time.Duration(p.DurationMs) * time.Millisecond,
			Reason:    p.Reason,
			Error:     p.Error,
		}, nil
	case kindCheckpoint:
		var p checkpointPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return CheckpointEvent{
			SessionID:    p.SessionID,
			Turn:         p.Turn,
			Commit:       p.Commit,
			ChangedFiles: p.ChangedFiles,
		}, nil
	case kindBudget:
		var p budgetPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil, err
		}
		return BudgetEvent{
			SessionID:        p.SessionID,
			Kind:             BudgetEventKind(p.Kind),
			SpentUSD:         p.SpentUSD,
			LimitUSD:         p.LimitUSD,
			PreviousLimitUSD: p.PreviousLimitUSD,
			CeilingUSD:       p.CeilingUSD,
			TurnSpentUSD:     p.TurnSpentUSD,
			TurnLimitUSD:     p.TurnLimitUSD,
			Turn:             p.Turn,
			KeyID:            p.KeyID,
		}, nil
	case kindBootTiming:
		return decodeBootTiming(payload)
	case kindPreview:
		return decodePreview(payload)
	case kindSubmitResult:
		return decodeSubmitResult(payload)
	default:
		return nil, fmt.Errorf("unknown event kind %q", kind)
	}
}

// marshalCapped marshals v; if the result exceeds payloadCap it invokes trim
// with the byte budget the variable-length field(s) may occupy, then
// re-marshals. trim mutates v in place (it captures pointers to v's fields).
func marshalCapped(v any, trim func(remaining int)) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(b) <= payloadCap {
		return b, nil
	}
	// Budget for the trimmable field(s) = cap minus the fixed overhead
	// (everything else in the serialized form). Reserve slack for the marker
	// and JSON escaping growth.
	overhead := len(b) - trimmableLen(v)
	remaining := payloadCap - overhead - 1024
	if remaining < 0 {
		remaining = 0
	}
	trim(remaining)
	b, err = json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// trimmableLen returns the combined length of the large free-text fields a
// payload type carries, so marshalCapped can size its trim budget.
func trimmableLen(v any) int {
	switch p := v.(type) {
	case *agentMessagePayload:
		return len(p.Text)
	case *agentToolUsePayload:
		return len(p.ArgumentsJSON)
	case *agentToolResultPayload:
		return len(p.Result)
	case *agentRetryPayload:
		return len(p.Error)
	case *subAgentPayload:
		return len(p.Error)
	case *stepResultPayload:
		return len(p.Stdout) + len(p.Stderr)
	case *userMessagePayload:
		return len(p.Text)
	case *inputRequestedPayload:
		return len(p.Question)
	case *turnPayload:
		return len(p.Error)
	case *lifecyclePayload:
		return len(p.Error)
	case *submitResultPayload:
		return len(p.Message)
	default:
		return 0
	}
}

// trimField truncates s to at most max bytes (snapped to a UTF-8 boundary) and
// appends the truncation marker. Returns s unchanged when it already fits.
func trimField(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= len(truncationMarker) {
		return truncationMarker
	}
	cut := max - len(truncationMarker)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncationMarker
}

package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Request is one prompt for a project lane.
type Request struct {
	Lane      string
	Dir       string
	SessionID string
	Prompt    string
	Images    []string
}

// Owner describes the ready identity of a cake serve process.
type Owner struct {
	ID        string
	SessionID string
	Protocol  string
	Version   int
	Resumed   bool
	CWD       string
	Features  []string
}

// HasFeature reports whether a serve owner advertised an additive capability.
func (o Owner) HasFeature(name string) bool {
	for _, feature := range o.Features {
		if feature == name {
			return true
		}
	}
	return false
}

// CompactionProgress is one live native compaction lifecycle update.
type CompactionProgress struct {
	Active       bool
	Status       string
	Trigger      string
	BeforeTokens uint64
	AfterTokens  uint64
	DurationMS   uint64
}

// CompactionSummary is the bounded, non-secret result of one captured
// compaction lifecycle attempt. It never carries the generated summary text.
type CompactionSummary struct {
	Status          string
	Trigger         string
	BeforeTokens    uint64
	AfterTokens     uint64
	RetainedCount   int
	RetiredCount    int
	DurationMS      uint64
	SummaryTimeMS   uint64
	Basis           string
	Reason          string
	FailureClass    string
	CachedTokens    uint64
	InputTokens     uint64
	OutputTokens    uint64
	ReasoningTokens uint64
	TotalTokens     uint64
	Model           string
	ModelConfig     string
}

// Events are the synchronous callbacks a runner invokes while consuming a
// cake stream. Returning an error stops the current task. OnMCP may also run
// while a serve owner is idle after a task has settled.
type Events struct {
	OnReady      func(Owner) error
	OnSession    func(string) error
	OnAssistant  func(string) error
	OnTool       func(string) error
	OnCompaction func(CompactionProgress) error
	OnMCP        func(MCPEvent)
}

type summaryUsageRecord struct {
	InputTokens     uint64 `json:"input_tokens"`
	CachedTokens    uint64 `json:"cached_tokens"`
	OutputTokens    uint64 `json:"output_tokens"`
	ReasoningTokens uint64 `json:"reasoning_tokens"`
	TotalTokens     uint64 `json:"total_tokens"`
}

type compactionEstimate struct {
	BeforeTokens uint64 `json:"before_tokens"`
	AfterTokens  uint64 `json:"after_tokens"`
	Basis        string `json:"basis"`
}

// wireFrame decodes both serve control frames and task-scoped stream-json
// records. Unknown fields and unknown frame types are intentionally ignored.
type wireFrame struct {
	Type              string          `json:"type"`
	Protocol          string          `json:"protocol"`
	Version           int             `json:"version"`
	SessionID         string          `json:"session_id"`
	Resumed           bool            `json:"resumed"`
	CWD               string          `json:"cwd"`
	Features          *[]string       `json:"features"`
	ID                string          `json:"id"`
	PromptID          string          `json:"prompt_id"`
	TaskID            string          `json:"task_id"`
	Position          int             `json:"position"`
	QueueDepth        int             `json:"queue_depth"`
	Outcome           string          `json:"outcome"`
	Code              string          `json:"code"`
	Message           string          `json:"message"`
	Fatal             bool            `json:"fatal"`
	RequestType       string          `json:"request_type"`
	Server            string          `json:"server"`
	State             string          `json:"state"`
	Hint              string          `json:"hint"`
	Reason            string          `json:"reason"`
	Subtype           string          `json:"subtype"`
	IsError           bool            `json:"is_error"`
	Result            string          `json:"result"`
	Role              string          `json:"role"`
	Name              string          `json:"name"`
	Content           json.RawMessage `json:"content"`
	Error             json.RawMessage `json:"error"`
	DurationMS        uint64          `json:"duration_ms"`
	TurnCount         uint32          `json:"turn_count"`
	ToolCallCount     uint32          `json:"tool_call_count"`
	Usage             usageRecord     `json:"usage"`
	PermissionDenials []string        `json:"permission_denials"`
	Model             json.RawMessage `json:"model"`
	ModelConfig       string          `json:"model_config"`

	CheckpointID          string              `json:"checkpoint_id"`
	Trigger               string              `json:"trigger"`
	Status                string              `json:"status"`
	EstimatedBeforeTokens uint64              `json:"estimated_before_tokens"`
	EstimatedAfterTokens  uint64              `json:"estimated_after_tokens"`
	EstimatedInput        compactionEstimate  `json:"estimated_input"`
	ContextWindow         uint32              `json:"context_window"`
	RetiredCount          int                 `json:"retired_count"`
	RetainedCount         *int                `json:"retained_count"`
	Retained              []json.RawMessage   `json:"retained"`
	Basis                 string              `json:"basis"`
	FailureClass          string              `json:"failure_class"`
	ElapsedMS             uint64              `json:"elapsed_ms"`
	SummaryTimeMS         uint64              `json:"summary_time_ms"`
	SummaryUsage          *summaryUsageRecord `json:"summary_usage"`
}

func (f *wireFrame) modelName() string {
	if len(f.Model) == 0 {
		return ""
	}
	var model string
	if json.Unmarshal(f.Model, &model) == nil {
		return model
	}
	return ""
}

func (f *wireFrame) compactionModel() (string, string) {
	if len(f.Model) == 0 {
		return "", ""
	}
	var model struct {
		Model       string `json:"model"`
		ModelConfig string `json:"model_config"`
	}
	if json.Unmarshal(f.Model, &model) != nil {
		return "", ""
	}
	return model.Model, model.ModelConfig
}

type compactionState struct {
	trigger       string
	beforeTokens  uint64
	afterTokens   uint64
	basis         string
	startedAt     time.Time
	summaryTimeMS uint64
	summaryUsage  *summaryUsageRecord
	model         string
	modelConfig   string
	retainedCount int
	retainedKnown bool
}

type streamState struct {
	result Result
	events Events

	complete bool

	compactions map[string]*compactionState
	startOrder  []string
	summaries   []CompactionSummary
}

func newStreamState(result *Result, events Events) *streamState {
	return &streamState{
		result:      *result,
		events:      events,
		compactions: make(map[string]*compactionState),
	}
}

func (s *streamState) takeResult() Result {
	result := s.result
	result.Compactions = append([]CompactionSummary(nil), s.summaries...)
	return result
}

func (s *streamState) handle(f *wireFrame, now time.Time) error {
	switch f.Type {
	case "task_start":
		if f.SessionID == "" {
			return errors.New("cake task_start missing session_id")
		}
		s.result.SessionID = f.SessionID
		s.result.Model = f.modelName()
		s.result.ModelConfig = f.ModelConfig
		if s.events.OnSession != nil {
			if err := s.events.OnSession(s.result.SessionID); err != nil {
				return fmt.Errorf("persist cake session: %w", err)
			}
		}
	case "function_call":
		if f.Name != "" && s.events.OnTool != nil {
			if err := s.events.OnTool(f.Name); err != nil {
				return fmt.Errorf("record cake tool call: %w", err)
			}
		}
	case "message":
		if f.Role != "assistant" {
			return nil
		}
		var content string
		if len(f.Content) > 0 {
			if err := json.Unmarshal(f.Content, &content); err != nil {
				return fmt.Errorf("invalid cake assistant content: %w", err)
			}
		}
		if strings.TrimSpace(content) != "" && s.events.OnAssistant != nil {
			if err := s.events.OnAssistant(content); err != nil {
				return fmt.Errorf("deliver cake message: %w", err)
			}
		}
	case "task_complete":
		if s.complete {
			return errors.New("duplicate cake task_complete")
		}
		s.complete = true
		if f.SessionID != "" {
			s.result.SessionID = f.SessionID
		}
		s.result.Text = f.Result
		s.result.DurationMS = f.DurationMS
		s.result.TurnCount = f.TurnCount
		s.result.ToolCallCount = f.ToolCallCount
		s.result.Usage = Usage{
			InputTokens:       f.Usage.InputTokens,
			CachedInputTokens: f.Usage.InputTokensDetails.CachedTokens,
			OutputTokens:      f.Usage.OutputTokens,
			ReasoningTokens:   f.Usage.OutputTokensDetails.ReasoningTokens,
			TotalTokens:       f.Usage.TotalTokens,
		}
		s.result.PermissionDenials = f.PermissionDenials
		if f.IsError || f.Subtype != "success" {
			detail := f.Result
			if len(f.Error) > 0 && string(f.Error) != "null" {
				var msg string
				if json.Unmarshal(f.Error, &msg) == nil {
					detail = msg
				} else {
					detail = string(f.Error)
				}
			}
			if strings.TrimSpace(detail) == "" {
				s.result.Err = fmt.Errorf("cake task failed (%s)", f.Subtype)
			} else {
				s.result.Err = fmt.Errorf("cake task failed (%s): %s", f.Subtype, detail)
			}
		}
	case "compaction_start", "compaction", "compaction_end":
		return s.handleCompaction(f, now)
	}
	return nil
}

func (s *streamState) handleCompaction(f *wireFrame, now time.Time) error {
	switch f.Type {
	case "compaction_start":
		key := f.CheckpointID
		if key == "" {
			key = fmt.Sprintf("_started_%d", len(s.startOrder)+1)
		}
		if _, exists := s.compactions[key]; !exists {
			s.startOrder = append(s.startOrder, key)
		}
		s.compactions[key] = &compactionState{
			trigger:      f.Trigger,
			beforeTokens: f.EstimatedBeforeTokens,
			startedAt:    now,
		}
		return s.emitCompaction(CompactionProgress{
			Active:       true,
			Status:       "started",
			Trigger:      f.Trigger,
			BeforeTokens: f.EstimatedBeforeTokens,
		})
	case "compaction":
		key := f.CheckpointID
		state := s.compactions[key]
		if state == nil {
			state = &compactionState{}
			s.compactions[key] = state
			s.startOrder = append(s.startOrder, key)
		}
		if f.Trigger != "" {
			state.trigger = f.Trigger
		}
		if f.EstimatedInput.BeforeTokens != 0 {
			state.beforeTokens = f.EstimatedInput.BeforeTokens
		}
		if f.EstimatedInput.AfterTokens != 0 {
			state.afterTokens = f.EstimatedInput.AfterTokens
		}
		if f.EstimatedInput.Basis != "" {
			state.basis = f.EstimatedInput.Basis
		}
		if f.SummaryTimeMS != 0 {
			state.summaryTimeMS = f.SummaryTimeMS
		}
		if f.SummaryUsage != nil {
			copied := *f.SummaryUsage
			state.summaryUsage = &copied
		}
		if model, config := f.compactionModel(); model != "" || config != "" {
			state.model = model
			state.modelConfig = config
		}
		if f.Retained != nil {
			state.retainedCount = len(f.Retained)
			state.retainedKnown = true
		}
	case "compaction_end":
		key := f.CheckpointID
		state := s.compactions[key]
		delete(s.compactions, key)
		s.removeStartOrder(key)
		summary := CompactionSummary{
			Status:        f.Status,
			Trigger:       f.Trigger,
			BeforeTokens:  f.EstimatedBeforeTokens,
			AfterTokens:   f.EstimatedAfterTokens,
			RetiredCount:  f.RetiredCount,
			Basis:         f.Basis,
			Reason:        f.Reason,
			FailureClass:  f.FailureClass,
			SummaryTimeMS: f.SummaryTimeMS,
			DurationMS:    f.ElapsedMS,
		}
		if f.RetainedCount != nil {
			summary.RetainedCount = *f.RetainedCount
		} else if state != nil && state.retainedKnown {
			summary.RetainedCount = state.retainedCount
		}
		if state != nil {
			if summary.Trigger == "" {
				summary.Trigger = state.trigger
			}
			if summary.BeforeTokens == 0 {
				summary.BeforeTokens = state.beforeTokens
			}
			if summary.AfterTokens == 0 {
				summary.AfterTokens = state.afterTokens
			}
			if summary.Basis == "" {
				summary.Basis = state.basis
			}
			if summary.SummaryTimeMS == 0 {
				summary.SummaryTimeMS = state.summaryTimeMS
			}
			if state.summaryUsage != nil {
				summary.CachedTokens = state.summaryUsage.CachedTokens
				summary.InputTokens = state.summaryUsage.InputTokens
				summary.OutputTokens = state.summaryUsage.OutputTokens
				summary.ReasoningTokens = state.summaryUsage.ReasoningTokens
				summary.TotalTokens = state.summaryUsage.TotalTokens
			}
			summary.Model = state.model
			summary.ModelConfig = state.modelConfig
			if summary.DurationMS == 0 && !state.startedAt.IsZero() {
				if elapsed := now.Sub(state.startedAt); elapsed > 0 {
					summary.DurationMS = uint64(elapsed.Milliseconds())
				}
			}
		}
		if summary.DurationMS == 0 && summary.SummaryTimeMS > 0 {
			summary.DurationMS = summary.SummaryTimeMS
		}
		s.summaries = append(s.summaries, summary)
		return s.emitCompaction(CompactionProgress{
			Active:       false,
			Status:       summary.Status,
			Trigger:      summary.Trigger,
			BeforeTokens: summary.BeforeTokens,
			AfterTokens:  summary.AfterTokens,
			DurationMS:   summary.DurationMS,
		})
	}
	return nil
}

func (s *streamState) removeStartOrder(key string) {
	for i, existing := range s.startOrder {
		if existing == key {
			s.startOrder = append(s.startOrder[:i], s.startOrder[i+1:]...)
			return
		}
	}
}

func (s *streamState) emitCompaction(progress CompactionProgress) error {
	if s.events.OnCompaction == nil {
		return nil
	}
	if err := s.events.OnCompaction(progress); err != nil {
		return fmt.Errorf("record cake compaction: %w", err)
	}
	return nil
}

func (s *streamState) finish(now time.Time) error {
	if s.compactions == nil {
		return nil
	}
	keys := make([]string, 0, len(s.compactions))
	for key := range s.compactions {
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return s.startIndex(keys[i]) < s.startIndex(keys[j])
	})
	for _, key := range keys {
		state := s.compactions[key]
		if state == nil {
			continue
		}
		summary := CompactionSummary{
			Status:        "interrupted",
			Trigger:       state.trigger,
			BeforeTokens:  state.beforeTokens,
			AfterTokens:   state.afterTokens,
			Basis:         state.basis,
			RetainedCount: state.retainedCount,
			SummaryTimeMS: state.summaryTimeMS,
			Model:         state.model,
			ModelConfig:   state.modelConfig,
		}
		if state.summaryUsage != nil {
			summary.CachedTokens = state.summaryUsage.CachedTokens
			summary.InputTokens = state.summaryUsage.InputTokens
			summary.OutputTokens = state.summaryUsage.OutputTokens
			summary.ReasoningTokens = state.summaryUsage.ReasoningTokens
			summary.TotalTokens = state.summaryUsage.TotalTokens
		}
		if !state.startedAt.IsZero() {
			if elapsed := now.Sub(state.startedAt); elapsed > 0 {
				summary.DurationMS = uint64(elapsed.Milliseconds())
			}
		}
		if summary.DurationMS == 0 && summary.SummaryTimeMS > 0 {
			summary.DurationMS = summary.SummaryTimeMS
		}
		s.summaries = append(s.summaries, summary)
		if err := s.emitCompaction(CompactionProgress{
			Active:       false,
			Status:       summary.Status,
			Trigger:      summary.Trigger,
			BeforeTokens: summary.BeforeTokens,
			AfterTokens:  summary.AfterTokens,
			DurationMS:   summary.DurationMS,
		}); err != nil {
			return err
		}
	}
	s.compactions = make(map[string]*compactionState)
	s.startOrder = nil
	return nil
}

func (s *streamState) startIndex(key string) int {
	for i, existing := range s.startOrder {
		if existing == key {
			return i
		}
	}
	return len(s.startOrder)
}

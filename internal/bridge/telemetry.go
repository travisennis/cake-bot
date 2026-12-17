package bridge

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
)

const (
	telemetryDenialSample = 3
	telemetryDenialStored = 10
	telemetryLabelRunes   = 80
	failedErrorRunes      = 500
)

func summarizeTurn(res runner.Result) (state.TurnSummary, bool) {
	summary := state.TurnSummary{
		DurationMS:        res.DurationMS,
		TurnCount:         res.TurnCount,
		ToolCallCount:     res.ToolCallCount,
		InputTokens:       res.Usage.InputTokens,
		CachedInputTokens: res.Usage.CachedInputTokens,
		OutputTokens:      res.Usage.OutputTokens,
		ReasoningTokens:   res.Usage.ReasoningTokens,
		TotalTokens:       res.Usage.TotalTokens,
		Model:             res.Model,
		ModelConfig:       res.ModelConfig,
	}
	if len(res.PermissionDenials) > 0 {
		summary.DenialCount = len(res.PermissionDenials)
		summary.PermissionDenials = boundedDenials(res.PermissionDenials, telemetryDenialStored)
	}
	if summary.DurationMS == 0 && summary.TurnCount == 0 && summary.ToolCallCount == 0 &&
		summary.InputTokens == 0 && summary.CachedInputTokens == 0 &&
		summary.OutputTokens == 0 && summary.ReasoningTokens == 0 &&
		summary.TotalTokens == 0 && summary.DenialCount == 0 &&
		summary.Model == "" && summary.ModelConfig == "" {
		return summary, false
	}
	return summary, true
}

func (b *Bridge) turnTelemetry(res runner.Result, summary state.TurnSummary, hasSummary bool) string {
	var lines []string
	if b.Config.Telemetry.Footer && hasSummary {
		if stats := formatTurnStats(summary); stats != "" {
			lines = append(lines, stats)
		}
	}
	if warning := denialWarning(res.PermissionDenials); warning != "" {
		lines = append(lines, warning)
	}
	return strings.Join(lines, "\n")
}

func denialWarning(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	sample := boundedDenials(labels, telemetryDenialSample)
	if len(sample) == 0 {
		return fmt.Sprintf("⚠ %s denied by policy.", countLabel(uint64(len(labels)), "tool call", "tool calls"))
	}
	more := ""
	if remaining := len(labels) - len(sample); remaining > 0 {
		more = fmt.Sprintf(" (+%d more)", remaining)
	}
	return fmt.Sprintf("⚠ %s denied by policy: %s%s",
		countLabel(uint64(len(labels)), "tool call", "tool calls"),
		strings.Join(sample, ", "),
		more,
	)
}

func boundedDenials(labels []string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	out := make([]string, 0, limit)
	for _, label := range labels {
		label = strings.Join(strings.Fields(label), " ")
		if label == "" {
			continue
		}
		out = append(out, truncateRunes(label, telemetryLabelRunes))
		if len(out) == limit {
			break
		}
	}
	return out
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func formatTurnStats(summary state.TurnSummary) string {
	parts := make([]string, 0, 5)
	if summary.DurationMS > 0 {
		parts = append(parts, formatDurationMS(summary.DurationMS))
	}
	if summary.TurnCount > 0 {
		parts = append(parts, countLabel(uint64(summary.TurnCount), "turn", "turns"))
	}
	if summary.ToolCallCount > 0 {
		parts = append(parts, countLabel(uint64(summary.ToolCallCount), "tool", "tools"))
	}
	if summary.TotalTokens > 0 {
		if summary.InputTokens > 0 || summary.OutputTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s in / %s out",
				formatTokens(summary.InputTokens), formatTokens(summary.OutputTokens)))
		} else {
			parts = append(parts, formatTokens(summary.TotalTokens)+" tokens")
		}
	}
	if model := summaryModel(summary); model != "" {
		parts = append(parts, model)
	}
	return strings.Join(parts, " · ")
}

func formatLastTurn(summary state.TurnSummary) string {
	line := formatTurnStats(summary)
	if summary.DenialCount > 0 {
		denied := countLabel(uint64(summary.DenialCount), "denial", "denials")
		if line == "" {
			return denied
		}
		line += " · " + denied
	}
	return line
}

func summaryModel(summary state.TurnSummary) string {
	if summary.ModelConfig != "" {
		return summary.ModelConfig
	}
	return summary.Model
}

func countLabel(n uint64, singular, plural string) string {
	word := plural
	if n == 1 {
		word = singular
	}
	return fmt.Sprintf("%d %s", n, word)
}

func formatDurationMS(ms uint64) string {
	if ms == 0 {
		return ""
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", ms)
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int((d%time.Minute)/time.Second))
	default:
		return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int((d%time.Hour)/time.Minute))
	}
}

func formatTokens(n uint64) string {
	if n < 1000 {
		return strconv.FormatUint(n, 10)
	}
	value := float64(n) / 1000
	if value >= 100 {
		return fmt.Sprintf("%.0fk", value)
	}
	text := fmt.Sprintf("%.1f", value)
	text = strings.TrimSuffix(text, ".0")
	return text + "k"
}

func (b *Bridge) logCompactions(project string, compactions []runner.CompactionSummary) {
	for i, c := range compactions {
		b.Logger.Printf("compaction for project %s: index=%d status=%s trigger=%s before=%d after=%d duration_ms=%d retained=%d retired=%d basis=%s failure_class=%s cached_tokens=%d input_tokens=%d output_tokens=%d reasoning_tokens=%d total_tokens=%d summary_ms=%d model=%s model_config=%s reason=%q",
			project, i, c.Status, c.Trigger, c.BeforeTokens, c.AfterTokens, c.DurationMS,
			c.RetainedCount, c.RetiredCount, c.Basis, c.FailureClass,
			c.CachedTokens, c.InputTokens, c.OutputTokens, c.ReasoningTokens, c.TotalTokens,
			c.SummaryTimeMS, c.Model, c.ModelConfig, c.Reason)
	}
}

func compactionNotice(compactions []runner.CompactionSummary) string {
	var lines []string
	for _, c := range compactions {
		switch c.Status {
		case "committed":
			line := "Context compacted"
			if c.BeforeTokens > 0 || c.AfterTokens > 0 {
				line += fmt.Sprintf(": ~%s → ~%s tokens", formatTokens(c.BeforeTokens), formatTokens(c.AfterTokens))
			}
			if c.DurationMS > 0 {
				line += " in " + formatDurationMS(c.DurationMS)
			}
			lines = append(lines, line+".")
		case "failed":
			lines = append(lines, "Context compaction failed; the task continued.")
		}
	}
	return strings.Join(lines, "\n")
}

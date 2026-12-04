package bridge

import (
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestFormatTurnTelemetry(t *testing.T) {
	summary := state.TurnSummary{
		DurationMS:    134000,
		TurnCount:     12,
		ToolCallCount: 34,
		InputTokens:   18200,
		OutputTokens:  1100,
		TotalTokens:   19300,
		ModelConfig:   "deepseek-flash-max",
		DenialCount:   2,
	}
	if got := formatTurnStats(summary); got != "2m14s · 12 turns · 34 tools · 18.2k in / 1.1k out · deepseek-flash-max" {
		t.Fatalf("stats = %q", got)
	}
	if got := formatLastTurn(summary); got != "2m14s · 12 turns · 34 tools · 18.2k in / 1.1k out · deepseek-flash-max · 2 denials" {
		t.Fatalf("last turn = %q", got)
	}
}

func TestDenialWarningBoundsLabels(t *testing.T) {
	got := denialWarning([]string{"sandbox: write /tmp/a", "hook: deny", "judge: deny", "extra: deny"})
	if !strings.Contains(got, "4 tool calls denied by policy") || !strings.Contains(got, "(+1 more)") {
		t.Fatalf("warning = %q", got)
	}
	if strings.Contains(got, "extra: deny") {
		t.Fatalf("warning includes too many labels: %q", got)
	}
}

func TestTurnTelemetryFooterAndStatus(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telemetry = config.Telemetry{Footer: true}
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{
		SessionID:     "session-one",
		Text:          "done",
		DurationMS:    134000,
		TurnCount:     12,
		ToolCallCount: 34,
		Usage: runner.Usage{
			InputTokens:  18200,
			OutputTokens: 1100,
			TotalTokens:  19300,
		},
		Model:             "provider/model",
		ModelConfig:       "deepseek-flash-max",
		PermissionDenials: []string{"sandbox: write /tmp/x", "hook: deny"},
	}
	message := h.delivered(t, "done")
	if strings.Count(message.Text, "2m14s") != 1 {
		t.Fatalf("footer count = %q", message.Text)
	}
	for _, want := range []string{"12 turns", "34 tools", "18.2k in / 1.1k out", "deepseek-flash-max", "2 tool calls denied by policy"} {
		if !strings.Contains(message.Text, want) {
			t.Fatalf("footer missing %q: %q", want, message.Text)
		}
	}
	last := h.b.Store.Data.Lanes["p"].LastTurn
	if last == nil || last.DurationMS != 134000 || last.TurnCount != 12 || last.DenialCount != 2 || last.ModelConfig != "deepseek-flash-max" {
		t.Fatalf("last turn = %+v", last)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "last:")
	if !strings.Contains(status, "2m14s") || !strings.Contains(status, "2 denials") {
		t.Fatalf("status = %q", status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTelemetryFooterCanBeDisabledButStatusKeepsSummary(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telemetry = config.Telemetry{Footer: false}
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{SessionID: "s", Text: "done", DurationMS: 134000, TurnCount: 2, Usage: runner.Usage{TotalTokens: 1000}}
	message := h.delivered(t, "done")
	if strings.Contains(message.Text, "2m14s") {
		t.Fatalf("disabled footer appeared: %q", message.Text)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "last:")
	if !strings.Contains(status, "2m14s") || !strings.Contains(status, "2 turns") {
		t.Fatalf("status = %q", status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestDenialWarningAppearsWhenFinalTextWasStreamed(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telemetry = config.Telemetry{Footer: true}
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	if err := call.message("partial"); err != nil {
		t.Fatal(err)
	}
	h.delivered(t, "partial")
	call.finish <- runner.Result{Text: "partial", PermissionDenials: []string{"hook: deny"}}
	warning := h.sentAll(t, "denied by policy", "hook: deny")
	if strings.Count(warning, "1 tool call denied by policy") != 1 {
		t.Fatalf("warning = %q", warning)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

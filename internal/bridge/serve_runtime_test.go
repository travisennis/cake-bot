package bridge

import (
	"bytes"
	"log"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestReadySessionPersistsWhileTaskActive(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	if call.req.Lane != "p" || call.req.Prompt != "task" || call.req.Dir != h.dirs["p"] {
		t.Fatalf("request = %+v", call.req)
	}
	if call.events.OnReady == nil {
		t.Fatal("runner has no ready callback")
	}
	if err := call.events.OnReady(runner.Owner{
		SessionID: "serve-ready",
		Protocol:  "cake-serve",
		Version:   1,
		CWD:       h.dirs["p"],
		Features:  []string{"prompt_queue", "keep_queue", "prompt_cancelled"},
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "serve-ready") {
		t.Fatalf("ready session was not saved during the task:\n%s", saved)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "p: working")
	if strings.Contains(status, "serve-ready") {
		t.Fatalf("status exposed the session id:\n%s", status)
	}
	call.finish <- runner.Result{SessionID: "serve-ready", Text: "first done"}
	h.delivered(t, "first done")

	h.tg.updates <- []telegram.Update{update(3, "follow-up")}
	next := receive(t, h.r.calls)
	if next.id != "serve-ready" {
		t.Fatalf("follow-up session = %q, want serve-ready", next.id)
	}
	next.finish <- runner.Result{SessionID: "serve-ready", Text: "second done"}
	h.delivered(t, "second done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestNewRetiresServeOwnerAndClearsSession(t *testing.T) {
	h := newHarnessConfigured(t, func(d *state.Data) {
		d.Sessions["p"] = "old-session"
	}, "", nil, func(b *Bridge) {
		b.Runner.(*fakeRunner).retireCalls = make(chan string, 10)
	})
	h.tg.updates <- []telegram.Update{update(1, "/new")}
	h.sent(t, "Started a fresh conversation.")
	if lane := receive(t, h.r.retireCalls); lane != "p" {
		t.Fatalf("retired lane = %q, want p", lane)
	}
	if _, ok := h.b.Store.Data.Sessions["p"]; ok {
		t.Fatal("idle /new kept the saved session")
	}

	h.tg.updates <- []telegram.Update{update(2, "first")}
	first := receive(t, h.r.calls)
	if first.id != "" {
		t.Fatalf("first session = %q, want empty", first.id)
	}
	h.tg.updates <- []telegram.Update{update(3, "/new")}
	h.sent(t, "Queued /new after its pending work.")
	first.finish <- runner.Result{SessionID: "first-session", Text: "first done"}
	h.sent(t, "Started a fresh conversation.")
	if lane := receive(t, h.r.retireCalls); lane != "p" {
		t.Fatalf("retired lane = %q, want p", lane)
	}
	if _, ok := h.b.Store.Data.Sessions["p"]; ok {
		t.Fatal("queued /new kept the saved session")
	}

	h.tg.updates <- []telegram.Update{update(4, "second")}
	second := receive(t, h.r.calls)
	if second.id != "" {
		t.Fatalf("second session = %q, want empty", second.id)
	}
	second.finish <- runner.Result{Text: "second done"}
	h.delivered(t, "second done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStatusShowsCompactionProgressAndClearsIt(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	if call.events.OnCompaction == nil {
		t.Fatal("runner has no compaction callback")
	}
	if err := call.events.OnCompaction(runner.CompactionProgress{
		Active:       true,
		Status:       "started",
		Trigger:      "threshold",
		BeforeTokens: 120000,
	}); err != nil {
		t.Fatal(err)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "p: working", "compacting context (~120k tokens before) for ")
	if strings.Contains(status, "threshold") {
		t.Fatalf("status leaked the compaction trigger:\n%s", status)
	}

	if err := call.events.OnCompaction(runner.CompactionProgress{
		Active:       false,
		Status:       "committed",
		Trigger:      "threshold",
		BeforeTokens: 120000,
		AfterTokens:  24000,
		DurationMS:   5000,
	}); err != nil {
		t.Fatal(err)
	}
	h.tg.updates <- []telegram.Update{update(3, "/status")}
	status = h.sentAll(t, "Current project: p", "p: working")
	if strings.Contains(status, "compacting context") {
		t.Fatalf("status kept compaction progress after it ended:\n%s", status)
	}

	if err := call.events.OnCompaction(runner.CompactionProgress{
		Active:       true,
		Status:       "started",
		Trigger:      "threshold",
		BeforeTokens: 90000,
	}); err != nil {
		t.Fatal(err)
	}
	call.finish <- runner.Result{Text: "done"}
	h.delivered(t, "done")
	h.waitIdle(t, "p")
	h.tg.updates <- []telegram.Update{update(200, "/status")}
	status = h.sentAll(t, "Current project: p", "p: ready")
	if strings.Contains(status, "compacting context") {
		t.Fatalf("status kept compaction progress after the result:\n%s", status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCompactionNoticesAndDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Logger = log.New(&logs, "", 0)
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{
		Text: "answer",
		Compactions: []runner.CompactionSummary{
			{
				Status:          "committed",
				Trigger:         "threshold",
				BeforeTokens:    120000,
				AfterTokens:     24000,
				DurationMS:      5000,
				SummaryTimeMS:   250,
				Basis:           "measured_usage",
				CachedTokens:    900,
				InputTokens:     1200,
				OutputTokens:    100,
				ReasoningTokens: 10,
				TotalTokens:     1300,
				Model:           "provider/model",
				ModelConfig:     "deepseek-flash-max",
				RetainedCount:   3,
				RetiredCount:    8,
			},
			{
				Status:       "committed",
				Trigger:      "overflow",
				BeforeTokens: 220000,
				AfterTokens:  30000,
				DurationMS:   1200,
			},
			{
				Status:       "failed",
				Trigger:      "threshold",
				FailureClass: "timeout",
				Reason:       "summary timed out",
			},
			{Status: "no_op", Trigger: "threshold"},
			{Status: "no_fit", Trigger: "threshold"},
		},
	}

	var notices []string
	for {
		message := receive(t, h.tg.delivered)
		for _, line := range strings.Split(message.Text, "\n") {
			if strings.HasPrefix(line, "Context compact") {
				notices = append(notices, line)
			}
		}
		if strings.Contains(message.Text, "answer") {
			break
		}
	}
	wantNotices := []string{
		"Context compacted: ~120k → ~24k tokens in 5s.",
		"Context compacted: ~220k → ~30k tokens in 1s.",
		"Context compaction failed; the task continued.",
	}
	if !slices.Equal(notices, wantNotices) {
		t.Fatalf("notices = %q, want %q", notices, wantNotices)
	}
	for _, forbidden := range []string{"threshold", "overflow", "measured_usage", "provider/model", "cached", "timed out", "no_op", "no_fit"} {
		for _, notice := range notices {
			if strings.Contains(notice, forbidden) {
				t.Fatalf("notice %q leaked %q", notice, forbidden)
			}
		}
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	logged := logs.String()
	for _, want := range []string{
		"compaction for project p:",
		"status=committed",
		"trigger=threshold",
		"before=120000",
		"after=24000",
		"retained=3",
		"retired=8",
		"basis=measured_usage",
		"failure_class=timeout",
		"cached_tokens=900",
		"input_tokens=1200",
		"output_tokens=100",
		"reasoning_tokens=10",
		"total_tokens=1300",
		"summary_ms=250",
		"model=provider/model",
		"model_config=deepseek-flash-max",
		`reason="summary timed out"`,
		"status=no_op",
		"status=no_fit",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("compaction log missing %q:\n%s", want, logged)
		}
	}
}

func TestImageFallbackNoticeAndDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{runner.ImageFallbackUnsupported, "The selected model does not accept image attachments; the photo was sent as a file reference."},
		{runner.ImageFallbackOneShot, "Inline image attachments are unavailable in one-shot mode; the photo was sent as a file reference."},
		{runner.ImageFallbackRejected, "Cake could not attach the photo directly; it was sent as a file reference instead."},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			var logs bytes.Buffer
			h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
				b.Logger = log.New(&logs, "", 0)
			})
			h.tg.updates <- []telegram.Update{update(1, "task")}
			call := receive(t, h.r.calls)
			call.finish <- runner.Result{
				Text:          "answer",
				ImageFallback: tc.reason,
			}
			var notices []string
			for {
				message := receive(t, h.tg.delivered)
				if strings.Contains(message.Text, "file reference") {
					notices = append(notices, message.Text)
				}
				if strings.Contains(message.Text, "answer") {
					break
				}
			}
			if !slices.Equal(notices, []string{tc.want}) {
				t.Fatalf("notices = %q, want %q", notices, tc.want)
			}
			h.stop(t)
			if h.err != nil {
				t.Fatal(h.err)
			}
			if want := "image attachment fallback for project p: reason=" + tc.reason; !strings.Contains(logs.String(), want) {
				t.Fatalf("log missing %q: %s", want, logs.String())
			}
		})
	}
}

func TestBridgeShutdownRetiresRuntime(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Runner.(*fakeRunner).shutdownDone = make(chan struct{})
	})
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	select {
	case <-h.r.shutdownDone:
	default:
		t.Fatal("bridge shutdown did not call runtime shutdown")
	}
}

func TestCanceledTaskSkipsCompactionNotice(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{
		Text:     "partial",
		Canceled: true,
		Compactions: []runner.CompactionSummary{
			{Status: "committed", BeforeTokens: 120000, AfterTokens: 24000, DurationMS: 5000},
			{Status: "failed"},
		},
	}
	for {
		message := receive(t, h.tg.delivered)
		if strings.Contains(message.Text, "Context compact") {
			t.Fatalf("canceled task sent a compaction notice:\n%s", message.Text)
		}
		if strings.Contains(message.Text, "partial") {
			break
		}
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

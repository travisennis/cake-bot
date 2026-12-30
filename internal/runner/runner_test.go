package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fake(t *testing.T, body string) Runner {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return Runner{Binary: path}
}
func TestRun(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "must-not-inherit")
	t.Setenv("CAKE_INTERACTION_CHANNEL", "terminal")
	r := fake(t, `test "$#" = 5 || exit 10
 test "$1 $2 $3 $4 $5" = '--output-format stream-json --resume prior -' || exit 11
 test -z "$TELEGRAM_BOT_TOKEN" || exit 12
 test "$CAKE_INTERACTION_CHANNEL" = telegram || exit 14
 test "$(cat)" = 'hello' || exit 13
 printf '%s\n' '{"type":"task_start","session_id":"current"}' '{"type":"reasoning","text":"secret"}' '{"type":"tool_result","result":"tool secret"}' '{"type":"message_delta","task_id":"current","delta":"partial","id":"msg-partial","timestamp":"2026-12-06T00:00:00Z"}' '{"type":"message_aborted","task_id":"current","id":"msg-partial","timestamp":"2026-12-06T00:00:01Z"}' '{"type":"message","role":"user","content":"ignore user"}' '{"type":"message","role":"assistant","content":"step one"}' '{"type":"message","role":"assistant","content":"   "}' '{"type":"message","role":"assistant","content":"final answer"}' '{"type":"task_complete","session_id":"current","subtype":"success","is_error":false,"result":"final answer"}'
`)
	var session string
	var messages []string
	result := r.Run(context.Background(), t.TempDir(), "prior", "hello", func(s string) error { session = s; return nil }, func(text string) error {
		messages = append(messages, text)
		return nil
	}, nil)
	if result.Err != nil || session != "current" || result.SessionID != "current" || result.Text != "final answer" {
		t.Fatalf("result=%+v session=%s", result, session)
	}
	if want := []string{"step one", "final answer"}; !reflect.DeepEqual(messages, want) {
		t.Fatalf("messages=%q want %q", messages, want)
	}
}
func TestRunCapturesNativeCompactionWithoutDeliveringSummary(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"current"}' \
 '{"type":"compaction_start","task_id":"current","checkpoint_id":"cp-1","trigger":"threshold","estimated_before_tokens":90000}' \
 '{"type":"compaction","task_id":"current","checkpoint_id":"cp-1","retained":[{"type":"message"},{"type":"message"}],"summary":"compacted context"}' \
 '{"type":"message","role":"assistant","content":"after compaction"}' \
 '{"type":"task_complete","session_id":"current","subtype":"success","result":"after compaction"}'`)
	var messages []string
	var progress []CompactionProgress
	got := r.RunEvents(context.Background(), Request{Dir: t.TempDir(), Prompt: "hello"}, Events{
		OnAssistant: func(text string) error {
			messages = append(messages, text)
			return nil
		},
		OnCompaction: func(p CompactionProgress) error {
			progress = append(progress, p)
			return nil
		},
	})
	if got.Err != nil || got.Text != "after compaction" {
		t.Fatalf("result = %+v", got)
	}
	if want := []string{"after compaction"}; !reflect.DeepEqual(messages, want) {
		t.Fatalf("messages = %q, want %q", messages, want)
	}
	if len(got.Compactions) != 1 || got.Compactions[0].Status != "interrupted" || got.Compactions[0].BeforeTokens != 90000 || got.Compactions[0].Trigger != "threshold" || got.Compactions[0].RetainedCount != 2 {
		t.Fatalf("compactions = %+v", got.Compactions)
	}
	if len(progress) != 2 || !progress[0].Active || progress[1].Active || progress[1].Status != "interrupted" {
		t.Fatalf("progress = %+v", progress)
	}
	for _, text := range messages {
		if strings.Contains(text, "compacted context") {
			t.Fatal("compaction summary leaked into assistant messages")
		}
	}
}

func TestRunReportsImageFallbackForOneShot(t *testing.T) {
	r := fake(t, `test "$#" = 3 || exit 10
 test "$1 $2 $3" = '--output-format stream-json -' || exit 11
 test "$(cat)" = 'hello' || exit 12
 printf '%s\n' '{"type":"task_complete","session_id":"current","subtype":"success","result":"done"}'
`)
	got := r.RunEvents(context.Background(), Request{Dir: t.TempDir(), Prompt: "hello", Images: []string{"/state/attachments/photo.jpg"}}, Events{})
	if got.Err != nil || got.Text != "done" {
		t.Fatalf("result = %+v", got)
	}
	if got.ImageFallback != ImageFallbackOneShot {
		t.Fatalf("image fallback = %q, want %q", got.ImageFallback, ImageFallbackOneShot)
	}
}

func TestRunPassesAttachmentReadDirectory(t *testing.T) {
	r := fake(t, `test "$#" = 5 || exit 10
 test "$1 $2 $3 $4 $5" = '--output-format stream-json --add-dir /state/attachments -' || exit 11
 printf '%s\n' '{"type":"task_complete","session_id":"current","subtype":"success","result":"done"}'
`)
	r.AddDirs = []string{"/state/attachments"}
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, nil)
	if got.Err != nil || got.Text != "done" {
		t.Fatalf("result = %+v", got)
	}
}

func TestRunReportsFunctionCallNamesWithoutArguments(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"tools"}' \
 '{"type":"function_call","id":"fc-1","call_id":"call-1","name":"Bash","arguments":"{\"command\":\"cat secret\"}"}' \
 '{"type":"function_call_output","call_id":"call-1","output":"secret output"}' \
 '{"type":"task_complete","session_id":"tools","subtype":"success","result":"done"}'`)
	var tools []string
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, func(name string) error {
		tools = append(tools, name)
		return nil
	})
	if got.Err != nil || !reflect.DeepEqual(tools, []string{"Bash"}) {
		t.Fatalf("got %+v tools=%q", got, tools)
	}
}

func TestRunCapturesTelemetry(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"telemetry","model":"provider/model","model_config":"deepseek-flash-max"}' \
 '{"type":"message","role":"assistant","content":"done"}' \
 '{"type":"task_complete","session_id":"telemetry","subtype":"success","result":"done","duration_ms":134000,"turn_count":12,"tool_call_count":34,"usage":{"input_tokens":18200,"input_tokens_details":{"cached_tokens":1000},"output_tokens":1100,"output_tokens_details":{"reasoning_tokens":300},"total_tokens":19300},"permission_denials":["sandbox: write /tmp/x","hook: deny"]}'`)
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, nil)
	if got.Err != nil {
		t.Fatal(got.Err)
	}
	if got.Model != "provider/model" || got.ModelConfig != "deepseek-flash-max" {
		t.Fatalf("model = %q / %q", got.Model, got.ModelConfig)
	}
	if got.DurationMS != 134000 || got.TurnCount != 12 || got.ToolCallCount != 34 {
		t.Fatalf("counts = %+v", got)
	}
	wantUsage := Usage{InputTokens: 18200, CachedInputTokens: 1000, OutputTokens: 1100, ReasoningTokens: 300, TotalTokens: 19300}
	if !reflect.DeepEqual(got.Usage, wantUsage) {
		t.Fatalf("usage = %+v, want %+v", got.Usage, wantUsage)
	}
	if want := []string{"sandbox: write /tmp/x", "hook: deny"}; !reflect.DeepEqual(got.PermissionDenials, want) {
		t.Fatalf("denials = %q, want %q", got.PermissionDenials, want)
	}
}

func TestRunWithoutTelemetryLeavesZeroValues(t *testing.T) {
	r := fake(t, `printf '%s\n' '{"type":"task_start","session_id":"plain"}' '{"type":"task_complete","session_id":"plain","subtype":"success","result":"ok"}'`)
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, nil)
	if got.Err != nil || got.DurationMS != 0 || got.TurnCount != 0 || got.ToolCallCount != 0 || got.Usage != (Usage{}) || len(got.PermissionDenials) != 0 {
		t.Fatalf("got %+v, want zero telemetry", got)
	}
}

func TestRunUsesProvidedEnvironment(t *testing.T) {
	r := fake(t, `test "$CUSTOM_ENV" = from-env || exit 12
 test -z "$TELEGRAM_BOT_TOKEN" || exit 13
 test "$CAKE_INTERACTION_CHANNEL" = telegram || exit 14
 printf '%s\n' '{"type":"task_start","session_id":"env"}' '{"type":"task_complete","session_id":"env","subtype":"success","result":"ok"}'
`)
	r.Env = []string{"CUSTOM_ENV=from-env", "TELEGRAM_BOT_TOKEN=secret", "CAKE_INTERACTION_CHANNEL=terminal"}
	got := r.Run(context.Background(), t.TempDir(), "", "", nil, nil, nil)
	if got.Err != nil || got.SessionID != "env" {
		t.Fatalf("got %+v", got)
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"missing", `printf '%s\n' '{"type":"task_start","session_id":"s"}'`, "without task_complete"},
		{"malformed", `echo broken`, "invalid cake stream"},
		{"assistant array", `printf '%s\n' '{"type":"message","role":"assistant","content":[]}'`, "invalid cake assistant content"},
		{"exit", `printf '%s\n' '{"type":"task_complete","subtype":"success","result":"ok"}'; exit 2`, "cake exited"},
		{"task", `printf '%s\n' '{"type":"task_complete","subtype":"error","is_error":true,"error":"provider failed"}'`, "provider failed"},
		{"large", `head -c 67108865 /dev/zero | tr '\000' x`, "event exceeds 64 MiB limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fake(t, tc.body).Run(context.Background(), t.TempDir(), "", "", nil, nil, nil)
			if got.Err == nil || !strings.Contains(got.Err.Error(), tc.want) {
				t.Fatalf("got %+v; want %s", got, tc.want)
			}
		})
	}
}

func TestContextMismatchClassification(t *testing.T) {
	const detail = contextMismatchStderr + "s changed since it was created"
	for _, tc := range []struct {
		name   string
		result Result
		want   bool
	}{
		{"mismatch", Result{ExitCode: 3, Stderr: detail}, true},
		{"strict drift warning", Result{ExitCode: 3, Stderr: detail + "\nUse --strict-context-drift to allow warnings."}, false},
		{"other input error", Result{ExitCode: 3, Stderr: "Session context mismatch is not present"}, false},
		{"other exit code", Result{ExitCode: 1, Stderr: detail}, false},
		{"canceled", Result{ExitCode: 3, Stderr: detail, Canceled: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.result.ContextMismatch(); got != tc.want {
				t.Fatalf("ContextMismatch() = %v, want %v for %+v", got, tc.want, tc.result)
			}
		})
	}
}

func TestRunContextMismatchCapturesOutcome(t *testing.T) {
	r := fake(t, `printf '%s\n' 'Session context mismatch: context for session prior changed since it was created:' >&2
 exit 3
`)
	got := r.Run(context.Background(), t.TempDir(), "prior", "hello", nil, nil, nil)
	if got.SessionID != "prior" || got.ExitCode != 3 || got.Canceled {
		t.Fatalf("got %+v; want rejected prior session with exit 3", got)
	}
	if got.Err == nil || !strings.Contains(got.Stderr, contextMismatchStderr) {
		t.Fatalf("got %+v; want stderr diagnostic", got)
	}
	if !got.ContextMismatch() {
		t.Fatalf("ContextMismatch() = false for %+v", got)
	}
}

func TestRunIgnoresStructuredReasoningContent(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"structured"}' \
 '{"type":"reasoning","content":[{"type":"reasoning_text","text":"private reasoning"}],"summary":[{"type":"summary_text","text":"private summary"}]}' \
 '{"type":"message","role":"user","content":[{"type":"text","text":"ignore user"}]}' \
 '{"type":"message","role":"assistant","content":"visible answer"}' \
 '{"type":"task_complete","session_id":"structured","subtype":"success","result":"visible answer"}'`)
	var messages []string
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, func(text string) error {
		messages = append(messages, text)
		return nil
	}, nil)
	if got.Err != nil || got.SessionID != "structured" || got.Text != "visible answer" {
		t.Fatalf("got %+v", got)
	}
	if want := []string{"visible answer"}; !reflect.DeepEqual(messages, want) {
		t.Fatalf("messages=%q want %q", messages, want)
	}
}
func TestCallbackFailureCancels(t *testing.T) {
	sentinel := errors.New("storage unavailable")
	r := fake(t, `printf '%s\n' '{"type":"task_start","session_id":"s"}'; sleep 30`)
	start := time.Now()
	got := r.Run(context.Background(), t.TempDir(), "", "", func(string) error { return sentinel }, nil, nil)
	if !errors.Is(got.Err, sentinel) || time.Since(start) > 4*time.Second {
		t.Fatalf("got %+v after %s", got, time.Since(start))
	}
}
func TestToolCallbackFailureCancels(t *testing.T) {
	sentinel := errors.New("progress unavailable")
	r := fake(t, `printf '%s\n' '{"type":"task_start","session_id":"s"}' '{"type":"function_call","name":"Read","arguments":"{}"}'; sleep 30`)
	start := time.Now()
	got := r.Run(context.Background(), t.TempDir(), "", "", nil, nil, func(string) error { return sentinel })
	if !errors.Is(got.Err, sentinel) || time.Since(start) > 4*time.Second {
		t.Fatalf("got %+v after %s", got, time.Since(start))
	}
}

func TestAssistantCallbackFailureCancels(t *testing.T) {
	sentinel := errors.New("state unavailable")
	r := fake(t, `printf '%s\n' '{"type":"message","role":"assistant","content":"partial"}'; sleep 30`)
	start := time.Now()
	got := r.Run(context.Background(), t.TempDir(), "", "", nil, func(string) error { return sentinel }, nil)
	if !errors.Is(got.Err, sentinel) || time.Since(start) > 4*time.Second {
		t.Fatalf("got %+v after %s", got, time.Since(start))
	}
}
func TestCancellationKillsIgnoringProcess(t *testing.T) {
	r := fake(t, `trap '' TERM; printf '%s\n' '{"type":"task_start","session_id":"s"}'; while :; do sleep 30; done`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	got := r.Run(ctx, t.TempDir(), "", "", func(string) error { cancel(); return nil }, nil, nil)
	if !errors.Is(got.Err, context.Canceled) || !got.Canceled || time.Since(start) > 4*time.Second {
		t.Fatalf("got %+v after %s", got, time.Since(start))
	}
}
func TestBoundsStderr(t *testing.T) {
	got := fake(t, `head -c 100000 /dev/zero | tr '\000' x; head -c 100000 /dev/zero | tr '\000' e >&2`).Run(context.Background(), t.TempDir(), "", "", nil, nil, nil)
	if got.Err == nil || len(got.Err.Error()) > maxStderr+1024 {
		t.Fatalf("unbounded error")
	}
}

func TestNewRunSetsTelegramChannel(t *testing.T) {
	t.Setenv("CAKE_INTERACTION_CHANNEL", "")
	r := fake(t, `test "$#" = 3 || exit 10
 test "$CAKE_INTERACTION_CHANNEL" = telegram || exit 14
 printf '%s\n' '{"type":"task_start","session_id":"new"}' '{"type":"task_complete","session_id":"new","subtype":"success","result":"ok"}'
 `)
	result := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, nil)
	if result.Err != nil {
		t.Fatal(result.Err)
	}
}

// A tool result may contain image data that the bridge must consume without
// forwarding it or losing the final answer that follows it.
func TestRunLargeToolEvent(t *testing.T) {
	r := fake(t, `printf '%s\n' '{"type":"task_start","session_id":"large"}'
 printf '%s' '{"type":"tool_result","result":"'
 head -c 5000000 /dev/zero | tr '\000' x
 printf '%s\n' '"}' '{"type":"task_complete","session_id":"large","subtype":"success","result":"final answer"}'
 `)
	got := r.Run(context.Background(), t.TempDir(), "", "hello", nil, nil, nil)
	if got.Err != nil || got.SessionID != "large" || got.Text != "final answer" {
		t.Fatalf("got %+v", got)
	}
}

func TestRunPrefersCompactionElapsedMSWithoutStart(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"current"}' \
 '{"type":"compaction_end","task_id":"current","checkpoint_id":"cp-skip","trigger":"threshold","status":"no_op","elapsed_ms":42,"reason":"nothing to retire"}' \
 '{"type":"task_complete","session_id":"current","subtype":"success","result":"done"}'`)
	got := r.RunEvents(context.Background(), Request{Dir: t.TempDir(), Prompt: "hello"}, Events{})
	if got.Err != nil || got.Text != "done" {
		t.Fatalf("result = %+v", got)
	}
	if len(got.Compactions) != 1 || got.Compactions[0].Status != "no_op" || got.Compactions[0].DurationMS != 42 {
		t.Fatalf("compactions = %+v", got.Compactions)
	}
}

func TestRunFormatsEmptyTaskFailureDetail(t *testing.T) {
	r := fake(t, `printf '%s\n' \
 '{"type":"task_start","session_id":"current"}' \
 '{"type":"task_complete","session_id":"current","subtype":"interrupted","is_error":true,"result":""}'`)
	got := r.RunEvents(context.Background(), Request{Dir: t.TempDir(), Prompt: "hello"}, Events{})
	if got.Err == nil || got.Err.Error() != "cake task failed (interrupted)" {
		t.Fatalf("error = %v", got.Err)
	}
}

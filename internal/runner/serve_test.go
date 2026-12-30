package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFakeCake(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRuntimeServeReusesOwnerAndCapturesCompactions(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "secret-token")
	script := writeFakeCake(t, `
case " $* " in
  *" serve --session new --stdio "*) ;;
  *) echo "unexpected args: $*" >&2; exit 11 ;;
esac
test -z "$TELEGRAM_BOT_TOKEN" || exit 12
test "$CAKE_INTERACTION_CHANNEL" = telegram || exit 13
printf 'start\n' >> "$PWD/starts"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"serve-session","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      n=$((n+1))
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"serve-session","task_id":"task-%s","prompt_id":"%s"}\n' "$n" "$id"
      if [ "$n" = "1" ]; then
        printf '{"type":"compaction_start","session_id":"serve-session","task_id":"task-%s","checkpoint_id":"cp-1","trigger":"threshold","estimated_before_tokens":120000,"context_window":200000}\n' "$n"
        sleep 0.02
        printf '{"type":"compaction","checkpoint_id":"cp-1","session_id":"serve-session","task_id":"task-%s","trigger":"threshold","summary":"SECRET COMPACTION SUMMARY","retained":[{"type":"message"},{"type":"message"},{"type":"message"}],"estimated_input":{"before_tokens":120000,"after_tokens":24000,"basis":"measured_usage"},"summary_usage":{"input_tokens":1200,"cached_tokens":900,"output_tokens":100,"reasoning_tokens":10,"total_tokens":1300},"summary_time_ms":250,"model":{"model":"provider/model","model_config":"deepseek-flash-max"}}\n' "$n"
        printf '{"type":"compaction_end","session_id":"serve-session","task_id":"task-%s","checkpoint_id":"cp-1","trigger":"threshold","status":"committed","estimated_before_tokens":120000,"estimated_after_tokens":24000,"basis":"measured_usage","retired_count":8,"elapsed_ms":777}\n' "$n"
      fi
      printf '{"type":"message","role":"assistant","content":"reply %s"}\n' "$n"
      printf '{"type":"task_complete","session_id":"serve-session","task_id":"task-%s","subtype":"success","is_error":false,"result":"final %s","duration_ms":1200,"turn_count":1,"tool_call_count":0,"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}\n' "$n" "$n"
      printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      ;;
    *'"type":"shutdown"'*)
      printf 'shutdown\n' >> "$PWD/starts"
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	var ready []Owner
	var assistants []string
	var progress []CompactionProgress
	events := Events{
		OnReady: func(owner Owner) error {
			ready = append(ready, owner)
			return nil
		},
		OnAssistant: func(text string) error {
			assistants = append(assistants, text)
			return nil
		},
		OnCompaction: func(p CompactionProgress) error {
			progress = append(progress, p)
			return nil
		},
	}
	req := Request{Lane: "p", Dir: dir, Prompt: "hello"}
	first := rt.Run(context.Background(), req, events)
	if first.Err != nil || first.SessionID != "serve-session" || first.Text != "final 1" {
		t.Fatalf("first = %+v", first)
	}
	if len(ready) != 1 || ready[0].SessionID != "serve-session" || ready[0].Protocol != "cake-serve" || ready[0].Version != 1 || ready[0].Resumed || !ready[0].HasFeature("prompt_cancelled") {
		t.Fatalf("ready = %+v", ready)
	}
	if want := []string{"reply 1"}; !equalStrings(assistants, want) {
		t.Fatalf("assistants = %q, want %q", assistants, want)
	}
	if len(first.Compactions) != 1 {
		t.Fatalf("compactions = %+v", first.Compactions)
	}
	comp := first.Compactions[0]
	if comp.Status != "committed" || comp.Trigger != "threshold" || comp.BeforeTokens != 120000 || comp.AfterTokens != 24000 || comp.RetainedCount != 3 || comp.RetiredCount != 8 || comp.Basis != "measured_usage" || comp.CachedTokens != 900 || comp.SummaryTimeMS != 250 || comp.Model != "provider/model" || comp.ModelConfig != "deepseek-flash-max" || comp.DurationMS != 777 {
		t.Fatalf("compaction = %+v", comp)
	}
	if len(progress) != 2 || !progress[0].Active || progress[0].BeforeTokens != 120000 || progress[1].Active || progress[1].Status != "committed" || progress[1].AfterTokens != 24000 || progress[1].DurationMS != 777 {
		t.Fatalf("progress = %+v", progress)
	}
	if strings.Contains(strings.Join(assistants, ""), "SECRET COMPACTION SUMMARY") {
		t.Fatal("compaction summary leaked into assistant messages")
	}

	req.SessionID = "serve-session"
	req.Prompt = "again"
	second := rt.Run(context.Background(), req, events)
	if second.Err != nil || second.SessionID != "serve-session" || second.Text != "final 2" {
		t.Fatalf("second = %+v", second)
	}
	if len(second.Compactions) != 0 || len(ready) != 1 {
		t.Fatalf("second compactions/ready = %+v / %+v", second.Compactions, ready)
	}
	if want := []string{"reply 1", "reply 2"}; !equalStrings(assistants, want) {
		t.Fatalf("assistants = %q, want %q", assistants, want)
	}
	starts, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(starts)), "start"); got != 1 {
		t.Fatalf("owner started %d times:\n%s", got, starts)
	}
}

func TestRuntimeServeInterruptsWithoutKillingOwner(t *testing.T) {
	script := writeFakeCake(t, `
printf 'start\n' >> "$PWD/starts"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-int","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      n=$((n+1))
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"sess-int","task_id":"task-%s","prompt_id":"%s"}\n' "$n" "$id"
      if [ "$n" = "1" ]; then
        printf '{"type":"compaction_start","session_id":"sess-int","task_id":"task-%s","checkpoint_id":"cp-stop","trigger":"threshold","estimated_before_tokens":90000}\n' "$n"
        printf '{"type":"message","role":"assistant","content":"working"}\n'
        IFS= read -r next
        case "$next" in
          *'"type":"interrupt"'*)
            printf '{"type":"task_complete","session_id":"sess-int","task_id":"task-%s","subtype":"interrupted","is_error":true,"error":"interrupted","result":"","duration_ms":500,"turn_count":0,"tool_call_count":0}\n' "$n"
            printf '{"type":"idle","last_task_id":"task-%s","outcome":"interrupted"}\n' "$n"
            ;;
        esac
      else
        printf '{"type":"message","role":"assistant","content":"after stop"}\n'
        printf '{"type":"task_complete","session_id":"sess-int","task_id":"task-%s","subtype":"success","is_error":false,"result":"after stop","duration_ms":100,"turn_count":1,"tool_call_count":0}\n' "$n"
        printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      fi
      ;;
    *'"type":"shutdown"'*)
      printf 'shutdown\n' >> "$PWD/starts"
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var progress []CompactionProgress
	events := Events{
		OnAssistant: func(text string) error {
			if text == "working" {
				cancel()
			}
			return nil
		},
		OnCompaction: func(p CompactionProgress) error {
			progress = append(progress, p)
			return nil
		},
	}
	req := Request{Lane: "p", Dir: dir, Prompt: "long"}
	first := rt.Run(ctx, req, events)
	if !first.Canceled || !errors.Is(first.Err, context.Canceled) {
		t.Fatalf("canceled result = %+v", first)
	}
	if len(progress) < 2 || !progress[0].Active || progress[len(progress)-1].Active || progress[len(progress)-1].Status != "interrupted" {
		t.Fatalf("progress = %+v", progress)
	}
	req.SessionID = "sess-int"
	req.Prompt = "after"
	second := rt.Run(context.Background(), req, events)
	if second.Err != nil || second.Canceled || second.Text != "after stop" {
		t.Fatalf("second = %+v", second)
	}
	starts, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(starts)), "start"); got != 1 {
		t.Fatalf("owner restarted after interrupt (%d starts):\n%s", got, starts)
	}
}

func TestRuntimeServeRetiresOwnerBeforeSessionReuse(t *testing.T) {
	script := writeFakeCake(t, `
sess=""
args="$*"
while [ $# -gt 0 ]; do
  case "$1" in
    --session) shift; sess="$1" ;;
  esac
  shift
done
if [ "$sess" = "new" ]; then sid="sess-new"; resumed=false; else sid="$sess"; resumed=true; fi
printf 'start %s\n' "$sid" >> "$PWD/log"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"%s","resumed":%s,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$sid" "$resumed" "$PWD"
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      n=$((n+1))
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"%s","task_id":"task-%s","prompt_id":"%s"}\n' "$sid" "$n" "$id"
      printf '{"type":"message","role":"assistant","content":"session %s"}\n' "$sid"
      printf '{"type":"task_complete","session_id":"%s","task_id":"task-%s","subtype":"success","is_error":false,"result":"session %s"}\n' "$sid" "$n" "$sid"
      printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      ;;
    *'"type":"shutdown"'*)
      printf 'shutdown %s\n' "$sid" >> "$PWD/log"
      sleep 0.05
      printf 'exit %s\n' "$sid" >> "$PWD/log"
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	req := Request{Lane: "p", Dir: dir, Prompt: "first"}
	first := rt.Run(context.Background(), req, Events{})
	if first.Err != nil || first.SessionID != "sess-new" {
		t.Fatalf("first = %+v", first)
	}
	req.SessionID = "other-session"
	req.Prompt = "second"
	second := rt.Run(context.Background(), req, Events{})
	if second.Err != nil || second.SessionID != "other-session" || second.Text != "session other-session" {
		t.Fatalf("second = %+v", second)
	}
	logData, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
	want := []string{"start sess-new", "shutdown sess-new", "exit sess-new", "start other-session"}
	if len(lines) < len(want) || !equalStrings(lines[:len(want)], want) {
		t.Fatalf("log = %q, want prefix %q", lines, want)
	}
	if err := rt.Retire(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	logData, err = os.ReadFile(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "exit other-session") {
		t.Fatalf("retire returned before exit:\n%s", logData)
	}
}

func TestRuntimeServeBoundsResidentOwnersAndExpiresIdle(t *testing.T) {
	script := writeFakeCake(t, `
sid="sess"
resumed=true
while [ $# -gt 0 ]; do
  case "$1" in
    --session) shift; if [ "$1" = "new" ]; then sid="sess-new"; resumed=false; else sid="$1"; fi ;;
  esac
  shift
done
printf 'start\n' >> "$PWD/log"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"%s","resumed":%s,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$sid" "$resumed" "$PWD"
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"%s","task_id":"task-1","prompt_id":"%s"}\n' "$sid" "$id"
      printf '{"type":"message","role":"assistant","content":"ok"}\n'
      printf '{"type":"task_complete","session_id":"%s","task_id":"task-1","subtype":"success","is_error":false,"result":"ok"}\n' "$sid"
      printf '{"type":"idle","last_task_id":"task-1","outcome":"success"}\n'
      ;;
    *'"type":"shutdown"'*)
      printf 'shutdown\n' >> "$PWD/log"
      exit 0
      ;;
  esac
done
`)
	t.Run("bound", func(t *testing.T) {
		rt := NewRuntime(script, nil, nil)
		rt.MaxResident = 1
		defer rt.Shutdown(context.Background())
		dirA, dirB := t.TempDir(), t.TempDir()
		if got := rt.Run(context.Background(), Request{Lane: "a", Dir: dirA, Prompt: "a"}, Events{}); got.Err != nil {
			t.Fatal(got.Err)
		}
		if got := rt.Run(context.Background(), Request{Lane: "b", Dir: dirB, Prompt: "b"}, Events{}); got.Err != nil {
			t.Fatal(got.Err)
		}
		logA, err := os.ReadFile(filepath.Join(dirA, "log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logA), "shutdown") {
			t.Fatalf("lane a was not retired before lane b:\n%s", logA)
		}
		logB, err := os.ReadFile(filepath.Join(dirB, "log"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(strings.TrimSpace(string(logB)), "start"); got != 1 {
			t.Fatalf("lane b starts = %d", got)
		}
	})
	t.Run("idle", func(t *testing.T) {
		rt := NewRuntime(script, nil, nil)
		rt.IdleTimeout = 25 * time.Millisecond
		defer rt.Shutdown(context.Background())
		dir := t.TempDir()
		if got := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "task"}, Events{}); got.Err != nil {
			t.Fatal(got.Err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			data, err := os.ReadFile(filepath.Join(dir, "log"))
			if err == nil && strings.Contains(string(data), "shutdown") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("idle owner did not retire: %q, err=%v", data, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func TestRuntimeServeWaitersWakeOnSlotChanges(t *testing.T) {
	script := writeFakeCake(t, `
printf 'start\n' >> "$PWD/log"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-wait","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf 'prompt\n' >> "$PWD/log"
      if [ -f "$PWD/block" ] && [ ! -f "$PWD/release" ]; then
        while [ ! -f "$PWD/release" ]; do sleep 0.01; done
      fi
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"sess-wait","task_id":"task-1","prompt_id":"%s"}\n' "$id"
      printf '{"type":"message","role":"assistant","content":"ok"}\n'
      printf '{"type":"task_complete","session_id":"sess-wait","task_id":"task-1","subtype":"success","is_error":false,"result":"ok"}\n'
      printf '{"type":"idle","last_task_id":"task-1","outcome":"success"}\n'
      ;;
    *'"type":"shutdown"'*)
      printf 'shutdown\n' >> "$PWD/log"
      exit 0
      ;;
  esac
done
`)

	type laneResult struct {
		lane string
		res  Result
	}
	startBlocked := func(t *testing.T, rt *Runtime, dir string) <-chan laneResult {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "block"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		results := make(chan laneResult, 1)
		go func() {
			results <- laneResult{"a", rt.Run(context.Background(), Request{Lane: "a", Dir: dir, Prompt: "a"}, Events{})}
		}()
		waitForFileText(t, filepath.Join(dir, "log"), "prompt", 2*time.Second)
		return results
	}
	waitResult := func(t *testing.T, ch <-chan laneResult, timeout time.Duration) laneResult {
		t.Helper()
		select {
		case got := <-ch:
			return got
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for lane result")
			return laneResult{}
		}
	}

	t.Run("slot release", func(t *testing.T) {
		rt := NewRuntime(script, nil, nil)
		rt.MaxResident = 1
		dirA, dirB := t.TempDir(), t.TempDir()
		defer func() {
			_ = os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600)
			if err := rt.Shutdown(context.Background()); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		}()
		aResults := startBlocked(t, rt, dirA)
		bResults := make(chan laneResult, 1)
		go func() {
			bResults <- laneResult{"b", rt.Run(context.Background(), Request{Lane: "b", Dir: dirB, Prompt: "b"}, Events{})}
		}()
		time.Sleep(100 * time.Millisecond)
		select {
		case got := <-bResults:
			t.Fatalf("lane %s finished before the slot was freed: %+v", got.lane, got.res)
		default:
		}
		if err := os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, ch := range []<-chan laneResult{aResults, bResults} {
			got := waitResult(t, ch, 3*time.Second)
			if got.res.Err != nil {
				t.Fatalf("lane %s result = %+v", got.lane, got.res)
			}
		}
		logA, err := os.ReadFile(filepath.Join(dirA, "log"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logA), "shutdown") {
			t.Fatalf("lane a was not retired: %q", logA)
		}
		logB, err := os.ReadFile(filepath.Join(dirB, "log"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(strings.TrimSpace(string(logB)), "start"); got != 1 {
			t.Fatalf("lane b starts = %d", got)
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		rt := NewRuntime(script, nil, nil)
		rt.MaxResident = 1
		dirA, dirB := t.TempDir(), t.TempDir()
		defer func() {
			_ = os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600)
			if err := rt.Shutdown(context.Background()); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		}()
		aResults := startBlocked(t, rt, dirA)
		ctx, cancel := context.WithCancel(context.Background())
		bResults := make(chan laneResult, 1)
		go func() {
			bResults <- laneResult{"b", rt.Run(ctx, Request{Lane: "b", Dir: dirB, Prompt: "b"}, Events{})}
		}()
		time.Sleep(100 * time.Millisecond)
		cancel()
		got := waitResult(t, bResults, 2*time.Second)
		if !got.res.Canceled || !errors.Is(got.res.Err, context.Canceled) {
			t.Fatalf("canceled result = %+v", got.res)
		}
		if data, err := os.ReadFile(filepath.Join(dirB, "log")); err == nil && strings.Contains(string(data), "start") {
			t.Fatalf("canceled lane started an owner: %q", data)
		}
		if err := os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := waitResult(t, aResults, 3*time.Second); got.res.Err != nil {
			t.Fatalf("lane a result = %+v", got.res)
		}
	})

	t.Run("shutdown", func(t *testing.T) {
		rt := NewRuntime(script, nil, nil)
		rt.MaxResident = 1
		dirA, dirB := t.TempDir(), t.TempDir()
		defer func() {
			_ = os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600)
			_ = rt.Shutdown(context.Background())
		}()
		aResults := startBlocked(t, rt, dirA)
		bResults := make(chan laneResult, 1)
		go func() {
			bResults <- laneResult{"b", rt.Run(context.Background(), Request{Lane: "b", Dir: dirB, Prompt: "b"}, Events{})}
		}()
		time.Sleep(100 * time.Millisecond)
		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- rt.Shutdown(context.Background()) }()
		got := waitResult(t, bResults, 2*time.Second)
		if got.res.Err == nil || !strings.Contains(got.res.Err.Error(), "runner is closed") {
			t.Fatalf("waiting lane result = %+v, want runner closed", got.res)
		}
		if err := os.WriteFile(filepath.Join(dirA, "release"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := waitResult(t, aResults, 3*time.Second); got.res.Err != nil {
			t.Fatalf("lane a result = %+v", got.res)
		}
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("shutdown did not finish")
		}
	})
}

func waitForFileText(t *testing.T, path, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not contain %q: %q, err=%v", path, want, data, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRuntimeFallsBackToOneShotWhenServeIsUnavailable(t *testing.T) {
	script := writeFakeCake(t, `
if [ "$1" = "serve" ]; then
  printf 'serve\n' >> "$PWD/invocations"
  echo "error: unrecognized subcommand 'serve'" >&2
  exit 3
fi
printf 'oneshot\n' >> "$PWD/invocations"
printf '%s\n' '{"type":"task_start","session_id":"one-shot","model":"provider/model"}' '{"type":"message","role":"assistant","content":"fallback answer"}' '{"type":"task_complete","session_id":"one-shot","subtype":"success","is_error":false,"result":"fallback answer"}'
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer rt.Shutdown(context.Background())
	var sessions []string
	events := Events{OnSession: func(id string) error {
		sessions = append(sessions, id)
		return nil
	}}
	req := Request{Lane: "p", Dir: dir, Prompt: "hello"}
	first := rt.Run(context.Background(), req, events)
	if first.Err != nil || first.SessionID != "one-shot" || first.Text != "fallback answer" {
		t.Fatalf("first = %+v", first)
	}
	req.SessionID = "one-shot"
	second := rt.Run(context.Background(), req, events)
	if second.Err != nil || second.Text != "fallback answer" {
		t.Fatalf("second = %+v", second)
	}
	data, err := os.ReadFile(filepath.Join(dir, "invocations"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"serve", "oneshot", "oneshot"}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if !equalStrings(lines, want) {
		t.Fatalf("invocations = %q, want %q", lines, want)
	}
	if !equalStrings(sessions, []string{"one-shot", "one-shot"}) {
		t.Fatalf("sessions = %q", sessions)
	}
}

func TestRuntimeRejectsInvalidReady(t *testing.T) {
	dir := t.TempDir()
	base := func(reqSession string) map[string]any {
		session := "sess"
		resumed := false
		if reqSession != "" {
			session = reqSession
			resumed = true
		}
		return map[string]any{
			"type":       "ready",
			"protocol":   "cake-serve",
			"version":    1,
			"session_id": session,
			"resumed":    resumed,
			"cwd":        dir,
			"features":   []any{"prompt_queue", "keep_queue", "prompt_cancelled"},
		}
	}
	cases := []struct {
		name       string
		reqSession string
		mutate     func(map[string]any)
		want       string
	}{
		{"protocol", "saved", func(m map[string]any) { m["protocol"] = "other" }, "protocol"},
		{"version", "saved", func(m map[string]any) { m["version"] = 2 }, "version"},
		{"cwd", "saved", func(m map[string]any) { m["cwd"] = "/tmp/not-the-project" }, "cwd"},
		{"features", "saved", func(m map[string]any) { delete(m, "features") }, "features"},
		{"missing session", "saved", func(m map[string]any) { m["session_id"] = "" }, "session_id"},
		{"resume mismatch", "saved", func(m map[string]any) { m["session_id"] = "other" }, "resumed session"},
		{"fresh resumed", "", func(m map[string]any) { m["resumed"] = true }, "fresh conversation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready := base(tc.reqSession)
			tc.mutate(ready)
			data, err := json.Marshal(ready)
			if err != nil {
				t.Fatal(err)
			}
			script := writeFakeCake(t, `
printf '%s\n' '`+string(data)+`'
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*) printf 'prompt\n' >> "$PWD/prompts" ;;
  esac
done
`)
			rt := NewRuntime(script, nil, nil)
			res := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, SessionID: tc.reqSession, Prompt: "hello"}, Events{})
			if res.Err == nil || !strings.Contains(res.Err.Error(), tc.want) {
				t.Fatalf("result = %+v, want error containing %q", res, tc.want)
			}
			if err := rt.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "prompts")); err == nil && len(data) > 0 {
				t.Fatalf("prompt was sent after invalid ready: %q", data)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRuntimeServePromptRejectionKeepsOwnerUsable(t *testing.T) {
	script := writeFakeCake(t, `
printf 'start\n' >> "$PWD/starts"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-rej","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '%s\n' "$id" >> "$PWD/prompt-ids"
      n=$((n+1))
      if [ "$n" = "1" ]; then
        printf '{"type":"serve_error","code":"invalid_prompt","message":"prompt content must not be empty","fatal":false,"prompt_id":"%s"}\n' "$id"
      else
        printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
        printf '{"type":"task_start","session_id":"sess-rej","task_id":"task-%s","prompt_id":"%s"}\n' "$n" "$id"
        printf '{"type":"message","role":"assistant","content":"recovered"}\n'
        printf '{"type":"task_complete","session_id":"sess-rej","task_id":"task-%s","subtype":"success","is_error":false,"result":"recovered"}\n' "$n"
        printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      fi
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer rt.Shutdown(context.Background())
	req := Request{Lane: "p", Dir: dir, Prompt: "rejected"}
	first := rt.Run(context.Background(), req, Events{})
	if first.Err == nil || !strings.Contains(first.Err.Error(), "rejected prompt") || !strings.Contains(first.Err.Error(), "invalid_prompt") {
		t.Fatalf("first = %+v", first)
	}
	if first.SessionID != "sess-rej" {
		t.Fatalf("first session = %q", first.SessionID)
	}
	req.SessionID = "sess-rej"
	req.Prompt = "try again"
	second := rt.Run(context.Background(), req, Events{})
	if second.Err != nil || second.Text != "recovered" {
		t.Fatalf("second = %+v", second)
	}
	starts, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(starts)), "start"); got != 1 {
		t.Fatalf("owner started %d times:\n%s", got, starts)
	}
	ids, err := os.ReadFile(filepath.Join(dir, "prompt-ids"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Fields(string(ids)), []string{"p1", "p2"}; !equalStrings(got, want) {
		t.Fatalf("prompt ids = %q, want %q", got, want)
	}
}

func TestRuntimeServeTaskSetupFailedKeepsOwnerUsable(t *testing.T) {
	script := writeFakeCake(t, `
printf 'start\n' >> "$PWD/starts"
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-setup","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      n=$((n+1))
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      if [ "$n" = "1" ]; then
        printf '{"type":"serve_error","code":"task_setup_failed","message":"provider rejected setup","fatal":false,"prompt_id":"%s"}\n' "$id"
        printf '{"type":"prompt_cancelled","id":"%s","reason":"setup_failed"}\n' "$id"
        printf '{"type":"idle","outcome":"error"}\n'
      else
        printf '{"type":"task_start","session_id":"sess-setup","task_id":"task-%s","prompt_id":"%s"}\n' "$n" "$id"
        printf '{"type":"message","role":"assistant","content":"setup recovered"}\n'
        printf '{"type":"task_complete","session_id":"sess-setup","task_id":"task-%s","subtype":"success","is_error":false,"result":"setup recovered"}\n' "$n"
        printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      fi
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer rt.Shutdown(context.Background())
	var nextID string
	first := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "first"}, Events{
		OnReady: func(owner Owner) error {
			nextID = owner.SessionID
			return nil
		},
	})
	if first.Err == nil || !strings.Contains(first.Err.Error(), "task_setup_failed") {
		t.Fatalf("first = %+v", first)
	}
	if nextID != "sess-setup" {
		t.Fatalf("ready session = %q", nextID)
	}
	second := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, SessionID: nextID, Prompt: "second"}, Events{})
	if second.Err != nil || second.Text != "setup recovered" {
		t.Fatalf("second = %+v", second)
	}
	starts, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(starts)), "start"); got != 1 {
		t.Fatalf("owner started %d times:\n%s", got, starts)
	}
}

func TestRuntimeServeStartupFailuresDoNotFallback(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantText string
	}{
		{
			name: "fatal serve error before ready",
			body: `
if [ "$1" != "serve" ]; then printf 'oneshot\n' >> "$PWD/invocations"; exit 0; fi
printf '{"type":"serve_error","code":"fatal","message":"startup config failed","fatal":true}\n'
exit 2
`,
			wantText: "cake serve startup failed",
		},
		{
			name: "context mismatch before ready",
			body: `
if [ "$1" != "serve" ]; then printf 'oneshot\n' >> "$PWD/invocations"; exit 0; fi
echo "Session context mismatch: context for session old changed since it was created:" >&2
exit 3
`,
			wantText: "exit 3",
		},
		{
			name: "invalid ready",
			body: `
if [ "$1" != "serve" ]; then printf 'oneshot\n' >> "$PWD/invocations"; exit 0; fi
printf '{"type":"ready","protocol":"wrong","version":1,"session_id":"s","resumed":true,"cwd":"%s","features":[]}\n' "$PWD"
while IFS= read -r line; do :; done
`,
			wantText: "protocol",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := writeFakeCake(t, tc.body)
			dir := t.TempDir()
			rt := NewRuntime(script, nil, nil)
			defer rt.Shutdown(context.Background())
			res := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, SessionID: "old", Prompt: "hello"}, Events{})
			if res.Err == nil || !strings.Contains(res.Err.Error(), tc.wantText) {
				t.Fatalf("result = %+v, want error containing %q", res.Err, tc.wantText)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "invocations")); err == nil && len(data) > 0 {
				t.Fatalf("unexpected one-shot fallback: %q", data)
			}
		})
	}
}

func readPromptFrames(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	frames := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("prompt frame %q: %v", line, err)
		}
		frames = append(frames, frame)
	}
	return frames
}

func TestRuntimeServeSendsImagesWhenAdvertised(t *testing.T) {
	script := writeFakeCake(t, `
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-img","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled","image_attachments"]}\n' "$PWD"
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      printf '%s\n' "$line" >> "$PWD/prompts"
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"sess-img","task_id":"task-1","prompt_id":"%s"}\n' "$id"
      printf '{"type":"message","role":"assistant","content":"seen"}\n'
      printf '{"type":"task_complete","session_id":"sess-img","task_id":"task-1","subtype":"success","is_error":false,"result":"seen"}\n'
      printf '{"type":"idle","last_task_id":"task-1","outcome":"success"}\n'
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	photo := filepath.Join(dir, "tg-photo.jpg")
	if err := os.WriteFile(photo, []byte("jpeg"), 0600); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	prompt := attachmentFraming(photo, "What is this?")
	res := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: prompt, Images: []string{photo, ""}}, Events{})
	if res.Err != nil || res.Text != "seen" || res.ImageFallback != "" {
		t.Fatalf("result = %+v", res)
	}
	frames := readPromptFrames(t, filepath.Join(dir, "prompts"))
	if len(frames) != 1 {
		t.Fatalf("prompts = %+v", frames)
	}
	if frames[0]["content"] != prompt {
		t.Fatalf("content = %v, want %q", frames[0]["content"], prompt)
	}
	images, ok := frames[0]["images"].([]any)
	if !ok || len(images) != 1 {
		t.Fatalf("images = %#v", frames[0]["images"])
	}
	entry, _ := images[0].(map[string]any)
	if entry["type"] != "path" || entry["path"] != photo {
		t.Fatalf("image entry = %#v", entry)
	}
}

func TestRuntimeServeImageFallbackWhenFeatureAbsent(t *testing.T) {
	script := writeFakeCake(t, `
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-text","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled"]}\n' "$PWD"
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      printf '%s\n' "$line" >> "$PWD/prompts"
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"sess-text","task_id":"task-1","prompt_id":"%s"}\n' "$id"
      printf '{"type":"task_complete","session_id":"sess-text","task_id":"task-1","subtype":"success","is_error":false,"result":"ok"}\n'
      printf '{"type":"idle","last_task_id":"task-1","outcome":"success"}\n'
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	photo := filepath.Join(dir, "tg-photo.jpg")
	if err := os.WriteFile(photo, []byte("jpeg"), 0600); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	prompt := attachmentFraming(photo, "What is this?")
	res := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: prompt, Images: []string{photo}}, Events{})
	if res.Err != nil || res.Text != "ok" {
		t.Fatalf("result = %+v", res)
	}
	if res.ImageFallback != ImageFallbackUnsupported {
		t.Fatalf("image fallback = %q, want %q", res.ImageFallback, ImageFallbackUnsupported)
	}
	frames := readPromptFrames(t, filepath.Join(dir, "prompts"))
	if len(frames) != 1 {
		t.Fatalf("prompts = %+v", frames)
	}
	if _, ok := frames[0]["images"]; ok {
		t.Fatalf("prompt sent images without the feature: %#v", frames[0])
	}
	if frames[0]["content"] != prompt {
		t.Fatalf("content = %v, want the file-reference fallback", frames[0]["content"])
	}
}

func TestRuntimeServeRetriesWithoutImagesAfterInvalidImage(t *testing.T) {
	script := writeFakeCake(t, `
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"sess-retry","resumed":false,"cwd":"%s","features":["prompt_queue","keep_queue","prompt_cancelled","image_attachments"]}\n' "$PWD"
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      printf '%s\n' "$line" >> "$PWD/prompts"
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      case "$line" in
        *'"images"'*)
          printf '{"type":"serve_error","code":"invalid_image","message":"prompt image 1 would be omitted from the request","fatal":false,"prompt_id":"%s"}\n' "$id"
          ;;
        *)
          printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
          printf '{"type":"task_start","session_id":"sess-retry","task_id":"task-1","prompt_id":"%s"}\n' "$id"
          printf '{"type":"message","role":"assistant","content":"recovered"}\n'
          printf '{"type":"task_complete","session_id":"sess-retry","task_id":"task-1","subtype":"success","is_error":false,"result":"recovered"}\n'
          printf '{"type":"idle","last_task_id":"task-1","outcome":"success"}\n'
          ;;
      esac
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
	dir := t.TempDir()
	photo := filepath.Join(dir, "tg-photo.jpg")
	if err := os.WriteFile(photo, []byte("jpeg"), 0600); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	prompt := attachmentFraming(photo, "What is this?")
	res := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: prompt, Images: []string{photo}}, Events{})
	if res.Err != nil || res.Text != "recovered" {
		t.Fatalf("result = %+v", res)
	}
	if res.ImageFallback != ImageFallbackRejected {
		t.Fatalf("image fallback = %q, want %q", res.ImageFallback, ImageFallbackRejected)
	}
	frames := readPromptFrames(t, filepath.Join(dir, "prompts"))
	if len(frames) != 2 {
		t.Fatalf("prompts = %+v", frames)
	}
	if frames[0]["id"] != "p1" || frames[1]["id"] != "p2" {
		t.Fatalf("prompt ids = %v, %v", frames[0]["id"], frames[1]["id"])
	}
	if _, ok := frames[0]["images"]; !ok {
		t.Fatalf("first prompt had no images: %#v", frames[0])
	}
	if _, ok := frames[1]["images"]; ok {
		t.Fatalf("retry kept images: %#v", frames[1])
	}
	if frames[0]["content"] != prompt || frames[1]["content"] != prompt {
		t.Fatalf("contents = %v / %v, want %q", frames[0]["content"], frames[1]["content"], prompt)
	}
}

func attachmentFraming(file, caption string) string {
	return "[telegram attachment: " + file + "]\n" + caption
}

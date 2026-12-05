package bridge

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestSanitizeFailureNoticeStripsTerminalSequences(t *testing.T) {
	input := "\x1b[31mError:\x1b[0m \x1b]8;;https://example.com\x07link\x1b]8;;\x1b\\ failed" +
		"\n\u009b31mC1 CSI\u009b0m \x1bPpayload\x1b\\\u0090dcs\u009c\u0098sos\u009c\u009epm\u009c\u009fapc\u009cdone"
	want := "Error: link failed\nC1 CSI done"
	if got := sanitizeFailureNotice(input); got != want {
		t.Fatalf("sanitizeFailureNotice() = %q, want %q", got, want)
	}
}

func TestSanitizeFailureNoticeDropsControlCharactersAndBlankRuns(t *testing.T) {
	input := "start\x00\x07\x08 end\r\nnext\tstep\n\n\n\ntail  "
	want := "start end\nnext step\n\ntail"
	if got := sanitizeFailureNotice(input); got != want {
		t.Fatalf("sanitizeFailureNotice() = %q, want %q", got, want)
	}
}

func TestSanitizeFailureNoticeEmptyInput(t *testing.T) {
	for _, input := range []string{"", "\n\n\n", "\x1b[0m", "\x00\x07", "   \t"} {
		if got := sanitizeFailureNotice(input); got != "" {
			t.Fatalf("sanitizeFailureNotice(%q) = %q, want empty", input, got)
		}
	}
}

func TestSanitizeFailureNoticeTruncatesAtLimit(t *testing.T) {
	exact := strings.Repeat("y", failureNoticeRunes)
	if got := sanitizeFailureNotice(exact); got != exact {
		t.Fatalf("exact-limit text changed: got %d runes, want %d", utf8.RuneCountInString(got), failureNoticeRunes)
	}

	oversized := strings.Repeat("x", failureNoticeRunes+100)
	got := sanitizeFailureNotice(oversized)
	if n := utf8.RuneCountInString(got); n != failureNoticeRunes {
		t.Fatalf("truncated length = %d runes, want %d", n, failureNoticeRunes)
	}
	if !strings.HasSuffix(got, failureTruncated) {
		t.Fatalf("truncated text has no marker: %q", got[len(got)-40:])
	}
	body := strings.TrimSuffix(got, failureTruncated)
	if want := strings.Repeat("x", failureNoticeRunes-len([]rune(failureTruncated))); body != want {
		t.Fatalf("truncated body length = %d, want %d", utf8.RuneCountInString(body), utf8.RuneCountInString(want))
	}
}

func TestFailureNoticeSanitizesStderrAndKeepsFullLog(t *testing.T) {
	var logs bytes.Buffer
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Logger = log.New(&logs, "", 0)
	})
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	stderr := "\x1b[31mError:\x1b[0m \x00bad\x07 line\n\n\n" + strings.Repeat("x", 4000)
	first.finish <- runner.Result{
		SessionID: "session-one",
		ExitCode:  1,
		Stderr:    stderr,
		Err:       errors.New("cake exited: exit status 1 (stderr: " + stderr + ")"),
	}
	notice := h.delivered(t, "Task stopped:")
	if strings.ContainsAny(notice.Text, "\x00\x07\x1b") {
		t.Fatalf("notice still contains terminal control bytes: %q", notice.Text)
	}
	if !strings.Contains(notice.Text, failureTruncated) {
		t.Fatalf("notice has no truncation marker: %q", notice.Text)
	}
	if !strings.Contains(notice.Text, "Error: bad line") {
		t.Fatalf("notice lost readable stderr: %q", notice.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if !strings.Contains(logs.String(), stderr) {
		t.Fatal("service log does not retain the full stderr")
	}
}

func TestFailureLogKeepsStderrWhenErrorOmitsIt(t *testing.T) {
	var logs bytes.Buffer
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Logger = log.New(&logs, "", 0)
	})
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{ExitCode: 2, Stderr: "raw stderr", Err: errors.New("cake failed")}
	notice := h.delivered(t, "Task stopped:")
	if !strings.Contains(notice.Text, "Task stopped: cake failed") {
		t.Fatalf("notice = %q, want generic failure text", notice.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	logged := logs.String()
	if !strings.Contains(logged, "(exit 2)") || !strings.Contains(logged, "cake stderr for project p:\nraw stderr") {
		t.Fatalf("service log did not retain exit code and stderr: %q", logged)
	}
}

func TestFailedTaskStatusSanitizesRetainedError(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"p": {
				Held: true,
				Failed: &state.FailedJob{
					Job:      state.Job{Project: "p", Prompt: "retained prompt"},
					Error:    "\x1b[31mprovider\x00 timed out\x1b[0m",
					FailedAt: 1,
				},
			},
		}
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/status")}
	status := h.delivered(t, "Current project")
	if strings.ContainsAny(status.Text, "\x00\x1b") {
		t.Fatalf("status still contains control bytes: %q", status.Text)
	}
	if !strings.Contains(status.Text, "provider timed out") {
		t.Fatalf("status lost readable error: %q", status.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

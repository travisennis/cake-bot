package bridge

import (
	"errors"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestRetryFailedTaskRunsBeforePendingWork(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "follow")}
	h.sent(t, "Task queued.")
	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Paused after a failed task")
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Failed == nil || lane.Failed.Job.Prompt != "first" || lane.Failed.Error == "" || !lane.Held || len(lane.Pending) != 1 {
		t.Fatalf("failed lane = %#v", lane)
	}
	if lane.PauseID != 0 || lane.Failed.FailedAt != 0 || lane.Failed.SessionID != "" {
		t.Fatalf("failure wrote legacy fields: %#v", lane)
	}
	retry := buttonData(t, notice, "Retry failed task")
	h.tg.updates <- []telegram.Update{callbackUpdate(3, notice.ID, retry)}
	h.sent(t, "Retrying the failed task")
	retried := receive(t, h.r.calls)
	if retried.prompt != "first" || strings.Contains(retried.prompt, "follow") {
		t.Fatalf("retry prompt = %q", retried.prompt)
	}
	if lane.Failed != nil || lane.Held {
		t.Fatalf("retry did not clear failed state: %#v", lane)
	}
	retried.finish <- runner.Result{Text: "retried"}
	h.sent(t, "retried")
	next := receive(t, h.r.calls)
	if next.prompt != "follow" {
		t.Fatalf("pending prompt = %q", next.prompt)
	}
	next.finish <- runner.Result{Text: "follow done"}
	h.sent(t, "follow done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestDiscardFailedTaskKeepsPendingWorkExplicit(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "follow")}
	h.sent(t, "Task queued.")
	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Paused after a failed task")
	discard := buttonData(t, notice, "Discard failed task")
	h.tg.updates <- []telegram.Update{callbackUpdate(3, notice.ID, discard)}
	h.sent(t, "Discarded the failed task.")
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Failed != nil || !lane.Held || len(lane.Pending) != 1 {
		t.Fatalf("discard state = %#v", lane)
	}
	h.tg.updates <- []telegram.Update{update(4, "/status")}
	status := h.delivered(t, "Current project")
	run := buttonData(t, status, "Run 1 waiting message")
	h.tg.updates <- []telegram.Update{callbackUpdate(5, status.ID, run)}
	h.sent(t, "Released 1 waiting.")
	next := receive(t, h.r.calls)
	if next.prompt != "follow" {
		t.Fatalf("pending prompt = %q", next.prompt)
	}
	next.finish <- runner.Result{Text: "follow done"}
	h.sent(t, "follow done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestActionKeyIgnoresLegacyPauseID(t *testing.T) {
	s := &scheduler{epoch: "epoch"}
	lane := &state.Lane{Pending: []state.Job{{Prompt: "one"}}, Held: true}
	before := actionKey(s, lane, "p", "resume")
	lane.PauseID = 7
	if after := actionKey(s, lane, "p", "resume"); after != before {
		t.Fatalf("actionKey changed with legacy PauseID: %q != %q", after, before)
	}
}

func TestStaleRetryButtonDoesNotDuplicateFailedTask(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Paused after a failed task")
	retry := buttonData(t, notice, "Retry failed task")
	discard := buttonData(t, notice, "Discard failed task")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, notice.ID, discard)}
	h.sent(t, "Discarded the failed task.")
	h.tg.updates <- []telegram.Update{callbackUpdate(3, notice.ID, retry), update(4, "/status")}
	h.sentAll(t, "Current project: p", "p: ready")
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestFailedTaskStatusShowsPromptAndError(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"p": {
				Held: true,
				Failed: &state.FailedJob{
					Job:      state.Job{Project: "p", Prompt: "retained prompt"},
					Error:    "provider timed out",
					FailedAt: 1,
				},
			},
		}
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/status")}
	status := h.delivered(t, "Current project")
	if !strings.Contains(status.Text, "failed: retained prompt") || !strings.Contains(status.Text, "(provider timed out)") {
		t.Fatalf("status = %q", status.Text)
	}
	if buttonData(t, status, "Retry failed task") == "" {
		t.Fatal("status did not offer retry")
	}
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

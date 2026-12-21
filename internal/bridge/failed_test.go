package bridge

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func assertFailureNotice(t *testing.T, notice sentMessage) {
	t.Helper()
	if strings.Contains(notice.Text, "Paused") {
		t.Fatalf("failure notice still pauses the lane: %q", notice.Text)
	}
	if len(notice.Buttons) != 1 || len(notice.Buttons[0]) != 1 || notice.Buttons[0][0].Text != "Try again" {
		t.Fatalf("failure notice buttons = %#v, want only Try again", notice.Buttons)
	}
}

func TestFailureDoesNotHoldAndQueuedFollowUpRuns(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	h.sent(t, "Task queued.")
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "follow")}
	h.sent(t, "Task queued.")

	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Task stopped: boom")
	assertFailureNotice(t, notice)

	follow := receive(t, h.r.calls)
	if follow.prompt != "follow" {
		t.Fatalf("next prompt = %q, want follow", follow.prompt)
	}
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Failed == nil || lane.Failed.Job.Prompt != "first" || lane.Failed.Error == "" || lane.Held {
		t.Fatalf("lane after failure = %#v", lane)
	}
	if lane.PauseID != 0 || lane.Failed.FailedAt != 0 || lane.Failed.SessionID != "" {
		t.Fatalf("failure wrote legacy fields: %#v", lane)
	}

	follow.finish <- runner.Result{Text: "follow done"}
	h.sent(t, "follow done")
	if h.b.Store.Data.Lanes["p"].Failed != nil {
		t.Fatalf("successful follow-up did not clear retained failure: %#v", h.b.Store.Data.Lanes["p"])
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestNextMessageAfterFailureContinuesSavedSession(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Sessions["p"] = "saved"
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	h.sent(t, "Task queued.")
	first := receive(t, h.r.calls)
	if first.id != "saved" {
		t.Fatalf("first id = %q, want saved", first.id)
	}
	first.finish <- runner.Result{SessionID: "saved", Err: errors.New("boom")}
	notice := h.delivered(t, "Task stopped: boom")
	assertFailureNotice(t, notice)

	h.tg.updates <- []telegram.Update{update(2, "follow-up")}
	h.sent(t, "Task queued.")
	next := receive(t, h.r.calls)
	if next.prompt != "follow-up" || next.id != "saved" {
		t.Fatalf("follow-up call = %+v; want saved session", next)
	}
	next.finish <- runner.Result{SessionID: "saved", Text: "done"}
	h.sent(t, "done")
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Failed != nil || lane.Held || lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("lane after follow-up = %#v", lane)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestNewAfterFailureStartsFreshConversation(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Sessions["p"] = "saved"
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	h.sent(t, "Task queued.")
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{Err: errors.New("boom")}
	h.delivered(t, "Task stopped: boom")

	h.tg.updates <- []telegram.Update{update(2, "/new")}
	h.sent(t, "Started a fresh conversation.")
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Failed != nil || lane.Held {
		t.Fatalf("lane after /new = %#v", lane)
	}
	if _, ok := h.b.Store.Data.Sessions["p"]; ok {
		t.Fatalf("saved session remained after /new: %#v", h.b.Store.Data.Sessions)
	}

	h.tg.updates <- []telegram.Update{update(3, "fresh")}
	h.sent(t, "Task queued.")
	fresh := receive(t, h.r.calls)
	if fresh.prompt != "fresh" || fresh.id != "" {
		t.Fatalf("fresh call = %+v; want empty session", fresh)
	}
	fresh.finish <- runner.Result{Text: "fresh done"}
	h.sent(t, "fresh done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTryAgainQueuesBehindActiveWorkInChatOrder(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	h.sent(t, "Task queued.")
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "follow")}
	h.sent(t, "Task queued.")

	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Task stopped: boom")
	assertFailureNotice(t, notice)
	tryAgain := buttonData(t, notice, "Try again")
	follow := receive(t, h.r.calls)
	if follow.prompt != "follow" {
		t.Fatalf("follow prompt = %q", follow.prompt)
	}

	// The first tap queues the retry behind the active follow-up. The duplicate
	// tap is stale because the retained failure was consumed.
	h.tg.updates <- []telegram.Update{
		callbackUpdate(3, notice.ID, tryAgain),
		callbackUpdate(4, notice.ID, tryAgain),
		update(5, "later"),
	}
	h.sent(t, "Retrying the failed task after the current work.")
	h.sent(t, "Task queued.")
	follow.finish <- runner.Result{Text: "follow done"}
	h.sent(t, "follow done")

	retried := receive(t, h.r.calls)
	if retried.prompt != "first" || strings.Contains(retried.prompt, "later") {
		t.Fatalf("retry prompt = %q, want exact first prompt", retried.prompt)
	}
	retried.finish <- runner.Result{Text: "retried"}
	h.sent(t, "retried")
	later := receive(t, h.r.calls)
	if later.prompt != "later" {
		t.Fatalf("later prompt = %q", later.prompt)
	}
	later.finish <- runner.Result{Text: "later done"}
	h.sent(t, "later done")
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTryAgainReenqueuesRetainedJob(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"p": {
				Failed: &state.FailedJob{
					Job: state.Job{
						UpdateIDs:   []int64{1},
						ChatID:      testOwner,
						Project:     "p",
						Prompt:      "photo task",
						Attachments: []string{"/tmp/photo.jpg"},
						Images:      []string{"/tmp/photo.jpg"},
					},
					Error: "boom",
				},
			},
		}
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/status")}
	status := h.delivered(t, "Current project: p")
	tryAgain := buttonData(t, status, "Try again")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, status.ID, tryAgain)}
	h.sent(t, "Retrying the failed task. Completed changes are not undone")
	call := receive(t, h.r.calls)
	if call.prompt != "photo task" || !reflect.DeepEqual(call.req.Images, []string{"/tmp/photo.jpg"}) {
		t.Fatalf("retry call = prompt %q images %#v", call.prompt, call.req.Images)
	}
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active == nil || !lane.Active.Retry || !reflect.DeepEqual(lane.Active.Attachments, []string{"/tmp/photo.jpg"}) || !reflect.DeepEqual(lane.Active.Images, []string{"/tmp/photo.jpg"}) {
		t.Fatalf("retried active job = %#v", lane.Active)
	}
	call.finish <- runner.Result{Text: "photo done"}
	h.sent(t, "photo done")
	lane = h.b.Store.Data.Lanes["p"]
	if lane.Failed != nil || lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("lane after retry = %#v", lane)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStaleTryAgainButtonIsRejectedAfterSuccess(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	h.sent(t, "Task queued.")
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{Err: errors.New("boom")}
	notice := h.delivered(t, "Task stopped: boom")
	tryAgain := buttonData(t, notice, "Try again")

	h.tg.updates <- []telegram.Update{update(2, "next")}
	h.sent(t, "Task queued.")
	next := receive(t, h.r.calls)
	next.finish <- runner.Result{Text: "next done"}
	h.sent(t, "next done")

	h.tg.updates <- []telegram.Update{callbackUpdate(3, notice.ID, tryAgain)}
	if got := receive(t, h.tg.answered); !strings.Contains(got.Text, "Work changed") {
		t.Fatalf("stale retry answer = %q", got.Text)
	}
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestActionKeyIgnoresLegacyFieldsAndUnrelatedWork(t *testing.T) {
	s := &scheduler{epoch: "epoch"}
	lane := &state.Lane{Failed: &state.FailedJob{Job: state.Job{Prompt: "one"}, Error: "boom"}}
	before := actionKey(s, lane, "p", "retry")
	lane.PauseID = 7
	lane.Held = true
	lane.Compacting = true
	lane.Pending = []state.Job{{Prompt: "waiting"}}
	if after := actionKey(s, lane, "p", "retry"); after != before {
		t.Fatalf("retry key changed with unrelated fields: %q != %q", after, before)
	}
	withdrawBefore := actionKey(s, lane, "p", "withdraw")
	lane.Failed = nil
	if after := actionKey(s, lane, "p", "withdraw"); after != withdrawBefore {
		t.Fatalf("withdraw key changed when failure cleared: %q != %q", after, withdrawBefore)
	}
}

func TestLegacyHeldFlagDoesNotBlockQueuedWork(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"p": {
				Held:    true,
				Pending: []state.Job{{UpdateIDs: []int64{1}, ChatID: testOwner, Project: "p", Prompt: "queued"}},
			},
		}
	}, "", nil)
	call := receive(t, h.r.calls)
	if call.prompt != "queued" {
		t.Fatalf("queued prompt = %q", call.prompt)
	}
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Held || lane.Failed != nil || lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("legacy held lane = %#v", lane)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestFailedTaskStatusShowsPromptAndError(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"p": {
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
	if strings.Contains(status.Text, "paused after an error") {
		t.Fatalf("status still holds the lane: %q", status.Text)
	}
	if buttonData(t, status, "Try again") == "" {
		t.Fatal("status did not offer Try again")
	}
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

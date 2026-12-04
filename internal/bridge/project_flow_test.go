package bridge

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func inTopic(id, thread int64, text string) telegram.Update {
	u := update(id, text)
	u.Message.MessageThreadID = thread
	u.Message.IsTopicMessage = true
	return u
}

func topicMode(b *Bridge) {
	b.Config.Routing.Topics = "auto"
	b.Telegram.(*fakeTelegram).info = telegram.BotInfo{ID: 9, Username: "fixture_bot", HasTopicsEnabled: true}
}

// Restart from the exact state written by the first event loop.
func restartBridge(t *testing.T, h *harness) *harness {
	t.Helper()
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if err := h.b.Store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(h.path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	next := &harness{b: &Bridge{Config: h.b.Config, Store: store, Telegram: h.tg, Runner: h.r, Logger: h.b.Logger}, tg: h.tg, r: h.r, cancel: cancel, done: make(chan struct{}), path: h.path, dirs: h.dirs}
	go func() { next.err = next.b.Run(ctx); close(next.done) }()
	t.Cleanup(func() { next.stop(t); store.Close() })
	return next
}

func TestExpiredReplyStopCannotCancelCurrentWork(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.RecordReply(900, "cake-repl")
		for n := 0; n < state.ReplyIndexLimit; n++ {
			d.RecordReply(int64(2000+n), "cake")
		}
	}, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "keep working")}
	active := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "keep queued"), replyUpdate(3, 900, "/stop")}
	picker := h.delivered(t, "Select a destination")
	stop := buttonData(t, picker, "Stop cake · working, 1 waiting")
	h.tg.updates <- []telegram.Update{update(4, "one more"), callbackUpdate(5, picker.ID, stop)}
	fresh := h.delivered(t, "Work changed. Choose again.")
	h.tg.updates <- []telegram.Update{callbackUpdate(6, fresh.ID, buttonData(t, fresh, "Dismiss")), update(7, "/status")}
	h.sentAll(t, "cake: working, 2 waiting", "next: keep queued")
	select {
	case <-active.canceled:
		t.Fatal("expired stop canceled the unrelated turn")
	default:
	}
	active.finish <- runner.Result{Text: "original finished"}
	follow := receive(t, h.r.calls)
	if !strings.Contains(follow.prompt, "keep queued") || !strings.Contains(follow.prompt, "one more") {
		t.Fatal(follow.prompt)
	}
	follow.finish <- runner.Result{Text: "follow-ups done"}
	h.sent(t, "follow-ups done")
}

func TestExplicitDestinationSurvivesRestartAndDuplicateTap(t *testing.T) {
	long := strings.Repeat("a", 80)
	h := newHarnessProjects(t, []string{"cake", "Cake", long}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/project")}
	picker := h.delivered(t, "Tap a project")
	if data := buttonData(t, picker, long); len(data) > 64 {
		t.Fatal(data)
	}
	h.tg.updates <- []telegram.Update{update(2, "/to missing preserve\n  indentation")}
	choice := h.delivered(t, "Select a destination")
	h.offset(t, 3)
	next := restartBridge(t, h)
	data := buttonData(t, choice, "Send to "+long)
	next.tg.updates <- []telegram.Update{callbackUpdate(3, choice.ID, data), callbackUpdate(4, choice.ID, data)}
	call := receive(t, next.r.calls)
	if call.dir != h.dirs[long] || call.prompt != "preserve\n  indentation" {
		t.Fatalf("wrong task %+v", call)
	}
	call.finish <- runner.Result{Text: "finished"}
	next.sent(t, "finished")
	next.tg.updates <- []telegram.Update{update(5, "CAKE: which one")}
	ambiguous := next.delivered(t, "Select a destination")
	if len(ambiguous.Buttons) != 3 {
		t.Fatalf("ambiguous choices %v", ambiguous.Buttons)
	}
	next.tg.updates <- []telegram.Update{callbackUpdate(6, ambiguous.ID, buttonData(t, ambiguous, "Send to Cake"))}
	picked := receive(t, next.r.calls)
	if picked.dir != h.dirs["Cake"] || picked.prompt != "which one" {
		t.Fatal(picked)
	}
	picked.finish <- runner.Result{Text: "chosen"}
	next.sent(t, "chosen")
	next.stop(t)
	if next.b.Store.Data.DefaultLane != "cake" || len(next.b.Store.Data.Choices) != 0 {
		t.Fatal("unexpected selection state")
	}
	assertNoCalls(t, next)
}

func TestPhoneWorkflowAtCapacityOne(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) { d.Sessions["cake"] = "cake-session"; d.Sessions["cake-repl"] = "repl-session" }, "", nil, topicMode)
	h.tg.updates <- []telegram.Update{update(1, "/start")}
	directory := h.delivered(t, "Choose a project")
	if directory.Buttons[1][0].URL != "https://t.me/fixture_bot/102" {
		t.Fatal(directory.Buttons)
	}
	h.tg.updates <- []telegram.Update{inTopic(2, 101, "original task")}
	active := receive(t, h.r.calls)
	if active.id != "cake-session" {
		t.Fatal(active)
	}
	h.tg.updates <- []telegram.Update{inTopic(3, 102, "waiting task")}
	receipt := h.delivered(t, "cake-repl is waiting for cake to finish")
	if receipt.ThreadID != 102 {
		t.Fatal(receipt)
	}
	h.tg.updates <- []telegram.Update{inTopic(4, 102, "/status")}
	status := h.delivered(t, "next: waiting task")
	if status.ThreadID != 102 {
		t.Fatal(status)
	}
	withdraw := buttonData(t, status, "Withdraw 1 waiting message")
	h.tg.updates <- []telegram.Update{callbackUpdate(5, status.ID, withdraw), callbackUpdate(6, status.ID, withdraw)}
	h.sent(t, "Withdrew 1 waiting message")
	active.finish <- runner.Result{Text: "original finished"}
	final := h.delivered(t, "original finished")
	if final.ThreadID != 101 {
		t.Fatal(final)
	}
	assertNoCalls(t, h)
	h.tg.updates <- []telegram.Update{update(7, "task from General")}
	picker := h.delivered(t, "Select a destination")
	h.tg.updates <- []telegram.Update{callbackUpdate(8, picker.ID, buttonData(t, picker, "Send to cake-repl"))}
	repl := receive(t, h.r.calls)
	if repl.id != "repl-session" || repl.dir != h.dirs["cake-repl"] || repl.prompt != "task from General" {
		t.Fatal(repl)
	}
	repl.finish <- runner.Result{Text: strings.Repeat("X", 4300)}
	for i := 0; i < 2; i++ {
		res := h.delivered(t, "XXX")
		if res.ThreadID != 102 || res.ReplyToMessageID != 0 {
			t.Fatal("chunk sent to wrong thread")
		}
	}
	next := restartBridge(t, h)
	next.tg.updates <- []telegram.Update{inTopic(9, 102, "again")}
	again := receive(t, next.r.calls)
	if again.id != "repl-session" || again.dir != h.dirs["cake-repl"] {
		t.Fatal(again)
	}
	again.finish <- runner.Result{Text: "done"}
	next.sent(t, "done")
	next.stop(t)
	if len(h.tg.created) != 2 {
		t.Fatalf("duplicate topic creation: %v", h.tg.created)
	}
}

func TestBurstReceiptsAndFailureRecoveryButtons(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "original")}
	active := receive(t, h.r.calls)
	h.delivered(t, "Task queued.")
	h.tg.updates <- []telegram.Update{update(2, "one")}
	summary := h.delivered(t, "Task queued.")
	h.tg.updates <- []telegram.Update{update(3, "two"), update(4, "three")}
	edit := receive(t, h.tg.edits)
	if edit.ID != summary.ID || !strings.Contains(edit.Text, "3 follow-ups") {
		t.Fatal(edit)
	}
	for id := int64(1); id <= 4; id++ {
		if got := receive(t, h.tg.reactions); got != id {
			t.Fatalf("receipt %d want %d", got, id)
		}
	}
	active.finish <- runner.Result{Err: errors.New("fixture failure")}
	notice := h.delivered(t, "Paused after a failed task")
	run := buttonData(t, notice, "Run 3 waiting messages")
	discard := buttonData(t, notice, "Discard 3 waiting messages")
	h.tg.updates <- []telegram.Update{callbackUpdate(5, notice.ID, run), callbackUpdate(6, notice.ID, discard)}
	next := receive(t, h.r.calls)
	if !strings.Contains(next.prompt, "1. one\n2. two\n3. three") {
		t.Fatal(next.prompt)
	}
	next.finish <- runner.Result{Text: "recovered"}
	h.sent(t, "recovered")
	h.stop(t)
	assertNoCalls(t, h)
}

func TestUnavailableAndUncertainTopicsKeepSharedChatUsable(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, func(b *Bridge) {
			topicMode(b)
			tg := b.Telegram.(*fakeTelegram)
			tg.info.HasTopicsEnabled = uncertain
			tg.createErr = errors.New("response lost")
		})
		h.tg.updates <- []telegram.Update{update(1, "/switch")}
		picker := h.delivered(t, "Tap a project")
		h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, buttonData(t, picker, "b")), update(3, "plain task")}
		call := receive(t, h.r.calls)
		if call.dir != h.dirs["b"] {
			t.Fatal(call)
		}
		call.finish <- runner.Result{Text: "done"}
		h.sent(t, "b · done")
		next := restartBridge(t, h)
		next.tg.updates <- []telegram.Update{update(4, "/status")}
		next.sent(t, "Current project: b")
		next.stop(t)
		want := 0
		if uncertain {
			want = 2
		}
		if len(next.tg.created) != want {
			t.Fatal(next.tg.created)
		}
	}
}

func TestTransientGetMeFailureFollowedBySuccessKeepsTopicRouting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake"}, func(d *state.Data) {
		d.BotID = 9
		d.Topics = map[string]int64{"cake": 101}
	}, "", nil, func(b *Bridge) {
		topicMode(b)
		tg := b.Telegram.(*fakeTelegram)
		tg.getMeErrs = []error{errors.New("fixture transport failure"), telegram.NewAPIError(503, 0)}
		b.topicRetry = func(int) time.Duration { return 0 }
	})
	h.tg.updates <- []telegram.Update{inTopic(1, 101, "after retry")}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] {
		t.Fatal(call)
	}
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if got := h.tg.getMeCalls.Load(); got != 3 {
		t.Fatalf("getMe calls = %d, want 3", got)
	}
	if h.b.Store.Data.BotID != 9 || h.b.Store.Data.BotUsername != "fixture_bot" {
		t.Fatalf("cached identity = %+v", h.b.Store.Data)
	}
}

func TestCachedBotKeepsTopicRoutingDuringGetMeOutage(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake"}, func(d *state.Data) {
		d.BotID = 9
		d.BotUsername = "fixture_bot"
		d.Topics = map[string]int64{"cake": 101}
	}, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Telegram.(*fakeTelegram).getMeErr = errors.New("fixture network outage")
		b.topicRetry = func(int) time.Duration { return 0 }
	})
	h.tg.updates <- []telegram.Update{inTopic(1, 101, "during outage")}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] {
		t.Fatal(call)
	}
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.topicBot != "fixture_bot" || h.b.topicProject(101) != "cake" {
		t.Fatalf("cached topic route = %q, %q", h.b.topicBot, h.b.topicProject(101))
	}
	if got := h.tg.getMeCalls.Load(); got != topicIdentityAttempts {
		t.Fatalf("getMe calls = %d, want %d", got, topicIdentityAttempts)
	}
	if len(h.tg.created) != 0 {
		t.Fatalf("created topics during outage: %v", h.tg.created)
	}
}

func TestDefinitiveTopicUnavailabilityDisablesRouting(t *testing.T) {
	var logs bytes.Buffer
	h := newHarnessProjects(t, []string{"cake"}, func(d *state.Data) {
		d.BotID = 9
		d.BotUsername = "fixture_bot"
		d.Topics = map[string]int64{"cake": 101}
	}, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Telegram.(*fakeTelegram).info.HasTopicsEnabled = false
		b.Logger = log.New(&logs, "", 0)
	})
	h.tg.updates <- []telegram.Update{inTopic(1, 101, "unbound")}
	h.delivered(t, "Choose a project for this message.")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.topicBot != "" || h.b.topicProject(101) != "" {
		t.Fatalf("topic routing stayed enabled: %q", h.b.topicBot)
	}
	if len(h.tg.created) != 0 {
		t.Fatalf("created topics while unsupported: %v", h.tg.created)
	}
	if h.b.Store.Data.BotUsername != "" {
		t.Fatalf("cached identity was kept: %q", h.b.Store.Data.BotUsername)
	}
	if !strings.Contains(logs.String(), "has_topics_enabled=false") {
		t.Fatalf("missing definitive topic log: %q", logs.String())
	}
}

func TestInvalidBotIdentityFailsClosed(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake"}, func(d *state.Data) {
		d.BotID = 9
		d.BotUsername = "fixture_bot"
		d.Topics = map[string]int64{"cake": 101}
	}, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Telegram.(*fakeTelegram).getMeErr = telegram.NewAPIError(401, 0)
		b.topicRetry = func(int) time.Duration { return 0 }
	})
	waitClosed(t, h.done)
	if h.err == nil || !strings.Contains(h.err.Error(), "401") || !strings.Contains(h.err.Error(), "bot token") {
		t.Fatalf("identity error = %v", h.err)
	}
	if h.b.topicBot != "" {
		t.Fatalf("topic routing stayed enabled: %q", h.b.topicBot)
	}
}

func TestReactionFallbackAndPinnedSwitch(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, func(b *Bridge) { b.Telegram.(*fakeTelegram).reactionErr = errors.New("unsupported") })
	directory := h.delivered(t, "Current project · cake")
	if receive(t, h.tg.pins) != directory.ID {
		t.Fatal("wrong pinned message")
	}
	h.tg.updates <- []telegram.Update{callbackUpdate(1, directory.ID, buttonData(t, directory, "Switch project"))}
	picker := h.delivered(t, "Tap a project")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, buttonData(t, picker, "cake-repl"))}
	edit := receive(t, h.tg.edits)
	if edit.ID != directory.ID || edit.Text != "Current project · cake-repl" {
		t.Fatal(edit)
	}
	h.tg.updates <- []telegram.Update{update(3, "test fallback")}
	c := receive(t, h.r.calls)
	receipt := h.delivered(t, "cake-repl · Received.")
	if receipt.ReplyToMessageID != 3 {
		t.Fatal(receipt)
	}
	c.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
	assertNoCalls(t, h)
}

func TestResendAfterRebindingDeletedTopic(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.BotID = 9
		d.Topics = map[string]int64{"cake": 101, "cake-repl": 102}
		d.FailedReplies = []state.Reply{{ChatID: testOwner, Project: "cake-repl", ThreadID: 102, ReplyToMessageID: 17, Text: "saved output"}}
	}, "", nil, topicMode)
	h.tg.updates <- []telegram.Update{inTopic(1, 103, "/bind cake-repl")}
	h.sent(t, "Bound this topic")
	next := restartBridge(t, h)
	next.tg.updates <- []telegram.Update{update(2, "/resend")}
	next.sentAll(t, "Resending Telegram replies for cake-repl", "may appear twice")
	resent := next.delivered(t, "saved output")
	if resent.ThreadID != 103 || resent.ReplyToMessageID != 0 {
		t.Fatal(resent)
	}
	next.stop(t)
	assertNoCalls(t, next)
}

package bridge

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisennis/cake-telegram/internal/compact"
	"github.com/travisennis/cake-telegram/internal/config"
	"github.com/travisennis/cake-telegram/internal/runner"
	"github.com/travisennis/cake-telegram/internal/state"
	"github.com/travisennis/cake-telegram/internal/telegram"
)

const testOwner int64 = 123

type fakeTelegram struct {
	updates  chan []telegram.Update
	offsets  chan int64
	sent     chan string
	failText string
}

func (f *fakeTelegram) GetUpdates(ctx context.Context, offset int64) ([]telegram.Update, error) {
	select {
	case f.offsets <- offset:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case u := <-f.updates:
		return u, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (f *fakeTelegram) SendMessage(ctx context.Context, _ int64, text string) error {
	select {
	case f.sent <- text:
	case <-ctx.Done():
		return ctx.Err()
	}
	if text == f.failText {
		return errors.New("fixture delivery failure")
	}
	return nil
}

type runCall struct {
	ctx             context.Context
	dir, id, prompt string
	session         func(string) error
	finish          chan runner.Result
	canceled        chan struct{}
	cleaned         chan struct{}
}
type fakeRunner struct {
	calls       chan *runCall
	cleanupGate <-chan struct{}
}

type compactCall struct {
	ctx      context.Context
	opts     compact.Options
	finish   chan compact.Result
	canceled chan struct{}
	cleaned  chan struct{}
}
type fakeCompactor struct {
	calls       chan *compactCall
	cleanupGate <-chan struct{}
}

func (f *fakeCompactor) Compact(ctx context.Context, opts compact.Options) compact.Result {
	c := &compactCall{ctx: ctx, opts: opts, finish: make(chan compact.Result, 1), canceled: make(chan struct{}), cleaned: make(chan struct{})}
	f.calls <- c
	defer close(c.cleaned)
	select {
	case r := <-c.finish:
		return r
	case <-ctx.Done():
		close(c.canceled)
		if f.cleanupGate != nil {
			<-f.cleanupGate
		}
		return compact.Result{ExitCode: 130, Canceled: true, Err: ctx.Err()}
	}
}

func (f *fakeRunner) Run(ctx context.Context, dir, id, prompt string, onSession func(string) error) runner.Result {
	c := &runCall{ctx: ctx, dir: dir, id: id, prompt: prompt, session: onSession, finish: make(chan runner.Result, 1), canceled: make(chan struct{}), cleaned: make(chan struct{})}
	f.calls <- c
	defer close(c.cleaned)
	select {
	case r := <-c.finish:
		return r
	case <-ctx.Done():
		close(c.canceled)
		if f.cleanupGate != nil {
			<-f.cleanupGate
		}
		return runner.Result{SessionID: id, Err: ctx.Err()}
	}
}

type harness struct {
	b      *Bridge
	tg     *fakeTelegram
	r      *fakeRunner
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	path   string
}

func newHarness(t *testing.T, initial func(*state.Data), failText string, gate <-chan struct{}) *harness {
	t.Helper()
	return newHarnessConfigured(t, initial, failText, gate, nil)
}

func newHarnessConfigured(t *testing.T, initial func(*state.Data), failText string, gate <-chan struct{}, configure func(*Bridge)) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if initial != nil {
		initial(&s.Data)
	}
	tg := &fakeTelegram{updates: make(chan []telegram.Update, 10), offsets: make(chan int64, 50), sent: make(chan string, 100), failText: failText}
	r := &fakeRunner{calls: make(chan *runCall, 10), cleanupGate: gate}
	h := &harness{tg: tg, r: r, path: path, done: make(chan struct{})}
	h.b = &Bridge{Config: config.Config{OwnerID: testOwner, DefaultProject: "p", Projects: map[string]string{"p": t.TempDir()}}, Store: s, Telegram: tg, Runner: r, Logger: log.New(io.Discard, "", 0)}
	if configure != nil {
		configure(h.b)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.err = h.b.Run(ctx); close(h.done) }()
	t.Cleanup(func() { h.stop(t); s.Close() })
	return h
}
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fixture event")
		var zero T
		return zero
	}
}
func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for lifecycle event")
	}
}
func (h *harness) stop(t *testing.T) { t.Helper(); h.cancel(); waitClosed(t, h.done) }
func (h *harness) offset(t *testing.T, want int64) {
	t.Helper()
	for {
		if got := receive(t, h.tg.offsets); got == want {
			return
		} else if got > want {
			t.Fatalf("offset %d passed expected %d", got, want)
		}
	}
}
func (h *harness) sent(t *testing.T, want string) {
	t.Helper()
	for {
		if got := receive(t, h.tg.sent); strings.Contains(got, want) {
			return
		}
	}
}
func update(id int64, text string) telegram.Update {
	return telegram.Update{UpdateID: id, Message: &telegram.Message{From: &telegram.User{ID: testOwner}, Chat: telegram.Chat{ID: testOwner, Type: "private"}, Text: text}}
}
func assertNoCalls(t *testing.T, h *harness) {
	t.Helper()
	select {
	case c := <-h.r.calls:
		t.Fatalf("unexpected cake run: %q", c.prompt)
	default:
	}
}

func TestOwnerPrivateAuthorizationAndDuplicateUpdates(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.offset(t, 0)
	stranger := update(1, "stranger")
	stranger.Message.From.ID = 999
	group := update(2, "group")
	group.Message.Chat.Type = "supergroup"
	otherChat := update(3, "other chat")
	otherChat.Message.Chat.ID = 999
	missingUser := update(4, "anonymous")
	missingUser.Message.From = nil
	h.tg.updates <- []telegram.Update{stranger, group, otherChat, missingUser, update(5, "allowed"), update(5, "duplicate")}
	c := receive(t, h.r.calls)
	if c.prompt != "allowed" {
		t.Fatalf("ran %q", c.prompt)
	}
	c.finish <- runner.Result{Text: "completed"}
	h.sent(t, "completed")
	h.offset(t, 6)
	h.tg.updates <- []telegram.Update{update(5, "redelivery")}
	h.offset(t, 6)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
	if h.b.Store.Data.Offset != 6 {
		t.Fatal("duplicate changed durable offset")
	}
}

func TestPromptsAreSerialAndResumePersistedSession(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second")}
	first := receive(t, h.r.calls)
	if first.id != "" || first.prompt != "first" {
		t.Fatalf("first call %+v", first)
	}
	if err := first.session("session-one"); err != nil {
		t.Fatal(err)
	}
	assertNoCalls(t, h)
	first.finish <- runner.Result{SessionID: "session-one", Text: "first result"}
	second := receive(t, h.r.calls)
	if second.id != "session-one" || second.prompt != "second" || second.dir != first.dir {
		t.Fatalf("second call %+v", second)
	}
	second.finish <- runner.Result{SessionID: "session-one", Text: "second result"}
	h.sent(t, "second result")
	h.stop(t)
	if h.b.Store.Data.Sessions["p"] != "session-one" {
		t.Fatal("session not durable")
	}
}

func TestCancelStopsActiveAndClearsQueuedPrompts(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "dependent")}
	c := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(3, "/cancel")}
	waitClosed(t, c.canceled)
	h.sent(t, "Task stopped:")
	h.stop(t)
	assertNoCalls(t, h)
	if len(h.b.Store.Data.Queue) != 0 || h.b.Store.Data.Active != nil {
		t.Fatal("canceled work remains active or queued")
	}
}

func TestRestartNeverReplaysInterruptedWork(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Active = &state.Job{ChatID: testOwner, Project: "p", Prompt: "interrupted"}
		d.Queue = []state.Job{{ChatID: testOwner, Project: "p", Prompt: "dependent"}}
		d.Sessions["p"] = "saved"
	}, "", nil)
	h.offset(t, 0)
	h.sent(t, "restarted during your previous task")
	h.stop(t)
	assertNoCalls(t, h)
	if h.b.Store.Data.Active != nil || len(h.b.Store.Data.Queue) != 0 || h.b.Store.Data.Sessions["p"] != "saved" {
		t.Fatal("restart recovery state incorrect")
	}
}

func TestDeliveryFailureRequiresRetryWithoutRerunningCake(t *testing.T) {
	h := newHarness(t, nil, "final answer", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	c.finish <- runner.Result{Text: "final answer"}
	h.sent(t, "final answer")
	// /status is handled after the failed delivery has been consumed only once
	// that failure appears in its reply. Repeat requests instead of sleeping.
	for id := int64(2); id < 5; id++ {
		h.tg.updates <- []telegram.Update{update(id, "/status")}
		found := false
		for !found {
			text := receive(t, h.tg.sent)
			if strings.HasPrefix(text, "Idle\n") {
				found = true
				if strings.Contains(text, "Failed or uncertain replies: 1") {
					goto failed
				}
			}
		}
	}
	t.Fatal("delivery failure never appeared in status")
failed:
	assertNoCalls(t, h)
	// Retry advances the Telegram reply state, never the cake task queue.
	h.tg.updates <- []telegram.Update{update(100, "/retry")}
	h.sent(t, "final answer")
	h.offset(t, 101)
	h.stop(t)
	assertNoCalls(t, h)
}

func enableCompaction(comp *fakeCompactor) func(*Bridge) {
	return func(b *Bridge) {
		b.Config.CakeBinary = "/usr/local/bin/cake"
		b.Config.Compaction = config.Compaction{Enabled: true, Binary: "cake-compact", ThresholdPercent: 80, KeepTokens: 20000}
		b.Compactor = comp
	}
}

func TestCompactionRunsAfterCleanTurnBeforeNextPrompt(t *testing.T) {
	comp := &fakeCompactor{calls: make(chan *compactCall, 10)}
	h := newHarnessConfigured(t, nil, "", nil, enableCompaction(comp))
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{SessionID: "session-one", Text: "first result"}
	h.sent(t, "first result")

	c := receive(t, comp.calls)
	if c.opts.SessionID != "session-one" || c.opts.Cwd != first.dir || c.opts.Bin != "cake-compact" || c.opts.CakeBin != "/usr/local/bin/cake" {
		t.Fatalf("compaction options = %+v", c.opts)
	}
	if c.opts.ThresholdPercent != 80 || c.opts.KeepTokens != 20000 {
		t.Fatalf("compaction thresholds = %+v", c.opts)
	}
	assertNoCalls(t, h)

	h.tg.updates <- []telegram.Update{update(3, "/status")}
	h.sent(t, "Compacting context in p")

	c.finish <- compact.Result{ExitCode: 0, Document: &compact.Document{
		Compacted:       true,
		InPlace:         true,
		SourceSessionID: "session-one",
		SessionID:       "session-one",
		BeforeTokens:    100000,
		AfterTokens:     20000,
	}}
	h.sent(t, "Context compacted: ~100000 → ~20000 estimated tokens.")

	second := receive(t, h.r.calls)
	if second.id != "session-one" || second.prompt != "second" || second.dir != first.dir {
		t.Fatalf("second call %+v", second)
	}
	second.finish <- runner.Result{SessionID: "session-one", Text: "second result"}
	h.sent(t, "second result")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCompactionFailureWarnsAndUnblocksNextPrompt(t *testing.T) {
	comp := &fakeCompactor{calls: make(chan *compactCall, 10)}
	h := newHarnessConfigured(t, nil, "", nil, enableCompaction(comp))
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{SessionID: "session-one", Text: "first result"}
	c := receive(t, comp.calls)
	c.finish <- compact.Result{ExitCode: 1, Stderr: "checkpoint unavailable"}
	h.sent(t, "Context compaction failed; the conversation is unchanged.")
	second := receive(t, h.r.calls)
	if second.prompt != "second" || second.id != "session-one" {
		t.Fatalf("second call %+v", second)
	}
	second.finish <- runner.Result{SessionID: "session-one", Text: "second result"}
	h.sent(t, "second result")
	h.stop(t)
}

func TestCompactionSkippedAfterFailedTurn(t *testing.T) {
	comp := &fakeCompactor{calls: make(chan *compactCall, 10)}
	h := newHarnessConfigured(t, nil, "", nil, enableCompaction(comp))
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{SessionID: "session-one", Err: errors.New("boom")}
	h.sent(t, "Task stopped: boom")
	h.stop(t)
	select {
	case c := <-comp.calls:
		t.Fatalf("compacted a failed turn: %+v", c.opts)
	default:
	}
}

func TestCancelStopsCompactionAndClearsQueue(t *testing.T) {
	comp := &fakeCompactor{calls: make(chan *compactCall, 10)}
	h := newHarnessConfigured(t, nil, "", nil, enableCompaction(comp))
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "dependent")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{SessionID: "session-one", Text: "first result"}
	c := receive(t, comp.calls)
	h.tg.updates <- []telegram.Update{update(3, "/cancel")}
	waitClosed(t, c.canceled)
	h.sent(t, "Cancellation requested")
	h.stop(t)
	assertNoCalls(t, h)
	if h.b.Store.Data.Active != nil || len(h.b.Store.Data.Queue) != 0 {
		t.Fatal("canceled compaction remains active or queued")
	}
}

func TestShutdownWaitsForCompactorCleanup(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	comp := &fakeCompactor{calls: make(chan *compactCall, 10), cleanupGate: gate}
	h := newHarnessConfigured(t, nil, "", nil, enableCompaction(comp))
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	c.finish <- runner.Result{SessionID: "session-one", Text: "done"}
	cc := receive(t, comp.calls)
	h.cancel()
	waitClosed(t, cc.canceled)
	select {
	case <-h.done:
		t.Fatal("bridge returned before compactor cleanup")
	default:
	}
	release()
	waitClosed(t, h.done)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCompactionNotice(t *testing.T) {
	b := &Bridge{Logger: log.New(io.Discard, "", 0)}
	for _, tc := range []struct {
		name     string
		session  string
		res      compact.Result
		wantText string
	}{
		{name: "noop", session: "s", res: compact.Result{ExitCode: 0, Document: &compact.Document{Compacted: false, Reason: "below threshold"}}, wantText: ""},
		{name: "success", session: "s", res: compact.Result{ExitCode: 0, Document: &compact.Document{Compacted: true, InPlace: true, SourceSessionID: "s", SessionID: "s", BeforeTokens: 10, AfterTokens: 4}}, wantText: "Context compacted: ~10 → ~4 estimated tokens."},
		{name: "failure", session: "s", res: compact.Result{ExitCode: 1}, wantText: "Context compaction failed; the conversation is unchanged."},
		{name: "non in place", session: "s", res: compact.Result{ExitCode: 0, Document: &compact.Document{Compacted: true, InPlace: false, SessionID: "s"}}, wantText: "Context compaction was not applied; the conversation is unchanged."},
		{name: "session moved", session: "s", res: compact.Result{ExitCode: 0, Document: &compact.Document{Compacted: true, InPlace: true, SessionID: "other"}}, wantText: "Context compaction was not applied; the conversation is unchanged."},
		{name: "canceled", session: "s", res: compact.Result{ExitCode: 130, Canceled: true}, wantText: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := b.compactionNotice(tc.session, tc.res); got != tc.wantText {
				t.Fatalf("notice = %q, want %q", got, tc.wantText)
			}
		})
	}
}

func TestFatalSaveFailureWaitsForRunnerCleanup(t *testing.T) {
	gate := make(chan struct{})
	h := newHarness(t, nil, "", gate)
	// Ensure cleanup can always finish, including a failed assertion.
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	// Replacing the destination with a directory deterministically rejects Save.
	if err := os.Remove(h.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.path, 0700); err != nil {
		t.Fatal(err)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	waitClosed(t, c.canceled)
	select {
	case <-h.done:
		t.Fatal("bridge returned before runner cleanup")
	default:
	}
	release()
	waitClosed(t, c.cleaned)
	waitClosed(t, h.done)
	if h.err == nil {
		t.Fatal("expected persistence failure")
	}
}

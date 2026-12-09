package bridge

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisennis/cake-bot/internal/compact"
	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

const testOwner int64 = 123

type sentMessage struct {
	ThreadID         int64
	ID               int64
	ChatID           int64
	ReplyToMessageID int64
	Text             string
	ParseMode        string
	Buttons          [][]telegram.InlineKeyboardButton
}

type answeredCallback struct {
	ID   string
	Text string
}

type chatAction struct {
	ChatID   int64
	ThreadID int64
	Action   string
}

type commandRegistration struct {
	chatID   int64
	commands []telegram.BotCommand
}

type fakeTelegram struct {
	updates        chan []telegram.Update
	offsets        chan int64
	sent           chan string
	delivered      chan sentMessage
	answered       chan answeredCallback
	commands       chan commandRegistration
	chatActions    chan chatAction
	commandErr     error
	updatesErr     error
	info           telegram.BotInfo
	getMeErrs      []error
	getMeErr       error
	getMeCalls     atomic.Int64
	files          map[string]telegram.File
	fileContents   map[string][]byte
	requestedFiles chan string
	getFileErr     error
	downloadErr    error
	createErr      error
	created        []string
	reactions      chan int64
	reactionErr    error
	edits          chan sentMessage
	pins           chan int64
	failText       string
	nextID         atomic.Int64
}

func (f *fakeTelegram) GetUpdates(ctx context.Context, offset int64) ([]telegram.Update, error) {
	select {
	case f.offsets <- offset:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if f.updatesErr != nil {
		return nil, f.updatesErr
	}
	select {
	case u := <-f.updates:
		return u, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (f *fakeTelegram) send(ctx context.Context, chatID int64, text string, replyToMessageID, threadID int64, keyboard [][]telegram.InlineKeyboardButton, parseMode string) ([]telegram.Message, error) {
	id := f.nextID.Add(1)
	message := telegram.Message{MessageID: id, Chat: telegram.Chat{ID: chatID}, Text: text}
	select {
	case f.delivered <- sentMessage{ID: id, ThreadID: threadID, ChatID: chatID, ReplyToMessageID: replyToMessageID, Text: text, ParseMode: parseMode, Buttons: keyboard}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case f.sent <- text:
	case <-ctx.Done():
		return []telegram.Message{message}, ctx.Err()
	}
	if text == f.failText {
		return []telegram.Message{message}, errors.New("fixture delivery failure")
	}
	return []telegram.Message{message}, nil
}

func (f *fakeTelegram) GetFile(ctx context.Context, fileID string) (telegram.File, error) {
	select {
	case f.requestedFiles <- fileID:
	case <-ctx.Done():
		return telegram.File{}, ctx.Err()
	}
	if f.getFileErr != nil {
		return telegram.File{}, f.getFileErr
	}
	file, ok := f.files[fileID]
	if !ok {
		return telegram.File{}, errors.New("fixture file is missing")
	}
	return file, nil
}

func (f *fakeTelegram) DownloadFile(ctx context.Context, filePath string, w io.Writer, limit int64) error {
	if f.downloadErr != nil {
		return f.downloadErr
	}
	data, ok := f.fileContents[filePath]
	if !ok {
		return errors.New("fixture file content is missing")
	}
	if int64(len(data)) > limit {
		return telegram.ErrFileTooLarge
	}
	_, err := w.Write(data)
	return err
}

func (f *fakeTelegram) GetMe(context.Context) (telegram.BotInfo, error) {
	n := int(f.getMeCalls.Add(1))
	if n <= len(f.getMeErrs) {
		return telegram.BotInfo{}, f.getMeErrs[n-1]
	}
	return f.info, f.getMeErr
}
func (f *fakeTelegram) CreateTopic(ctx context.Context, chat int64, name string) (int64, error) {
	f.created = append(f.created, name)
	return int64(100 + len(f.created)), f.createErr
}
func (f *fakeTelegram) SendToThread(ctx context.Context, chat int64, text string, reply, thread int64, keyboard [][]telegram.InlineKeyboardButton, parseMode string) ([]telegram.Message, error) {
	return f.send(ctx, chat, text, reply, thread, keyboard, parseMode)
}
func (f *fakeTelegram) React(ctx context.Context, chat, message int64) error {
	f.reactions <- message
	return f.reactionErr
}
func (f *fakeTelegram) Pin(ctx context.Context, chat, message int64) error {
	f.pins <- message
	return nil
}
func (f *fakeTelegram) Edit(ctx context.Context, chat, message int64, text string, keyboard [][]telegram.InlineKeyboardButton, parseMode string) error {
	f.edits <- sentMessage{ChatID: chat, ID: message, Text: text, ParseMode: parseMode, Buttons: keyboard}
	return nil
}

func (f *fakeTelegram) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	select {
	case f.answered <- answeredCallback{ID: id, Text: text}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeTelegram) SetMyCommands(ctx context.Context, chatID int64, commands []telegram.BotCommand) error {
	select {
	case f.commands <- commandRegistration{chatID: chatID, commands: append([]telegram.BotCommand(nil), commands...)}:
		return f.commandErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeTelegram) SendChatAction(ctx context.Context, chatID, threadID int64, action string) error {
	select {
	case f.chatActions <- chatAction{ChatID: chatID, ThreadID: threadID, Action: action}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type runCall struct {
	ctx             context.Context
	dir, id, prompt string
	session         func(string) error
	message         func(string) error
	tool            func(string) error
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

func (f *fakeRunner) Run(ctx context.Context, dir, id, prompt string, onSession, onMessage, onTool func(string) error) runner.Result {
	c := &runCall{ctx: ctx, dir: dir, id: id, prompt: prompt, session: onSession, message: onMessage, tool: onTool, finish: make(chan runner.Result, 1), canceled: make(chan struct{}), cleaned: make(chan struct{})}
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
	dirs   map[string]string
}

func newHarness(t *testing.T, initial func(*state.Data), failText string, gate <-chan struct{}) *harness {
	t.Helper()
	return newHarnessConfigured(t, initial, failText, gate, nil)
}

func newHarnessConfigured(t *testing.T, initial func(*state.Data), failText string, gate <-chan struct{}, configure func(*Bridge)) *harness {
	t.Helper()
	return newHarnessProjects(t, []string{"p"}, initial, failText, gate, configure)
}

func newHarnessProjects(t *testing.T, projects []string, initial func(*state.Data), failText string, gate <-chan struct{}, configure func(*Bridge)) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if initial != nil {
		initial(&s.Data)
	}
	dirs := make(map[string]string, len(projects))
	for _, name := range projects {
		dirs[name] = t.TempDir()
	}
	tg := &fakeTelegram{updates: make(chan []telegram.Update, 10), offsets: make(chan int64, 50), sent: make(chan string, 100), delivered: make(chan sentMessage, 100), answered: make(chan answeredCallback, 100), commands: make(chan commandRegistration, 10), chatActions: make(chan chatAction, 100), failText: failText, files: map[string]telegram.File{}, fileContents: map[string][]byte{}, requestedFiles: make(chan string, 10)}
	tg.reactions = make(chan int64, 100)
	tg.edits = make(chan sentMessage, 100)
	tg.pins = make(chan int64, 100)
	tg.nextID.Store(1000)
	r := &fakeRunner{calls: make(chan *runCall, 10), cleanupGate: gate}
	h := &harness{tg: tg, r: r, path: path, done: make(chan struct{}), dirs: dirs}
	h.b = &Bridge{Config: config.Config{OwnerID: testOwner, DefaultProject: projects[0], Projects: dirs, StatePath: path, Lanes: config.Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true}, Routing: config.Routing{Reply: true, Prefix: true}}, Store: s, Telegram: tg, Runner: r, Logger: log.New(io.Discard, "", 0)}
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
func (h *harness) sentAll(t *testing.T, wants ...string) string {
	t.Helper()
	for {
		text := receive(t, h.tg.sent)
		matched := true
		for _, want := range wants {
			if !strings.Contains(text, want) {
				matched = false
				break
			}
		}
		if matched {
			return text
		}
	}
}
func (h *harness) delivered(t *testing.T, text string) sentMessage {
	t.Helper()
	for {
		message := receive(t, h.tg.delivered)
		if strings.Contains(message.Text, text) {
			return message
		}
	}
}
func (h *harness) drainChatActions() {
	for {
		select {
		case <-h.tg.chatActions:
		default:
			return
		}
	}
}
func (h *harness) noChatActionsAfter(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case action := <-h.tg.chatActions:
		t.Fatalf("chat action after turn ended: %+v", action)
	case <-time.After(wait):
	}
}

// waitIdle asks for /status until the named lane reports ready. Seeing that
// reply proves the bridge processed the preceding turn result and queued any
// reply it produced ahead of the status reply.
func (h *harness) waitIdle(t *testing.T, lane string) {
	t.Helper()
	for id := int64(100); id < 120; id++ {
		h.tg.updates <- []telegram.Update{update(id, "/status")}
		for {
			text := receive(t, h.tg.sent)
			if !strings.HasPrefix(text, "Current project: ") {
				continue
			}
			if strings.Contains(text, lane+": ready") {
				return
			}
			break
		}
	}
	t.Fatal("lane never became ready")
}
func update(id int64, text string) telegram.Update {
	return telegram.Update{UpdateID: id, Message: &telegram.Message{MessageID: id, From: &telegram.User{ID: testOwner}, Chat: telegram.Chat{ID: testOwner, Type: "private"}, Text: text}}
}
func replyUpdate(id, replyTo int64, text string) telegram.Update {
	u := update(id, text)
	u.Message.ReplyToMessage = &telegram.Message{MessageID: replyTo}
	return u
}
func editUpdate(id, messageID int64, text string) telegram.Update {
	return telegram.Update{UpdateID: id, EditedMessage: &telegram.Message{MessageID: messageID, From: &telegram.User{ID: testOwner}, Chat: telegram.Chat{ID: testOwner, Type: "private"}, Text: text}}
}
func callbackUpdate(id, messageID int64, data string) telegram.Update {
	return telegram.Update{UpdateID: id, CallbackQuery: &telegram.CallbackQuery{
		ID:      "callback-" + data,
		From:    &telegram.User{ID: testOwner},
		Message: &telegram.Message{MessageID: messageID, Chat: telegram.Chat{ID: testOwner, Type: "private"}},
		Data:    data,
	}}
}
func buttonData(t *testing.T, message sentMessage, label string) string {
	t.Helper()
	for _, row := range message.Buttons {
		for _, button := range row {
			if button.Text == label {
				return button.CallbackData
			}
		}
	}
	t.Fatalf("message has no %q button: %#v", label, message.Buttons)
	return ""
}
func disableCoalescing(b *Bridge) {
	b.Config.Lanes.Coalesce = false
}
func contextMismatchResult(sessionID string) runner.Result {
	stderr := "Session context mismatch: context for session " + sessionID + " changed since it was created:\n  agents_files: ./AGENTS.md:old -> ./AGENTS.md:new\nStart a new session for a permanent context change."
	return runner.Result{
		SessionID: sessionID,
		ExitCode:  3,
		Stderr:    stderr,
		Err:       errors.New("cake stream ended without task_complete (stderr: " + stderr + ")"),
	}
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

func TestStartupRegistersPrimaryCommands(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	reg := receive(t, h.tg.commands)
	if reg.chatID != testOwner {
		t.Fatalf("registered in chat %d, want owner %d", reg.chatID, testOwner)
	}
	want := []telegram.BotCommand{
		{Command: "project", Description: "Show or switch the default project"},
		{Command: "new", Description: "Start a fresh conversation after pending work"},
		{Command: "status", Description: "Show project lanes, queues, and delivery failures"},
		{Command: "resume", Description: "Resume a held project and run its queue"},
		{Command: "stop", Description: "Stop a project or all projects and clear queues"},
		{Command: "retry", Description: "Resend failed or uncertain replies"},
		{Command: "help", Description: "Show commands and routing"},
	}
	if !reflect.DeepEqual(reg.commands, want) {
		t.Fatalf("commands = %#v, want %#v", reg.commands, want)
	}
}

func TestCommandMenuRegistrationFailureDoesNotStopPolling(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Telegram.(*fakeTelegram).commandErr = errors.New("fixture command menu failure")
	})
	if reg := receive(t, h.tg.commands); len(reg.commands) == 0 {
		t.Fatal("no commands registered")
	}
	h.offset(t, 0)
}

func TestHelpDocumentsLaneQueueAndCoalescingControls(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/help")}
	text := h.sentAll(t, "/help — this help")
	for _, want := range []string{
		"Consecutive queued tasks run as one turn",
		"/project [name] — show project buttons or set the default project",
		"/switch [name] — alias for /project",
		"/new [project]",
		"/status — current project first, other projects below",
		"/queue — alias for /status",
		"/resume [project|all] — release held lanes and run pending messages (alias /continue)",
		"/stop [project|all] — stop lanes and clear queues; all confirms first (alias /cancel)",
		"With several projects, project replies start with the project name.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("help missing %q:\n%s", want, text)
		}
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
}

func TestPromptsAreSerialAndResumePersistedSession(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	if first.id != "" || first.prompt != "first" {
		t.Fatalf("first call %+v", first)
	}
	if err := first.session("session-one"); err != nil {
		t.Fatal(err)
	}
	h.tg.updates <- []telegram.Update{update(2, "second")}
	h.sent(t, "Task queued.")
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
	h.tg.updates <- []telegram.Update{update(1, "first")}
	c := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "dependent")}
	h.sent(t, "Task queued.")
	h.tg.updates <- []telegram.Update{update(3, "/cancel")}
	waitClosed(t, c.canceled)
	h.sent(t, "Task stopped:")
	h.stop(t)
	assertNoCalls(t, h)
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active != nil || len(lane.Pending) != 0 {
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
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active != nil || !lane.Held || len(lane.Pending) != 1 || lane.Pending[0].Prompt != "dependent" || h.b.Store.Data.Sessions["p"] != "saved" {
		t.Fatalf("restart recovery state incorrect: %#v", h.b.Store.Data)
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
			if strings.HasPrefix(text, "Current project: ") {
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
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "second")}
	h.sent(t, "Task queued.")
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
	h.sent(t, "p: summarizing context")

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
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "second")}
	h.sent(t, "Task queued.")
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

func TestMissingEnvironmentFailureNamesEnvFile(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) { b.EnvPath = "/tmp/cake-bot/env" })
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	first.finish <- runner.Result{Err: errors.New("cake stream ended without task_complete (stderr: Error: Environment variable 'OPENCODE_ZEN_API_TOKEN' is not set)")}
	notice := h.delivered(t, "Task stopped:")
	if !strings.Contains(notice.Text, "/tmp/cake-bot/env") || !strings.Contains(notice.Text, "restart cake-bot") {
		t.Fatalf("notice = %q", notice.Text)
	}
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
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "dependent")}
	h.sent(t, "Task queued.")
	first.finish <- runner.Result{SessionID: "session-one", Text: "first result"}
	c := receive(t, comp.calls)
	h.tg.updates <- []telegram.Update{update(3, "/cancel")}
	waitClosed(t, c.canceled)
	h.sent(t, "Cancellation requested")
	h.stop(t)
	assertNoCalls(t, h)
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active != nil || len(lane.Pending) != 0 {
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

func TestSchedulerCapsConcurrentRunsAndSerializesLanes(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, func(b *Bridge) {
		b.Config.Lanes.MaxConcurrent = 2
		b.Config.Lanes.Coalesce = false
	})
	h.tg.updates <- []telegram.Update{
		update(1, "/project a"),
		update(2, "a1"),
		update(3, "a2"),
		update(4, "/project b"),
		update(5, "b1"),
	}
	first := receive(t, h.r.calls)
	second := receive(t, h.r.calls)
	calls := map[string]*runCall{first.prompt: first, second.prompt: second}
	if calls["a1"] == nil || calls["b1"] == nil || calls["a2"] != nil {
		t.Fatalf("initial runs = %q and %q", first.prompt, second.prompt)
	}
	assertNoCalls(t, h)

	calls["a1"].finish <- runner.Result{Text: "a1 done"}
	h.sent(t, "a1 done")
	a2 := receive(t, h.r.calls)
	if a2.prompt != "a2" || a2.dir != h.dirs["a"] {
		t.Fatalf("third run = %+v", a2)
	}
	calls["b1"].finish <- runner.Result{Text: "b1 done"}
	h.sent(t, "b1 done")
	a2.finish <- runner.Result{Text: "a2 done"}
	h.sent(t, "a2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestReadyLanesAreScheduledRoundRobin(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{
		update(1, "/project a"),
		update(2, "a1"),
		update(3, "a2"),
		update(4, "/project b"),
		update(5, "b1"),
	}
	first := receive(t, h.r.calls)
	if first.prompt != "a1" {
		t.Fatalf("first = %q", first.prompt)
	}
	first.finish <- runner.Result{Text: "a1 done"}
	h.sent(t, "a1 done")

	second := receive(t, h.r.calls)
	if second.prompt != "b1" {
		t.Fatalf("second = %q, want b1 before a2", second.prompt)
	}
	second.finish <- runner.Result{Text: "b1 done"}
	h.sent(t, "b1 done")

	third := receive(t, h.r.calls)
	if third.prompt != "a2" {
		t.Fatalf("third = %q", third.prompt)
	}
	third.finish <- runner.Result{Text: "a2 done"}
	h.sent(t, "a2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestProjectSwitchDoesNotBlockOrMoveQueuedWork(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1"), update(3, "a2")}
	a1 := receive(t, h.r.calls)
	if a1.prompt != "a1" {
		t.Fatalf("first = %q", a1.prompt)
	}
	h.tg.updates <- []telegram.Update{update(4, "/project b")}
	h.sent(t, "Default project set to")
	h.tg.updates <- []telegram.Update{update(5, "b1")}
	h.sent(t, "b · Task queued.")
	h.tg.updates <- []telegram.Update{update(6, "/status")}
	h.sentAll(t, "Current project: b", "a: working, 1 waiting", "b: 1 waiting")
	assertNoCalls(t, h)
	a1.finish <- runner.Result{Text: "a1 done"}
	h.sent(t, "a1 done")
	b1 := receive(t, h.r.calls)
	if b1.prompt != "b1" {
		t.Fatalf("second = %q", b1.prompt)
	}
	b1.finish <- runner.Result{Text: "b1 done"}
	h.sent(t, "b1 done")
	a2 := receive(t, h.r.calls)
	if a2.prompt != "a2" {
		t.Fatalf("third = %q", a2.prompt)
	}
	a2.finish <- runner.Result{Text: "a2 done"}
	h.sent(t, "a2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestProjectPickerInlineKeyboardSwitchesProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/switch")}
	picker := h.delivered(t, "Tap a project to switch")
	if picker.ReplyToMessageID != 1 {
		t.Fatalf("picker reply_to = %d, want 1", picker.ReplyToMessageID)
	}
	if len(picker.Buttons) != 1 || len(picker.Buttons[0]) != 2 {
		t.Fatalf("picker buttons = %#v", picker.Buttons)
	}
	if picker.Buttons[0][0].Text != "a" || picker.Buttons[0][0].CallbackData != "project:a" ||
		picker.Buttons[0][1].Text != "b" || picker.Buttons[0][1].CallbackData != "project:b" {
		t.Fatalf("picker buttons = %#v", picker.Buttons)
	}
	assertNoCalls(t, h)

	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, "project:b")}
	confirmed := h.delivered(t, "Default project set to")
	if confirmed.ReplyToMessageID != picker.ID {
		t.Fatalf("confirmation reply_to = %d, want %d", confirmed.ReplyToMessageID, picker.ID)
	}
	if answer := receive(t, h.tg.answered); answer.ID != "callback-project:b" || answer.Text != "Switched to b." {
		t.Fatalf("callback answer = %#v", answer)
	}
	if h.b.Store.Data.DefaultLane != "b" {
		t.Fatalf("default lane = %q, want b", h.b.Store.Data.DefaultLane)
	}

	h.tg.updates <- []telegram.Update{update(3, "task")}
	c := receive(t, h.r.calls)
	if c.prompt != "task" || c.dir != h.dirs["b"] {
		t.Fatalf("task call = %+v, want project b", c)
	}
	c.finish <- runner.Result{Text: "b done"}
	h.sent(t, "b · b done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestProjectPickerSingleProjectHasNoButtons(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/project")}
	message := h.delivered(t, "Current project: p")
	if len(message.Buttons) != 0 {
		t.Fatalf("single-project picker buttons = %#v", message.Buttons)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestProjectPickerRejectsUnknownAndUnauthorizedCallbacks(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/project")}
	picker := h.delivered(t, "Tap a project to switch")

	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, "project:gone")}
	if answer := receive(t, h.tg.answered); answer.Text != "That project is no longer configured. Use /switch." {
		t.Fatalf("stale callback answer = %#v", answer)
	}
	if h.b.Store.Data.DefaultLane != "a" {
		t.Fatalf("stale callback changed default to %q", h.b.Store.Data.DefaultLane)
	}

	unauthorized := callbackUpdate(3, picker.ID, "project:b")
	unauthorized.CallbackQuery.From.ID = 999
	h.tg.updates <- []telegram.Update{unauthorized}
	if answer := receive(t, h.tg.answered); answer.Text != "Not authorized." {
		t.Fatalf("unauthorized callback answer = %#v", answer)
	}
	if h.b.Store.Data.DefaultLane != "a" {
		t.Fatalf("unauthorized callback changed default to %q", h.b.Store.Data.DefaultLane)
	}

	wrongChat := callbackUpdate(4, picker.ID, "project:b")
	wrongChat.CallbackQuery.Message.Chat.ID = 999
	h.tg.updates <- []telegram.Update{wrongChat}
	if answer := receive(t, h.tg.answered); answer.Text != "Not authorized." {
		t.Fatalf("wrong-chat callback answer = %#v", answer)
	}
	if h.b.Store.Data.DefaultLane != "a" {
		t.Fatalf("wrong-chat callback changed default to %q", h.b.Store.Data.DefaultLane)
	}
	h.offset(t, 5)
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestRouteMessagePrecedenceAndFallbacks(t *testing.T) {
	d := &state.Data{
		DefaultLane: "a",
		ReplyIndex: []state.ReplyEntry{
			{MessageID: 900, Project: "b"},
			{MessageID: 902, Project: "gone"},
		},
	}
	projects := []string{"Cake", "a", "b"}
	both := config.Routing{Reply: true, Prefix: true}
	tests := []struct {
		name    string
		text    string
		replyTo int64
		routing config.Routing
		project string
		prompt  string
	}{
		{name: "default", text: "task", routing: both, project: "a", prompt: "task"},
		{name: "reply beats prefix", text: "Cake: task", replyTo: 900, routing: both, project: "b", prompt: "Cake: task"},
		{name: "unknown reply", text: "task", replyTo: 901, routing: both, project: "", prompt: "task"},
		{name: "removed reply project", text: "task", replyTo: 902, routing: both, project: "", prompt: "task"},
		{name: "prefix case insensitive", text: "cake: fix tests", routing: both, project: "Cake", prompt: "fix tests"},
		{name: "prefix exact", text: "Cake:fix tests", routing: both, project: "Cake", prompt: "fix tests"},
		{name: "prefix empty prompt", text: "cake:", routing: both, project: "Cake", prompt: ""},
		{name: "unknown alias", text: "nope: keep this", routing: both, project: "a", prompt: "nope: keep this"},
		{name: "reply disabled", text: "cake: fix", replyTo: 900, routing: config.Routing{Reply: false, Prefix: true}, project: "Cake", prompt: "fix"},
		{name: "prefix disabled", text: "cake: fix", routing: config.Routing{Reply: true, Prefix: false}, project: "a", prompt: "cake: fix"},
		{name: "both disabled", text: "cake: fix", replyTo: 900, routing: config.Routing{Reply: false, Prefix: false}, project: "a", prompt: "cake: fix"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &telegram.Message{Text: tc.text}
			if tc.replyTo != 0 {
				m.ReplyToMessage = &telegram.Message{MessageID: tc.replyTo}
			}
			d.Lanes = map[string]*state.Lane{}
			for _, n := range projects {
				d.Lanes[n] = &state.Lane{}
			}
			svc := Bridge{Store: &state.Store{Data: *d}, Config: config.Config{Routing: tc.routing, Lanes: config.Lanes{MaxPendingPerProject: 20}}}
			data := &svc.Store.Data
			svc.routeInput(telegram.Update{Message: m, UpdateID: 1}, data, &scheduler{names: projects}, "", "", m.Text, nil)
			if tc.project == "" {
				if len(data.Choices) != 1 {
					t.Fatal("missing destination choice")
				}
				return
			}
			lane := data.Lanes[tc.project]
			if tc.prompt == "" {
				if len(lane.Pending) != 0 {
					t.Fatal("empty task accepted")
				}
				return
			}
			if len(lane.Pending) != 1 || lane.Pending[0].Prompt != tc.prompt || data.DefaultLane != "a" {
				t.Fatalf("wrong route: %+v", data.Lanes)
			}

		})
	}
	if d.DefaultLane != "a" {
		t.Fatalf("router changed default lane to %q", d.DefaultLane)
	}
}

func TestOutgoingRepliesThreadAndRecordProject(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	c.finish <- runner.Result{Text: "final answer"}

	ack := h.delivered(t, "Task queued.")
	if strings.Contains(ack.Text, "p · ") {
		t.Fatalf("single-project ack is labelled: %q", ack.Text)
	}
	if ack.ReplyToMessageID != 1 {
		t.Fatalf("ack reply_to = %d, want 1", ack.ReplyToMessageID)
	}
	final := h.delivered(t, "final answer")
	if strings.Contains(final.Text, "p · ") {
		t.Fatalf("single-project result is labelled: %q", final.Text)
	}
	if final.ReplyToMessageID != 1 {
		t.Fatalf("final reply_to = %d, want 1", final.ReplyToMessageID)
	}
	// A later /status reply is sent only after the final delivery has been
	// recorded and saved by the event loop.
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	h.sent(t, "Current project: p")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	for _, message := range []sentMessage{ack, final} {
		if project, ok := h.b.Store.Data.ReplyProject(message.ID); !ok || project != "p" {
			t.Fatalf("message %d maps to %q %t", message.ID, project, ok)
		}
	}
}

func TestMultiProjectRepliesStartWithDestination(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "a: first")}
	a := receive(t, h.r.calls)
	if a.prompt != "first" || a.dir != h.dirs["a"] {
		t.Fatalf("a call = %+v", a)
	}
	h.sent(t, "a · Task queued.")

	h.tg.updates <- []telegram.Update{update(2, "b: second")}
	h.sent(t, "b · Task queued.")
	a.finish <- runner.Result{Text: "a done"}
	h.sent(t, "a · a done")
	b := receive(t, h.r.calls)
	if b.prompt != "second" || b.dir != h.dirs["b"] {
		t.Fatalf("b call = %+v", b)
	}
	b.finish <- runner.Result{Text: "b done"}
	h.sent(t, "b · b done")

	h.tg.updates <- []telegram.Update{update(3, "/status")}
	status := h.sentAll(t, "Current project: a", "b: ready")
	if strings.HasPrefix(status, "a · ") {
		t.Fatalf("global status was destination-labelled: %q", status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestReplyRoutingUsesRecordedProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "b"}}
	}, "", nil, nil)
	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "follow up")}
	c := receive(t, h.r.calls)
	if c.prompt != "follow up" || c.dir != h.dirs["b"] {
		t.Fatalf("call = %+v, want project b", c)
	}
	h.sent(t, "b · Task queued.")
	c.finish <- runner.Result{Text: "b done"}
	h.sent(t, "b done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "a" {
		t.Fatalf("default lane changed to %q", h.b.Store.Data.DefaultLane)
	}
}

func TestUnresolvedReplyWaitsForDestination(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{replyUpdate(1, 999, "keep this task")}
	picker := h.delivered(t, "Select a destination")
	assertNoCalls(t, h)
	button := buttonData(t, picker, "Send to b")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, button), callbackUpdate(3, picker.ID, button)}
	c := receive(t, h.r.calls)
	if c.dir != h.dirs["b"] || c.prompt != "keep this task" {
		t.Fatal(c)
	}
	c.finish <- runner.Result{Text: "done"}
	h.sent(t, "b · done")
	h.stop(t)
	assertNoCalls(t, h)
}

func TestAliasPrefixRoutesOneMessageAndStripsPrefix(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "B"}, nil, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "b: fix the tests")}
	c := receive(t, h.r.calls)
	if c.prompt != "fix the tests" || c.dir != h.dirs["B"] {
		t.Fatalf("call = %+v, want project B", c)
	}
	h.sent(t, "B · Task queued.")
	c.finish <- runner.Result{Text: "B done"}
	h.sent(t, "B done")

	h.tg.updates <- []telegram.Update{update(2, "nope: keep this")}
	c = receive(t, h.r.calls)
	if c.prompt != "nope: keep this" || c.dir != h.dirs["a"] {
		t.Fatalf("unknown alias call = %+v, want unchanged default", c)
	}
	c.finish <- runner.Result{Text: "a done"}
	h.sent(t, "a done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "a" {
		t.Fatalf("default lane changed to %q", h.b.Store.Data.DefaultLane)
	}
}

func TestRoutingCanBeDisabled(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "b"}}
	}, "", nil, func(b *Bridge) {
		b.Config.Routing = config.Routing{Reply: false, Prefix: false}
	})
	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "b: untouched")}
	c := receive(t, h.r.calls)
	if c.prompt != "b: untouched" || c.dir != h.dirs["a"] {
		t.Fatalf("call = %+v, want default and unstripped", c)
	}
	c.finish <- runner.Result{Text: "a done"}
	h.sent(t, "a done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestNewCommandFollowsReplyRouting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.Sessions["cake"] = "cake-session"
		d.Sessions["cake-repl"] = "repl-session"
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "cake-repl"}}
	}, "", nil, nil)

	h.tg.updates <- []telegram.Update{update(1, "cake work")}
	cake := receive(t, h.r.calls)
	if cake.dir != h.dirs["cake"] || cake.id != "cake-session" {
		t.Fatalf("cake run = %+v", cake)
	}

	// A reply to a recorded cake-repl result retargets /new even though cake is
	// the current project.
	h.tg.updates <- []telegram.Update{replyUpdate(2, 900, "/new")}
	h.sent(t, "cake-repl · Started a fresh conversation.")
	if _, ok := h.b.Store.Data.Sessions["cake-repl"]; ok {
		t.Fatal("reply-routed /new kept the cake-repl session")
	}
	if got := h.b.Store.Data.Sessions["cake"]; got != "cake-session" {
		t.Fatalf("cake session = %q, want untouched", got)
	}
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || lane.Active == nil || lane.Active.Prompt != "cake work" {
		t.Fatalf("cake lane = %#v, want the active turn untouched", lane)
	}
	if lane := h.b.Store.Data.Lanes["cake-repl"]; lane == nil || lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("cake-repl lane = %#v, want idle", lane)
	}

	// Without a reply, /new still uses the current project and queues behind
	// its active turn.
	h.tg.updates <- []telegram.Update{update(3, "/new")}
	h.sent(t, "cake · Queued /new after its pending work.")
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || len(lane.Pending) != 1 || lane.Pending[0].Kind != state.JobNew {
		t.Fatalf("cake lane queue = %#v, want one queued /new", lane)
	}

	cake.finish <- runner.Result{SessionID: "cake-session", Text: "cake done"}
	h.sent(t, "cake · Started a fresh conversation.")
	if _, ok := h.b.Store.Data.Sessions["cake"]; ok {
		t.Fatal("default-routed /new kept the cake session")
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "cake" {
		t.Fatalf("default lane changed to %q", h.b.Store.Data.DefaultLane)
	}
}

func TestResumeCommandsFollowReplyRouting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{
			{MessageID: 900, Project: "cake-repl"},
			{MessageID: 901, Project: "cake"},
		}
		d.Lanes = map[string]*state.Lane{
			"cake": {
				Held:    true,
				Pending: []state.Job{{UpdateIDs: []int64{10}, ChatID: testOwner, Project: "cake", Prompt: "cake pending"}},
			},
			"cake-repl": {
				Held:    true,
				Pending: []state.Job{{UpdateIDs: []int64{11}, ChatID: testOwner, Project: "cake-repl", Prompt: "repl pending"}},
			},
		}
	}, "", nil, nil)

	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "/resume")}
	h.sent(t, "cake-repl · Resumed. Its pending messages will run now.")
	repl := receive(t, h.r.calls)
	if repl.prompt != "repl pending" || repl.dir != h.dirs["cake-repl"] {
		t.Fatalf("repl run = %+v", repl)
	}
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || !lane.Held {
		t.Fatalf("cake lane = %#v, want still held", lane)
	}
	if lane := h.b.Store.Data.Lanes["cake-repl"]; lane == nil || lane.Held || lane.Active == nil || len(lane.Pending) != 0 {
		t.Fatalf("cake-repl lane = %#v, want resumed and running", lane)
	}
	assertNoCalls(t, h)

	// /continue is the compatibility alias and follows the same reply routing.
	h.tg.updates <- []telegram.Update{replyUpdate(2, 901, "/continue")}
	h.sent(t, "cake · Resumed. Its pending messages will run now.")
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || lane.Held || len(lane.Pending) != 1 {
		t.Fatalf("cake lane after /continue = %#v, want released and queued", lane)
	}
	assertNoCalls(t, h)

	repl.finish <- runner.Result{Text: "repl done"}
	h.sent(t, "repl done")
	cake := receive(t, h.r.calls)
	if cake.prompt != "cake pending" || cake.dir != h.dirs["cake"] {
		t.Fatalf("cake run = %+v", cake)
	}
	cake.finish <- runner.Result{Text: "cake done"}
	h.sent(t, "cake done")

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStopCommandsFollowReplyRouting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{
			{MessageID: 900, Project: "cake-repl"},
			{MessageID: 901, Project: "cake"},
		}
	}, "", nil, nil)

	h.tg.updates <- []telegram.Update{update(1, "cake-repl: repl work")}
	repl := receive(t, h.r.calls)
	if repl.dir != h.dirs["cake-repl"] || repl.prompt != "repl work" {
		t.Fatalf("repl run = %+v", repl)
	}
	h.tg.updates <- []telegram.Update{update(2, "cake-repl: repl follow-up")}
	h.sent(t, "cake-repl · Task queued.")
	h.tg.updates <- []telegram.Update{update(3, "cake work")}
	h.sent(t, "cake · Task queued.")

	// /stop replying to a cake-repl result stops only that project.
	h.tg.updates <- []telegram.Update{replyUpdate(4, 900, "/stop")}
	h.sent(t, "cake-repl · Cancellation requested. Cleared")
	waitClosed(t, repl.canceled)
	cake := receive(t, h.r.calls)
	if cake.prompt != "cake work" || cake.dir != h.dirs["cake"] {
		t.Fatalf("cake run = %+v", cake)
	}
	if lane := h.b.Store.Data.Lanes["cake-repl"]; lane == nil || lane.Active != nil || len(lane.Pending) != 0 || lane.Held {
		t.Fatalf("cake-repl lane = %#v, want stopped and cleared", lane)
	}
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || lane.Active == nil || lane.Active.Prompt != "cake work" {
		t.Fatalf("cake lane = %#v, want running untouched", lane)
	}

	// /cancel is the compatibility alias and follows the same reply routing.
	h.tg.updates <- []telegram.Update{update(5, "cake-repl: repl again")}
	h.sent(t, "cake-repl · Task queued.")
	h.tg.updates <- []telegram.Update{replyUpdate(6, 901, "/cancel")}
	h.sent(t, "cake · Cancellation requested. Cleared")
	waitClosed(t, cake.canceled)
	replAgain := receive(t, h.r.calls)
	if replAgain.prompt != "repl again" || replAgain.dir != h.dirs["cake-repl"] {
		t.Fatalf("repl again run = %+v", replAgain)
	}
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("cake lane = %#v, want stopped and cleared", lane)
	}
	replAgain.finish <- runner.Result{Text: "repl again done"}
	h.sent(t, "repl again done")

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestBareStopScopesToCurrentProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, nil)

	h.tg.updates <- []telegram.Update{update(1, "cake-repl: repl work")}
	repl := receive(t, h.r.calls)
	if repl.prompt != "repl work" || repl.dir != h.dirs["cake-repl"] {
		t.Fatalf("repl run = %+v", repl)
	}
	h.tg.updates <- []telegram.Update{update(2, "cake work")}
	h.sent(t, "cake · Task queued.")

	// The default project is cake. A bare /stop clears cake's queue and leaves
	// the running cake-repl turn alone.
	h.tg.updates <- []telegram.Update{update(3, "/stop")}
	h.sent(t, "cake · No active task. Cleared")
	select {
	case <-repl.canceled:
		t.Fatal("bare /stop canceled the non-current project")
	default:
	}
	if lane := h.b.Store.Data.Lanes["cake-repl"]; lane == nil || lane.Active == nil {
		t.Fatalf("cake-repl lane = %#v, want still running", lane)
	}
	if lane := h.b.Store.Data.Lanes["cake"]; lane == nil || len(lane.Pending) != 0 {
		t.Fatalf("cake lane = %#v, want cleared", lane)
	}

	repl.finish <- runner.Result{Text: "repl done"}
	h.sent(t, "repl done")
	assertNoCalls(t, h)

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCommandReplyToRemovedProjectAsksForDestination(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "gone"}}
	}, "", nil, nil)

	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "/stop")}
	h.sent(t, "This reply’s project could not be resolved.")
	assertNoCalls(t, h)
	for _, name := range []string{"cake", "cake-repl"} {
		if lane := h.b.Store.Data.Lanes[name]; lane == nil || lane.Active != nil || len(lane.Pending) != 0 {
			t.Fatalf("lane %s = %#v, want untouched", name, lane)
		}
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCommandReplyRoutingHonorsRoutingSetting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.Sessions["cake"] = "cake-session"
		d.Sessions["cake-repl"] = "repl-session"
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "cake-repl"}}
	}, "", nil, func(b *Bridge) {
		b.Config.Routing = config.Routing{Reply: false, Prefix: true}
	})

	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "/new")}
	h.sent(t, "cake · Started a fresh conversation.")
	if _, ok := h.b.Store.Data.Sessions["cake"]; ok {
		t.Fatal("default-routed /new kept the cake session")
	}
	if got := h.b.Store.Data.Sessions["cake-repl"]; got != "repl-session" {
		t.Fatalf("cake-repl session = %q, want untouched", got)
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestExplicitProjectArgumentBeatsCommandReplyRouting(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.Sessions["cake"] = "cake-session"
		d.Sessions["cake-repl"] = "repl-session"
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "cake-repl"}}
	}, "", nil, nil)

	h.tg.updates <- []telegram.Update{replyUpdate(1, 900, "/new cake")}
	h.sent(t, "cake · Started a fresh conversation.")
	if _, ok := h.b.Store.Data.Sessions["cake"]; ok {
		t.Fatal("explicit /new cake kept the cake session")
	}
	if got := h.b.Store.Data.Sessions["cake-repl"]; got != "repl-session" {
		t.Fatalf("cake-repl session = %q, want untouched", got)
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestNewTargetsOnlyItsLaneAndQueuesBehindPendingWork(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, func(d *state.Data) {
		d.Sessions["a"] = "old-a"
		d.Sessions["b"] = "old-b"
	}, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1")}
	a1 := receive(t, h.r.calls)
	if a1.id != "old-a" {
		t.Fatalf("a1 id = %q", a1.id)
	}

	h.tg.updates <- []telegram.Update{update(3, "/new a"), update(4, "a2")}
	h.sent(t, "a · Queued /new after its pending work.")
	h.tg.updates <- []telegram.Update{update(5, "/queue")}
	h.sentAll(t, "a: working, 2 waiting, next: /new")

	h.tg.updates <- []telegram.Update{update(6, "/new b")}
	h.sent(t, "b · Started a fresh conversation.")
	h.tg.updates <- []telegram.Update{update(7, "/queue")}
	h.sentAll(t, "b: ready")

	a1.finish <- runner.Result{Text: "a1 done"}
	h.sent(t, "a1 done")
	h.sent(t, "a · Started a fresh conversation.")
	a2 := receive(t, h.r.calls)
	if a2.prompt != "a2" || a2.id != "" {
		t.Fatalf("a2 call = %+v, want empty session after /new barrier", a2)
	}
	a2.finish <- runner.Result{Text: "a2 done"}
	h.sent(t, "a2 done")

	h.tg.updates <- []telegram.Update{update(8, "/project b"), update(9, "b task")}
	b := receive(t, h.r.calls)
	if b.prompt != "b task" || b.id != "" {
		t.Fatalf("b call = %+v, want empty session after /new b", b)
	}
	b.finish <- runner.Result{Text: "b done"}
	h.sent(t, "b done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStatusShowsCurrentProjectFirstAndQueueIsAlias(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b", "c"}, func(d *state.Data) {
		d.Lanes = map[string]*state.Lane{
			"c": {
				Held:    true,
				Pending: []state.Job{{UpdateIDs: []int64{90}, ChatID: testOwner, Project: "c", Prompt: "held task"}},
			},
		}
	}, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a task")}
	a := receive(t, h.r.calls)
	if a.prompt != "a task" {
		t.Fatalf("first = %q", a.prompt)
	}
	h.tg.updates <- []telegram.Update{update(3, "/project b"), update(4, "b task")}
	h.sent(t, "b · Task queued.")
	h.tg.updates <- []telegram.Update{update(5, "/status")}
	status := h.sentAll(t,
		"Current project: b",
		"b: 1 waiting, next: b task",
		"Other projects:",
		"a: working",
		"c: paused after an error, 1 waiting, next: held task",
	)
	if !strings.HasPrefix(status, "Current project: b\nb: ") {
		t.Fatalf("current project not first:\n%s", status)
	}
	if strings.Index(status, "b: 1 waiting") > strings.Index(status, "a: working") {
		t.Fatalf("current project not before others:\n%s", status)
	}
	h.tg.updates <- []telegram.Update{update(6, "/queue")}
	queue := h.sentAll(t,
		"Current project: b",
		"b: 1 waiting, next: b task",
		"Other projects:",
		"a: working",
		"c: paused after an error, 1 waiting, next: held task",
	)
	if queue != status {
		t.Fatalf("/queue = %q, want /status = %q", queue, status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTypingAndElapsedStatusDuringTurn(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.typingInterval = 15 * time.Millisecond
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)

	action := receive(t, h.tg.chatActions)
	if action.ChatID != testOwner || action.ThreadID != 0 || action.Action != "typing" {
		t.Fatalf("chat action = %+v", action)
	}
	receive(t, h.tg.chatActions) // live turns refresh typing

	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "p: working", "progress: running for ")
	if strings.Contains(status, "last tool:") {
		t.Fatalf("status invents a tool name:\n%s", status)
	}

	call.finish <- runner.Result{Text: "done"}
	h.delivered(t, "done")
	time.Sleep(2 * h.b.typingEvery())
	h.drainChatActions()
	h.noChatActionsAfter(t, 3*h.b.typingEvery())
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStatusShowsLastToolName(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	receive(t, h.tg.chatActions)
	if call.tool == nil {
		t.Fatal("runner has no tool callback")
	}
	if err := call.tool("Bash"); err != nil {
		t.Fatal(err)
	}

	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.sentAll(t, "Current project: p", "p: working", "last tool: Bash")
	if strings.Contains(status, "arguments") {
		t.Fatalf("status contains tool arguments:\n%s", status)
	}

	call.finish <- runner.Result{Text: "done"}
	h.delivered(t, "done")
	state, err := os.ReadFile(h.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(state), "Bash") {
		t.Fatalf("tool name leaked into state:\n%s", state)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTypingStopsOnShutdown(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.typingInterval = 10 * time.Millisecond
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	receive(t, h.r.calls)
	receive(t, h.tg.chatActions)

	h.cancel()
	waitClosed(t, h.done)
	if h.err != nil {
		t.Fatal(h.err)
	}
	time.Sleep(2 * h.b.typingEvery())
	h.drainChatActions()
	h.noChatActionsAfter(t, 3*h.b.typingEvery())
}

func TestTypingStopsOnFailedTurn(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.typingInterval = 10 * time.Millisecond
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	receive(t, h.tg.chatActions)

	call.finish <- runner.Result{Err: errors.New("boom")}
	h.delivered(t, "Task stopped: boom")
	time.Sleep(2 * h.b.typingEvery())
	h.drainChatActions()
	h.noChatActionsAfter(t, 3*h.b.typingEvery())
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestTypingStopsWhenLaneCanceled(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.typingInterval = 10 * time.Millisecond
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	receive(t, h.tg.chatActions)

	h.tg.updates <- []telegram.Update{update(2, "/stop p")}
	waitClosed(t, call.canceled)
	h.sent(t, "Cancellation requested")
	h.waitIdle(t, "p")
	time.Sleep(2 * h.b.typingEvery())
	h.drainChatActions()
	h.noChatActionsAfter(t, 3*h.b.typingEvery())
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestFormatElapsed(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   time.Duration
		want string
	}{
		{"zero", 0, "0s"},
		{"subsecond", 999 * time.Millisecond, "0s"},
		{"seconds", 42 * time.Second, "42s"},
		{"minutes", 2*time.Minute + 14*time.Second, "2m14s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatElapsed(tc.in); got != tc.want {
				t.Fatalf("formatElapsed(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestStatusTruncatesQueuePreview(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first")}
	first := receive(t, h.r.calls)
	long := strings.Repeat("x", 100)
	h.tg.updates <- []telegram.Update{update(2, long)}
	h.sent(t, "Task queued.")
	h.tg.updates <- []telegram.Update{update(3, "/status")}
	status := h.sentAll(t, "Current project: p", "p: working, 1 waiting, next: ")
	if strings.Contains(status, long) {
		t.Fatalf("status contains the full queued prompt:\n%s", status)
	}
	if !strings.Contains(status, strings.Repeat("x", statusPreviewRunes-1)+"…") {
		t.Fatalf("status preview = %q", status)
	}
	first.finish <- runner.Result{Text: "first done"}
	h.sent(t, "first done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestContextMismatchClearsSessionAndCancelRecovers(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Sessions["p"] = "stale"
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "p1")}
	p1 := receive(t, h.r.calls)
	if p1.id != "stale" {
		t.Fatalf("p1 id = %q", p1.id)
	}
	h.tg.updates <- []telegram.Update{update(2, "p2")}
	h.sent(t, "Task queued.")

	p1.finish <- contextMismatchResult("stale")
	h.sentAll(t, "saved session was cleared", "Paused after a failed task")
	if _, ok := h.b.Store.Data.Sessions["p"]; ok {
		t.Fatalf("saved session was not cleared: %#v", h.b.Store.Data.Sessions)
	}

	// /cancel drops pending work and unholds, but the cleared session must
	// make the next task start fresh instead of resuming the rejected ID.
	h.tg.updates <- []telegram.Update{update(3, "/cancel p")}
	h.sent(t, "No active task. Cleared")
	h.tg.updates <- []telegram.Update{update(4, "p3")}
	p3 := receive(t, h.r.calls)
	if p3.id != "" || p3.prompt != "p3" {
		t.Fatalf("p3 call = %+v; want fresh conversation", p3)
	}
	p3.finish <- runner.Result{Text: "p3 done"}
	h.sent(t, "p3 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestContextMismatchContinueRunsQueuedWorkFresh(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Sessions["p"] = "stale"
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "p1")}
	p1 := receive(t, h.r.calls)
	if p1.id != "stale" {
		t.Fatalf("p1 id = %q", p1.id)
	}

	h.tg.updates <- []telegram.Update{update(2, "/new p")}
	h.sent(t, "Queued /new after its pending work.")
	h.tg.updates <- []telegram.Update{update(3, "p2")}
	h.sent(t, "Task queued.")

	p1.finish <- contextMismatchResult("stale")
	h.sentAll(t, "saved session was cleared", "Paused after a failed task")

	h.tg.updates <- []telegram.Update{update(4, "/continue p")}
	h.sent(t, "Resumed. Its pending messages will run now.")
	h.sent(t, "Started a fresh conversation.")
	p2 := receive(t, h.r.calls)
	if p2.id != "" || p2.prompt != "p2" {
		t.Fatalf("p2 call = %+v; want fresh conversation", p2)
	}
	p2.finish <- runner.Result{Text: "p2 done"}
	h.sent(t, "p2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestOtherInputErrorKeepsSavedSession(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Sessions["p"] = "saved"
	}, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "p1")}
	p1 := receive(t, h.r.calls)
	if p1.id != "saved" {
		t.Fatalf("p1 id = %q", p1.id)
	}
	p1.finish <- runner.Result{SessionID: "saved", ExitCode: 3, Stderr: "different input error", Err: errors.New("cake failed")}
	h.sent(t, "Paused after a failed task")
	if got := h.b.Store.Data.Sessions["p"]; got != "saved" {
		t.Fatalf("session after unrelated input error = %q, want saved", got)
	}

	h.tg.updates <- []telegram.Update{update(2, "/cancel p")}
	h.sent(t, "No active task. Cleared")
	h.tg.updates <- []telegram.Update{update(3, "p2")}
	p2 := receive(t, h.r.calls)
	if p2.id != "saved" || p2.prompt != "p2" {
		t.Fatalf("p2 call = %+v; want saved session retained", p2)
	}
	p2.finish <- runner.Result{Text: "p2 done"}
	h.sent(t, "p2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestFailedLaneIsHeldAndKeepsPendingWork(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "p1")}
	p1 := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "p2")}
	h.sent(t, "Task queued.")
	p1.finish <- runner.Result{Err: errors.New("boom")}
	h.sent(t, "Paused after a failed task")
	assertNoCalls(t, h)
	h.tg.updates <- []telegram.Update{update(3, "/status")}
	h.sentAll(t, "p: paused after an error, 1 waiting, next: p2")
	h.tg.updates <- []telegram.Update{update(4, "/queue")}
	h.sentAll(t, "p: paused after an error, 1 waiting, next: p2")
	h.tg.updates <- []telegram.Update{update(5, "/cancel p")}
	h.sent(t, "No active task. Cleared")
	h.tg.updates <- []telegram.Update{update(6, "/queue")}
	h.sentAll(t, "p: ready")
	h.tg.updates <- []telegram.Update{update(7, "p3")}
	p3 := receive(t, h.r.calls)
	if p3.prompt != "p3" {
		t.Fatalf("after cancel = %q", p3.prompt)
	}
	p3.finish <- runner.Result{Text: "p3 done"}
	h.sent(t, "p3 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCancelScopesToOneLaneThenAllLanes(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1"), update(3, "a2")}
	a1 := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(4, "/project b"), update(5, "b1")}
	h.sent(t, "b · Task queued.")
	h.tg.updates <- []telegram.Update{update(6, "/cancel b")}
	h.sent(t, "b · No active task. Cleared")
	h.tg.updates <- []telegram.Update{update(7, "/queue")}
	h.sentAll(t, "Current project: b", "a: working, 1 waiting, next: a2", "b: ready")
	assertNoCalls(t, h)
	select {
	case <-a1.canceled:
		t.Fatal("/cancel b canceled lane a")
	default:
	}

	h.tg.updates <- []telegram.Update{update(8, "/cancel all")}
	prompt := h.delivered(t, "Stop all projects?")
	if !strings.Contains(prompt.Text, "a: working, 1 waiting") {
		t.Fatalf("confirmation does not list affected work:\n%s", prompt.Text)
	}
	buttonData(t, prompt, "Keep working")
	select {
	case <-a1.canceled:
		t.Fatal("/cancel all canceled before confirmation")
	default:
	}
	h.tg.updates <- []telegram.Update{callbackUpdate(9, prompt.ID, buttonData(t, prompt, "Stop all projects"))}
	waitClosed(t, a1.canceled)
	h.sent(t, "Cancellation requested for all lanes")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	for _, name := range []string{"a", "b"} {
		lane := h.b.Store.Data.Lanes[name]
		if lane.Active != nil || len(lane.Pending) != 0 || lane.Held {
			t.Fatalf("lane %s not cleared: %#v", name, lane)
		}
	}
}

func TestStopAllRequiresConfirmationAndKeepWorking(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1"), update(3, "a2")}
	a1 := receive(t, h.r.calls)
	h.sent(t, "a · Task queued.")
	h.tg.updates <- []telegram.Update{update(4, "/project b"), update(5, "b1")}
	h.sent(t, "b · Task queued.")

	h.tg.updates <- []telegram.Update{update(6, "/stop all")}
	prompt := h.delivered(t, "Stop all projects?")
	for _, want := range []string{"a: working, 1 waiting", "b: 1 waiting"} {
		if !strings.Contains(prompt.Text, want) {
			t.Fatalf("confirmation missing %q:\n%s", want, prompt.Text)
		}
	}
	if len(prompt.Buttons) != 1 || len(prompt.Buttons[0]) != 2 {
		t.Fatalf("confirmation buttons = %#v", prompt.Buttons)
	}
	keepData := buttonData(t, prompt, "Keep working")
	stopData := buttonData(t, prompt, "Stop all projects")
	select {
	case <-a1.canceled:
		t.Fatal("/stop all canceled before confirmation")
	default:
	}

	h.tg.updates <- []telegram.Update{callbackUpdate(7, prompt.ID, keepData)}
	h.sent(t, "Kept working. Nothing was stopped.")
	select {
	case <-a1.canceled:
		t.Fatal("Keep working canceled the active task")
	default:
	}
	h.tg.updates <- []telegram.Update{update(8, "/queue")}
	h.sentAll(t, "Current project: b", "a: working, 1 waiting, next: a2", "b: 1 waiting, next: b1")

	h.tg.updates <- []telegram.Update{callbackUpdate(9, prompt.ID, stopData)}
	h.sent(t, "That confirmation expired. Run /stop all again.")
	select {
	case <-a1.canceled:
		t.Fatal("a used confirmation canceled work")
	default:
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStopAllConfirmationRejectsChangedWork(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1")}
	a1 := receive(t, h.r.calls)
	h.sent(t, "a · Task queued.")
	h.tg.updates <- []telegram.Update{update(3, "/stop all")}
	prompt := h.delivered(t, "Stop all projects?")
	if !strings.Contains(prompt.Text, "a: working") {
		t.Fatalf("confirmation does not list active work:\n%s", prompt.Text)
	}

	h.tg.updates <- []telegram.Update{update(4, "late work")}
	h.sent(t, "a · Task queued.")
	h.tg.updates <- []telegram.Update{callbackUpdate(5, prompt.ID, buttonData(t, prompt, "Stop all projects"))}
	h.sent(t, "Work changed since the confirmation was shown. Nothing was stopped.")
	select {
	case <-a1.canceled:
		t.Fatal("stale confirmation canceled active work")
	default:
	}

	h.tg.updates <- []telegram.Update{update(6, "/stop all")}
	fresh := h.delivered(t, "Stop all projects?")
	if !strings.Contains(fresh.Text, "a: working, 1 waiting") {
		t.Fatalf("fresh confirmation does not list queued work:\n%s", fresh.Text)
	}
	confirmData := buttonData(t, fresh, "Stop all projects")
	h.tg.updates <- []telegram.Update{callbackUpdate(7, fresh.ID, confirmData)}
	waitClosed(t, a1.canceled)
	h.sent(t, "Cancellation requested for all lanes")

	h.tg.updates <- []telegram.Update{callbackUpdate(8, fresh.ID, confirmData)}
	h.sent(t, "That confirmation expired. Run /stop all again.")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	for _, name := range []string{"a", "b"} {
		lane := h.b.Store.Data.Lanes[name]
		if lane.Active != nil || len(lane.Pending) != 0 || lane.Held {
			t.Fatalf("lane %s not cleared: %#v", name, lane)
		}
	}
}

func TestStopAllCallbackWithUnknownTokenExpires(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{callbackUpdate(1, 900, "stop-all:c:deadbeef")}
	h.sent(t, "That confirmation expired. Run /stop all again.")
	if got := receive(t, h.tg.answered); got.Text != "Confirmation expired." {
		t.Fatalf("callback answer = %q", got.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMaxPendingIsPerProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, nil, "", nil, func(b *Bridge) {
		b.Config.Lanes.MaxPendingPerProject = 2
	})
	h.tg.updates <- []telegram.Update{update(1, "/project a"), update(2, "a1")}
	a1 := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(3, "a2"), update(4, "a3")}
	h.tg.updates <- []telegram.Update{update(5, "/queue")}
	h.sentAll(t, "Current project: a", "a: working, 2 waiting, next: a2", "b: ready")
	h.tg.updates <- []telegram.Update{update(6, "a4")}
	h.sent(t, "full (2 messages)")
	h.tg.updates <- []telegram.Update{update(7, "/project b"), update(8, "b1")}
	h.sent(t, "b · Task queued.")
	h.tg.updates <- []telegram.Update{update(9, "/queue")}
	h.sentAll(t, "Current project: b", "a: working, 2 waiting, next: a2", "b: 1 waiting, next: b1")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if a1 == nil {
		t.Fatal("missing active call")
	}
}

func TestLegacyQueueMigratesAndRuns(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.Project = "p"
		d.Queue = []state.Job{{UpdateID: 1, ChatID: testOwner, Project: "p", Prompt: "old task"}}
	}, "", nil)
	c := receive(t, h.r.calls)
	if c.prompt != "old task" {
		t.Fatalf("prompt = %q", c.prompt)
	}
	c.finish <- runner.Result{Text: "old done"}
	h.sent(t, "old done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	d := h.b.Store.Data
	if d.Project != "" || d.Queue != nil || d.Active != nil || d.DefaultLane != "p" {
		t.Fatalf("legacy state not migrated: %#v", d)
	}
	lane := d.Lanes["p"]
	if lane.Active != nil || len(lane.Pending) != 0 {
		t.Fatalf("lane = %#v", lane)
	}
}

func TestRestartRecoveryFromLaneState(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.DefaultLane = "p"
		d.Lanes = map[string]*state.Lane{
			"p": {
				Active:  &state.Job{UpdateIDs: []int64{1}, ChatID: testOwner, Project: "p", Prompt: "interrupted"},
				Pending: []state.Job{{UpdateIDs: []int64{2}, ChatID: testOwner, Project: "p", Prompt: "dependent"}},
			},
		}
		d.Sessions["p"] = "saved"
	}, "", nil)
	h.sent(t, "restarted during your previous task")
	h.stop(t)
	assertNoCalls(t, h)
	if h.err != nil {
		t.Fatal(h.err)
	}
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active != nil || !lane.Held || len(lane.Pending) != 1 || lane.Pending[0].Prompt != "dependent" {
		t.Fatalf("restart recovery state = %#v", lane)
	}
}

func TestCancelAllExplicitAlias(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "/cancel all")}
	message := h.delivered(t, "No active task or queued messages. Nothing to stop.")
	if len(message.Buttons) != 0 {
		t.Fatalf("no-work cancellation carried buttons: %#v", message.Buttons)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestShutdownLeavesActiveJobForRestartRecovery(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "dependent")}
	h.sent(t, "Task queued.")
	h.cancel()
	waitClosed(t, h.done)
	if h.err != nil {
		t.Fatal(h.err)
	}
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active == nil || lane.Active.Prompt != "task" || len(lane.Pending) != 1 || lane.Pending[0].Prompt != "dependent" {
		t.Fatalf("shutdown state = %#v", lane)
	}
}

func TestCoalescesConsecutiveQueuedMessagesIntoOneTurn(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second"), update(3, "third")}
	c := receive(t, h.r.calls)
	for _, want := range []string{
		"The following 3 messages were sent in order.",
		"later messages override earlier messages on conflict",
		"1. first",
		"2. second",
		"3. third",
	} {
		if !strings.Contains(c.prompt, want) {
			t.Fatalf("coalesced prompt %q missing %q", c.prompt, want)
		}
	}
	lane := h.b.Store.Data.Lanes["p"]
	if lane.Active == nil || !reflect.DeepEqual(lane.Active.SourceMessageIDs, []int64{1, 2, 3}) || lane.Active.ReplyToMessageID != 3 {
		t.Fatalf("active coalesced job = %#v", lane.Active)
	}
	assertNoCalls(t, h)
	c.finish <- runner.Result{Text: "all done"}
	final := h.delivered(t, "all done")
	if final.ReplyToMessageID != 3 {
		t.Fatalf("final reply_to = %d, want last source 3", final.ReplyToMessageID)
	}
	if !strings.Contains(final.Text, "Handled 3 queued messages as one turn.") {
		t.Fatalf("final text = %q", final.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStreamsEachAssistantMessageAndSkipsDuplicateFinal(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	if c.message == nil {
		t.Fatal("runner has no assistant message callback")
	}
	for _, text := range []string{"step one", "step two"} {
		if err := c.message(text); err != nil {
			t.Fatal(err)
		}
		h.sent(t, text)
	}
	c.finish <- runner.Result{SessionID: "session-one", Text: "step two"}
	h.waitIdle(t, "p")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	count := 0
	for {
		select {
		case message := <-h.tg.delivered:
			if message.Text == "step two" {
				count++
			}
		default:
			if count != 1 {
				t.Fatalf("delivered %d copies of the final message, want 1", count)
			}
			return
		}
	}
}

func TestCoalescedBurstPrefixesFirstAssistantMessage(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second"), update(3, "third")}
	c := receive(t, h.r.calls)
	if c.message == nil {
		t.Fatal("runner has no assistant message callback")
	}
	if err := c.message("step one"); err != nil {
		t.Fatal(err)
	}
	first := h.delivered(t, "step one")
	if first.ReplyToMessageID != 3 {
		t.Fatalf("first reply_to = %d, want last source 3", first.ReplyToMessageID)
	}
	if !strings.Contains(first.Text, "Handled 3 queued messages as one turn.") {
		t.Fatalf("first text = %q", first.Text)
	}
	if err := c.message("step two"); err != nil {
		t.Fatal(err)
	}
	second := h.delivered(t, "step two")
	if strings.Contains(second.Text, "Handled") {
		t.Fatalf("later message repeated the burst notice: %q", second.Text)
	}
	c.finish <- runner.Result{Text: "step two"}
	h.waitIdle(t, "p")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStreamedMessageIsNotRepeatedBeforeTaskError(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "task")}
	c := receive(t, h.r.calls)
	if err := c.message("partial answer"); err != nil {
		t.Fatal(err)
	}
	if streamed := h.delivered(t, "partial answer"); streamed.Text != "partial answer" {
		t.Fatalf("streamed text = %q", streamed.Text)
	}
	c.finish <- runner.Result{Text: "partial answer", Err: errors.New("boom")}
	notice := h.delivered(t, "Task stopped: boom")
	if !strings.HasPrefix(notice.Text, "Task stopped: boom") || strings.Contains(notice.Text, "partial answer") {
		t.Fatalf("notice = %q", notice.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCoalescingStopsAtQueuedCommand(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "/new"), update(3, "second")}
	first := receive(t, h.r.calls)
	if first.prompt != "first" {
		t.Fatalf("first prompt = %q", first.prompt)
	}
	h.sent(t, "Queued /new after its pending work.")
	assertNoCalls(t, h)
	first.finish <- runner.Result{Text: "first done"}
	h.sent(t, "Started a fresh conversation.")
	second := receive(t, h.r.calls)
	if second.prompt != "second" || second.id != "" {
		t.Fatalf("second call = %+v", second)
	}
	second.finish <- runner.Result{Text: "second done"}
	h.sent(t, "second done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestCoalescedGroupRespectsPendingCap(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Lanes.MaxPendingPerProject = 2
	})
	h.tg.updates <- []telegram.Update{update(1, "active")}
	active := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "one"), update(3, "two")}
	h.sent(t, "Task queued.")
	h.tg.updates <- []telegram.Update{update(4, "over cap")}
	h.sent(t, "full (2 messages)")
	h.offset(t, 5)

	active.finish <- runner.Result{Text: "active done"}
	c := receive(t, h.r.calls)
	if strings.Contains(c.prompt, "over cap") || !strings.Contains(c.prompt, "1. one") || !strings.Contains(c.prompt, "2. two") {
		t.Fatalf("coalesced prompt = %q", c.prompt)
	}
	if lane := h.b.Store.Data.Lanes["p"]; len(lane.Pending) != 0 || lane.Active == nil || !reflect.DeepEqual(lane.Active.SourceMessageIDs, []int64{2, 3}) {
		t.Fatalf("lane = %#v", lane)
	}
	c.finish <- runner.Result{Text: "group done"}
	h.sent(t, "group done")
	assertNoCalls(t, h)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestEditQueuedMessageUpdatesCoalescedPrompt(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "active")}
	active := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "first"), update(3, "second")}
	h.sent(t, "Task queued.")
	h.tg.updates <- []telegram.Update{editUpdate(4, 2, "corrected")}
	h.sent(t, "Updated the queued message.")
	if lane := h.b.Store.Data.Lanes["p"]; len(lane.Pending) != 2 || lane.Pending[0].Prompt != "corrected" {
		t.Fatalf("queued jobs after edit = %#v", lane.Pending)
	}

	active.finish <- runner.Result{Text: "active done"}
	c := receive(t, h.r.calls)
	if !strings.Contains(c.prompt, "1. corrected") || !strings.Contains(c.prompt, "2. second") || strings.Contains(c.prompt, "first") {
		t.Fatalf("coalesced prompt = %q", c.prompt)
	}
	c.finish <- runner.Result{Text: "corrected done"}
	h.sent(t, "corrected done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestEditActiveMessageQueuesNewTask(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "original")}
	active := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{editUpdate(2, 1, "revised")}
	h.sent(t, "Edited message queued.")
	if lane := h.b.Store.Data.Lanes["p"]; lane.Active == nil || lane.Active.Prompt != "original" || len(lane.Pending) != 1 || lane.Pending[0].Prompt != "revised" {
		t.Fatalf("lane after active edit = %#v", lane)
	}

	active.finish <- runner.Result{Text: "original done"}
	next := receive(t, h.r.calls)
	if next.prompt != "revised" {
		t.Fatalf("next prompt = %q", next.prompt)
	}
	next.finish <- runner.Result{Text: "revised done"}
	h.sent(t, "revised done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestEditPartOfActiveCoalescedJobQueuesNewTask(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second")}
	active := receive(t, h.r.calls)
	if !strings.Contains(active.prompt, "1. first") || !strings.Contains(active.prompt, "2. second") {
		t.Fatalf("active prompt = %q", active.prompt)
	}
	h.tg.updates <- []telegram.Update{editUpdate(3, 1, "revised first")}
	h.sent(t, "Edited message queued.")
	active.finish <- runner.Result{Text: "group done"}
	next := receive(t, h.r.calls)
	if next.prompt != "revised first" {
		t.Fatalf("edited active part ran as %q", next.prompt)
	}
	next.finish <- runner.Result{Text: "revised done"}
	h.sent(t, "revised done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestContinueReleasesHeldLaneAndRunsPendingWork(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.updates <- []telegram.Update{update(1, "p1")}
	p1 := receive(t, h.r.calls)
	h.tg.updates <- []telegram.Update{update(2, "p2")}
	h.sent(t, "Task queued.")
	p1.finish <- runner.Result{Err: errors.New("boom")}
	h.sent(t, "Use /resume p")
	assertNoCalls(t, h)
	if lane := h.b.Store.Data.Lanes["p"]; !lane.Held || len(lane.Pending) != 1 {
		t.Fatalf("held lane = %#v", lane)
	}

	h.tg.updates <- []telegram.Update{update(3, "/continue")}
	h.sent(t, "Resumed. Its pending messages will run now.")
	p2 := receive(t, h.r.calls)
	if p2.prompt != "p2" {
		t.Fatalf("continued prompt = %q", p2.prompt)
	}
	p2.finish <- runner.Result{Text: "p2 done"}
	h.sent(t, "p2 done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestContinueAllReleasesEveryHeldLane(t *testing.T) {
	h := newHarnessProjects(t, []string{"a", "b"}, func(d *state.Data) {
		d.DefaultLane = "a"
		d.Lanes = map[string]*state.Lane{
			"a": {Held: true},
			"b": {Held: true},
		}
	}, "", nil, nil)
	h.tg.updates <- []telegram.Update{update(1, "/continue all")}
	h.sent(t, "Resumed 2 held lane(s).")
	for _, name := range []string{"a", "b"} {
		if lane := h.b.Store.Data.Lanes[name]; lane == nil || lane.Held {
			t.Fatalf("lane %s still held: %#v", name, lane)
		}
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
}

func TestRestartHoldCanContinueWithoutReplayingActiveJob(t *testing.T) {
	h := newHarness(t, func(d *state.Data) {
		d.DefaultLane = "p"
		d.Lanes = map[string]*state.Lane{
			"p": {
				Active:  &state.Job{UpdateIDs: []int64{1}, ChatID: testOwner, Project: "p", Prompt: "interrupted"},
				Pending: []state.Job{{UpdateIDs: []int64{2}, ChatID: testOwner, Project: "p", Prompt: "dependent"}},
			},
		}
	}, "", nil)
	h.sent(t, "restarted during your previous task")
	h.tg.updates <- []telegram.Update{update(3, "/continue")}
	h.sent(t, "Resumed. Its pending messages will run now.")
	c := receive(t, h.r.calls)
	if c.prompt != "dependent" {
		t.Fatalf("continued prompt = %q", c.prompt)
	}
	c.finish <- runner.Result{Text: "dependent done"}
	h.sent(t, "dependent done")
	h.stop(t)
	assertNoCalls(t, h)
}

func TestCoalesceDisabledRunsEachMessageSeparately(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, disableCoalescing)
	h.tg.updates <- []telegram.Update{update(1, "first"), update(2, "second")}
	first := receive(t, h.r.calls)
	if first.prompt != "first" {
		t.Fatalf("first prompt = %q", first.prompt)
	}
	assertNoCalls(t, h)
	first.finish <- runner.Result{Text: "first done"}
	firstReply := h.delivered(t, "first done")
	if firstReply.ReplyToMessageID != 1 {
		t.Fatalf("first reply_to = %d", firstReply.ReplyToMessageID)
	}
	second := receive(t, h.r.calls)
	if second.prompt != "second" {
		t.Fatalf("second prompt = %q", second.prompt)
	}
	second.finish <- runner.Result{Text: "second done"}
	secondReply := h.delivered(t, "second done")
	if secondReply.ReplyToMessageID != 2 || strings.Contains(secondReply.Text, "Handled") {
		t.Fatalf("second reply = %#v", secondReply)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestStartupRetiresRemovedIdleProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"book-agent"}, func(d *state.Data) {
		d.ProjectPaths = map[string]string{"cake": "/saved/cake"}
		d.DefaultLane = "cake"
		d.Lanes = map[string]*state.Lane{"cake": {}}
		d.Sessions = map[string]string{"cake": "cake-session"}
		d.Topics = map[string]int64{"cake": 101}
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 7, Project: "cake"}, {MessageID: 8, Project: "book-agent"}}
		d.Choices = map[string]state.Choice{"token": {Projects: []string{"cake", "book-agent"}, Snapshots: map[string]string{"cake": "old"}, CreatedAt: time.Now().Unix()}}
	}, "", nil, nil)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	d := &h.b.Store.Data
	if _, ok := d.ProjectPaths["cake"]; ok {
		t.Fatal("removed project path was kept")
	}
	if _, ok := d.Lanes["cake"]; ok {
		t.Fatal("removed project lane was kept")
	}
	if _, ok := d.Sessions["cake"]; ok {
		t.Fatal("removed project session was kept")
	}
	if _, ok := d.Topics["cake"]; ok {
		t.Fatal("removed project topic was kept")
	}
	if d.DefaultLane != "book-agent" {
		t.Fatalf("default lane = %q, want book-agent", d.DefaultLane)
	}
	if d.ProjectPaths["book-agent"] != h.dirs["book-agent"] {
		t.Fatalf("book-agent path = %q, want %q", d.ProjectPaths["book-agent"], h.dirs["book-agent"])
	}
	if d.Lanes["book-agent"] == nil {
		t.Fatal("configured project lane was not created")
	}
	if len(d.ReplyIndex) != 1 || d.ReplyIndex[0].Project != "book-agent" {
		t.Fatalf("reply index = %#v", d.ReplyIndex)
	}
	choice := d.Choices["token"]
	if len(choice.Projects) != 1 || choice.Projects[0] != "book-agent" || choice.Snapshots["cake"] != "" {
		t.Fatalf("choice = %#v", choice)
	}
}

func TestStartupRefusesToRetireProjectWithUnfinishedWork(t *testing.T) {
	h := newHarnessProjects(t, []string{"book-agent"}, func(d *state.Data) {
		d.ProjectPaths = map[string]string{"cake": "/saved/cake"}
		d.Lanes = map[string]*state.Lane{"cake": {Pending: []state.Job{{UpdateIDs: []int64{1}, ChatID: testOwner, Project: "cake", Prompt: "waiting"}}}}
		d.Sessions = map[string]string{"cake": "cake-session"}
	}, "", nil, nil)
	waitClosed(t, h.done)
	if h.err == nil || !strings.Contains(h.err.Error(), "still has 1 queued message(s)") {
		t.Fatalf("startup error = %v", h.err)
	}
	if h.b.Store.Data.ProjectPaths["cake"] != "/saved/cake" {
		t.Fatal("saved project state changed despite startup refusal")
	}
}

func TestStartupRetiresLegacyDefaultForRemovedProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"book-agent"}, func(d *state.Data) {
		d.Project = "cake"
		d.ProjectPaths = map[string]string{"cake": "/saved/cake"}
		d.Sessions = map[string]string{"cake": "cake-session"}
	}, "", nil, nil)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	d := &h.b.Store.Data
	if d.Project != "" {
		t.Fatalf("legacy default = %q, want empty", d.Project)
	}
	if _, ok := d.ProjectPaths["cake"]; ok {
		t.Fatal("removed legacy project path was kept")
	}
	if d.DefaultLane != "book-agent" {
		t.Fatalf("default lane = %q, want book-agent", d.DefaultLane)
	}
}

func TestStartupRetiresRemovedDeliveryState(t *testing.T) {
	h := newHarnessProjects(t, []string{"book-agent"}, func(d *state.Data) {
		d.Outbox = []state.Reply{{ChatID: testOwner, Project: "cake", Text: "stale reply"}}
		d.FailedReplies = []state.Reply{{ChatID: testOwner, Project: "cake", Text: "failed reply"}}
		d.PendingDelivery = &state.Reply{ChatID: testOwner, Project: "cake", Text: "pending reply"}
		d.Receipts = map[string]state.BurstReceipt{"cake": {BurstID: 1, MessageID: 7}}
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 7, Project: "cake"}, {MessageID: 8, Project: "book-agent"}}
		d.Choices = map[string]state.Choice{"choice": {Projects: []string{"cake"}, Snapshots: map[string]string{"cake": "old"}, CreatedAt: time.Now().Unix()}}
	}, "", nil, nil)
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	d := &h.b.Store.Data
	if len(d.Outbox) != 0 || len(d.FailedReplies) != 0 || d.PendingDelivery != nil {
		t.Fatalf("delivery state kept: outbox=%#v failed=%#v pending=%#v", d.Outbox, d.FailedReplies, d.PendingDelivery)
	}
	if _, ok := d.Receipts["cake"]; ok {
		t.Fatal("removed receipt was kept")
	}
	if len(d.ReplyIndex) != 1 || d.ReplyIndex[0].Project != "book-agent" {
		t.Fatalf("reply index = %#v", d.ReplyIndex)
	}
	if _, ok := d.Choices["choice"]; ok {
		t.Fatal("choice for removed project was kept")
	}
}

func TestStartupRefusesLegacyQueuedWorkForRemovedProject(t *testing.T) {
	h := newHarnessProjects(t, []string{"book-agent"}, func(d *state.Data) {
		d.Project = "cake"
		d.Queue = []state.Job{{ChatID: testOwner, Project: "cake", Prompt: "waiting"}}
	}, "", nil, nil)
	waitClosed(t, h.done)
	if h.err == nil || !strings.Contains(h.err.Error(), "queued legacy message") {
		t.Fatalf("startup error = %v", h.err)
	}
}

func TestUpdateDirectoryRetiresSingleProjectPicker(t *testing.T) {
	b := &Bridge{
		Config: config.Config{OwnerID: testOwner, Projects: map[string]string{"cake": "/cake"}, Routing: config.Routing{Topics: "off"}},
		Store:  &state.Store{Data: state.Data{DefaultLane: "cake", DirectoryID: 42}},
	}
	b.updateDirectory(&b.Store.Data)
	if len(b.Store.Data.Outbox) != 1 {
		t.Fatalf("outbox = %#v", b.Store.Data.Outbox)
	}
	reply := b.Store.Data.Outbox[0]
	if !reply.Directory || len(reply.Buttons) != 0 || !strings.Contains(reply.Text, "Current project") {
		t.Fatalf("retired directory reply = %#v", reply)
	}

	b = &Bridge{
		Config: config.Config{OwnerID: testOwner, Projects: map[string]string{"cake": "/cake"}, Routing: config.Routing{Topics: "off"}},
		Store:  &state.Store{Data: state.Data{DefaultLane: "cake"}},
	}
	b.updateDirectory(&b.Store.Data)
	if len(b.Store.Data.Outbox) != 0 {
		t.Fatalf("single-project startup created a directory message: %#v", b.Store.Data.Outbox)
	}
}

func TestStartupRefusesMovedProjectPath(t *testing.T) {
	h := newHarnessProjects(t, []string{"p"}, nil, "", nil, func(b *Bridge) {
		b.Store.Data.ProjectPaths = map[string]string{"p": "/old/path"}
	})
	waitClosed(t, h.done)
	if h.err == nil || !strings.Contains(h.err.Error(), "moved from /old/path") {
		t.Fatalf("startup error = %v", h.err)
	}
}

func TestRetryKeepsFailedRepliesWhenOutboxIsFull(t *testing.T) {
	var logs strings.Builder
	store := &state.Store{Data: state.Data{
		Outbox:        make([]state.Reply, state.OutboxLimit),
		FailedReplies: []state.Reply{{ChatID: testOwner, Text: "saved output"}},
	}}
	b := &Bridge{
		Config: config.Config{
			OwnerID:        testOwner,
			DefaultProject: "p",
			Projects:       map[string]string{"p": t.TempDir()},
			Routing:        config.Routing{Reply: true, Prefix: true},
		},
		Store:  store,
		Logger: log.New(&logs, "", 0),
	}
	b.handle(context.Background(), update(1, "/retry"), &b.Store.Data, &scheduler{names: []string{"p"}})
	if len(b.Store.Data.FailedReplies) != 1 || b.Store.Data.FailedReplies[0].Text != "saved output" {
		t.Fatalf("failed replies = %#v", b.Store.Data.FailedReplies)
	}
	if len(b.Store.Data.Outbox) != state.OutboxLimit {
		t.Fatalf("outbox length = %d", len(b.Store.Data.Outbox))
	}
	if !strings.Contains(logs.String(), "state outbox is full") {
		t.Fatalf("overflow was not logged: %s", logs.String())
	}
}

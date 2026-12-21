package bridge

import (
	"errors"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func findButton(message sentMessage, label string) (telegram.InlineKeyboardButton, bool) {
	for _, row := range message.Buttons {
		for _, button := range row {
			if button.Text == label {
				return button, true
			}
		}
	}
	return telegram.InlineKeyboardButton{}, false
}

func TestTopicRoutingIsAuthoritative(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "cake-repl"}}
	}, "", nil, topicMode)

	h.tg.updates <- []telegram.Update{inTopic(1, 101, "cake-repl: keep prefix")}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] || call.prompt != "cake-repl: keep prefix" {
		t.Fatalf("topic task = %+v, want cake with prefix intact", call)
	}
	call.finish <- runner.Result{Text: "first done"}
	first := h.delivered(t, "first done")
	if first.ThreadID != 101 || strings.Contains(first.Text, "cake · ") {
		t.Fatalf("own-topic result = %+v", first)
	}

	reply := inTopic(2, 101, "reply stays here")
	reply.Message.ReplyToMessage = &telegram.Message{MessageID: 900}
	h.tg.updates <- []telegram.Update{reply}
	call = receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] || call.prompt != "reply stays here" {
		t.Fatalf("reply-routed topic task = %+v, want cake", call)
	}
	call.finish <- runner.Result{Text: "reply done"}
	second := h.delivered(t, "reply done")
	if second.ThreadID != 101 || strings.Contains(second.Text, "cake · ") {
		t.Fatalf("reply-routed result = %+v", second)
	}

	rejections := []struct {
		id   int64
		text string
		want string
	}{
		{3, "/to cake-repl steal work", "Inside a project topic, tasks go to cake."},
		{4, "/new cake-repl", "Inside a project topic, /new applies only to cake."},
		{5, "/stop cake-repl", "Inside a project topic, /stop applies only to cake."},
		{6, "/status cake-repl", "Inside a project topic, /status shows only cake."},
		{7, "/stop all", "Open General for controls that affect all projects."},
	}
	for _, tc := range rejections {
		h.tg.updates <- []telegram.Update{inTopic(tc.id, 101, tc.text)}
		message := h.delivered(t, tc.want)
		if message.ThreadID != 101 {
			t.Fatalf("%q replied in thread %d, want 101", tc.text, message.ThreadID)
		}
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "cake" {
		t.Fatalf("topic commands changed default lane to %q", h.b.Store.Data.DefaultLane)
	}
	if pending := h.b.Store.Data.Lanes["cake-repl"].Pending; len(pending) != 0 {
		t.Fatalf("topic commands redirected work: %#v", pending)
	}
	assertNoCalls(t, h)
}

func TestTopicControlsAreSelfScopedAndOverviewUsesGeneral(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.Sessions["cake"] = "cake-session"
		d.Sessions["cake-repl"] = "repl-session"
	}, "", nil, topicMode)

	h.tg.updates <- []telegram.Update{inTopic(1, 101, "/status")}
	status := h.delivered(t, "cake: ready")
	if status.ThreadID != 101 || strings.Contains(status.Text, "cake-repl") ||
		strings.Contains(status.Text, "Current project") || strings.Contains(status.Text, "Other projects") {
		t.Fatalf("topic status = %+v", status)
	}
	allProjects := buttonData(t, status, "All projects")

	h.tg.updates <- []telegram.Update{inTopic(2, 101, "/new")}
	started := h.delivered(t, "Started a fresh conversation.")
	if started.ThreadID != 101 || strings.HasPrefix(started.Text, "cake · ") {
		t.Fatalf("topic /new = %+v", started)
	}
	h.tg.updates <- []telegram.Update{inTopic(3, 101, "/stop")}
	stopped := h.delivered(t, "No active task. Cleared 0 waiting messages.")
	if stopped.ThreadID != 101 || strings.HasPrefix(stopped.Text, "cake · ") {
		t.Fatalf("topic /stop = %+v", stopped)
	}
	h.tg.updates <- []telegram.Update{inTopic(4, 101, "/queue")}
	if queue := h.delivered(t, "cake: ready"); queue.ThreadID != 101 {
		t.Fatalf("topic /queue = %+v", queue)
	}

	callback := callbackUpdate(5, status.ID, allProjects)
	callback.CallbackQuery.Message.MessageThreadID = 101
	h.tg.updates <- []telegram.Update{callback}
	overview := h.delivered(t, "cake-repl: ready")
	if overview.ThreadID != 0 || strings.Contains(overview.Text, "Current project") ||
		strings.Contains(overview.Text, "Other projects") || !strings.Contains(overview.Text, "cake: ready") {
		t.Fatalf("General overview = %+v", overview)
	}
	if answer := receive(t, h.tg.answered); answer.Text != "Showing all projects in General." {
		t.Fatalf("overview callback answer = %+v", answer)
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if _, ok := h.b.Store.Data.Sessions["cake"]; ok {
		t.Fatal("topic /new kept the cake session")
	}
	if h.b.Store.Data.Sessions["cake-repl"] != "repl-session" {
		t.Fatalf("topic controls changed cake-repl session: %q", h.b.Store.Data.Sessions["cake-repl"])
	}
	assertNoCalls(t, h)
}

func TestGeneralLobbyUsesTopicDirectoryAndFlatStatus(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)

	h.tg.updates <- []telegram.Update{update(1, "/project")}
	directory := h.delivered(t, "Choose a project")
	if directory.ThreadID != 0 || directory.ReplyToMessageID != 1 {
		t.Fatalf("General directory = %+v", directory)
	}
	for label, url := range map[string]string{
		"cake · ready":      "https://t.me/fixture_bot/101",
		"cake-repl · ready": "https://t.me/fixture_bot/102",
	} {
		button, ok := findButton(directory, label)
		if !ok || button.URL != url || button.CallbackData != "" {
			t.Fatalf("directory button %q = %+v, found=%t", label, button, ok)
		}
	}

	h.tg.updates <- []telegram.Update{update(2, "/project cake-repl")}
	directory = h.delivered(t, "Choose a project")
	if directory.ThreadID != 0 || directory.ReplyToMessageID != 2 {
		t.Fatalf("argument directory = %+v", directory)
	}
	h.tg.updates <- []telegram.Update{update(3, "/switch")}
	if switched := h.delivered(t, "Choose a project"); switched.ReplyToMessageID != 3 {
		t.Fatalf("/switch alias = %+v", switched)
	}

	h.tg.updates <- []telegram.Update{update(4, "/status")}
	status := h.delivered(t, "cake-repl: ready")
	if status.ThreadID != 0 || status.ReplyToMessageID != 4 ||
		strings.Contains(status.Text, "Current project") || strings.Contains(status.Text, "Other projects") {
		t.Fatalf("General status = %+v", status)
	}
	if len(status.Buttons) != 0 {
		t.Fatalf("General overview buttons = %#v", status.Buttons)
	}

	for _, tc := range []struct {
		id   int64
		text string
		want string
	}{
		{5, "/new", "Open a project topic to start a fresh conversation."},
		{6, "/new cake", "Open a project topic to start a fresh conversation."},
		{7, "/stop", "Open a project topic to stop that project, or use /stop all to stop every project."},
		{8, "/stop cake", "Open a project topic to stop that project, or use /stop all to stop every project."},
		{9, "/to cake task", "Open a project topic to send a task."},
	} {
		h.tg.updates <- []telegram.Update{update(tc.id, tc.text)}
		if message := h.delivered(t, tc.want); message.ThreadID != 0 {
			t.Fatalf("%s replied in thread %d", tc.text, message.ThreadID)
		}
	}

	h.tg.updates <- []telegram.Update{update(10, "/stop all")}
	if stopped := h.delivered(t, "No active task or queued messages. Nothing to stop."); stopped.ThreadID != 0 {
		t.Fatalf("General /stop all = %+v", stopped)
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "cake" {
		t.Fatalf("General lobby changed default lane to %q", h.b.Store.Data.DefaultLane)
	}
	assertNoCalls(t, h)
}

func TestGeneralInputUsesOneTimePickerWithoutChangingDefault(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Telegram.(*fakeTelegram).reactionErr = errors.New("unsupported")
	})

	h.tg.updates <- []telegram.Update{update(1, "from General")}
	picker := h.delivered(t, "Choose a project for this message.")
	if picker.ThreadID != 0 || picker.ReplyToMessageID != 1 {
		t.Fatalf("General picker = %+v", picker)
	}
	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, buttonData(t, picker, "Send to cake-repl"))}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake-repl"] || call.prompt != "from General" {
		t.Fatalf("selected call = %+v", call)
	}
	receipt := h.delivered(t, "cake-repl · Received.")
	if receipt.ThreadID != 0 || receipt.ReplyToMessageID != 1 {
		t.Fatalf("General receipt = %+v", receipt)
	}
	ack := h.delivered(t, "Task queued.")
	if ack.ThreadID != 102 || strings.Contains(ack.Text, "cake-repl · ") {
		t.Fatalf("topic ack = %+v", ack)
	}
	call.finish <- runner.Result{Text: "lobby done"}
	output := h.delivered(t, "lobby done")
	if output.ThreadID != 102 || strings.Contains(output.Text, "cake-repl · ") {
		t.Fatalf("topic output = %+v", output)
	}

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	if h.b.Store.Data.DefaultLane != "cake" {
		t.Fatalf("General picker changed default lane to %q", h.b.Store.Data.DefaultLane)
	}
	assertNoCalls(t, h)
}

func TestTopicAttachmentStaysInProjectTopic(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FileSize: 5, FilePath: "documents/report.pdf"}
	h.tg.fileContents["documents/report.pdf"] = []byte("hello")
	u := inTopic(1, 101, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileSize: 5}
	u.Message.Caption = "cake-repl: keep caption"
	h.tg.updates <- []telegram.Update{u}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] || !strings.Contains(call.prompt, "cake-repl: keep caption") {
		t.Fatalf("topic attachment call = %+v", call)
	}
	call.finish <- runner.Result{Text: "done"}
	out := h.delivered(t, "done")
	if out.ThreadID != 101 || strings.Contains(out.Text, "cake · ") {
		t.Fatalf("topic attachment output = %+v", out)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
}

func TestGeneralAttachmentUsesOneTimePicker(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FileSize: 5, FilePath: "documents/report.pdf"}
	h.tg.fileContents["documents/report.pdf"] = []byte("hello")
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileSize: 5}
	u.Message.Caption = "from General file"
	h.tg.updates <- []telegram.Update{u}
	picker := h.delivered(t, "Choose a project for this message.")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, buttonData(t, picker, "Send to cake-repl"))}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake-repl"] || !strings.Contains(call.prompt, "from General file") {
		t.Fatalf("General attachment call = %+v", call)
	}
	call.finish <- runner.Result{Text: "done"}
	out := h.delivered(t, "done")
	if out.ThreadID != 102 || strings.Contains(out.Text, "cake-repl · ") {
		t.Fatalf("selected attachment output = %+v", out)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
}

func TestGeneralSingleProjectTopicStillUsesPicker(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake"}, nil, "", nil, topicMode)
	h.tg.updates <- []telegram.Update{update(1, "single project from General")}
	picker := h.delivered(t, "Choose a project for this message.")
	h.tg.updates <- []telegram.Update{callbackUpdate(2, picker.ID, buttonData(t, picker, "Send to cake"))}
	call := receive(t, h.r.calls)
	if call.dir != h.dirs["cake"] || call.prompt != "single project from General" {
		t.Fatalf("selected call = %+v", call)
	}
	call.finish <- runner.Result{Text: "done"}
	h.delivered(t, "done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	assertNoCalls(t, h)
}

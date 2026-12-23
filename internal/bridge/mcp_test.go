package bridge

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func startMCPCall(t *testing.T, h *harness, update telegram.Update, lane, ownerID string, features ...string) *runCall {
	t.Helper()
	h.tg.updates <- []telegram.Update{update}
	call := receive(t, h.r.calls)
	if call.req.Lane != lane {
		t.Fatalf("task routed to lane %q, want %q", call.req.Lane, lane)
	}
	if call.events.OnMCP == nil {
		t.Fatal("runner events have no MCP callback")
	}
	if err := call.events.OnReady(runner.Owner{
		ID:        ownerID,
		SessionID: "session-" + ownerID,
		Protocol:  "cake-serve",
		Version:   1,
		CWD:       h.dirs[lane],
		Features:  features,
	}); err != nil {
		t.Fatal(err)
	}
	return call
}

func mcpStatusEvent(owner, server, stateName, reason, hint string) runner.MCPEvent {
	return runner.MCPEvent{Kind: runner.MCPStatus, Owner: owner, Server: server, State: stateName, Reason: reason, Hint: hint}
}

func assertNoMCPMessage(t *testing.T, h *harness, wait time.Duration) {
	t.Helper()
	select {
	case message := <-h.tg.delivered:
		t.Fatalf("unexpected Telegram message: %+v", message)
	case edit := <-h.tg.edits:
		t.Fatalf("unexpected Telegram edit: %+v", edit)
	case <-time.After(wait):
	}
}

func assertNoMCPReconnectCall(t *testing.T, h *harness, wait time.Duration) {
	t.Helper()
	select {
	case call := <-h.r.reconnectCalls:
		t.Fatalf("unexpected MCP reconnect call: %+v", call)
	case <-time.After(wait):
	}
}

func waitMCPEdit(t *testing.T, h *harness, substr string) sentMessage {
	t.Helper()
	for {
		edit := receive(t, h.tg.edits)
		if strings.Contains(edit.Text, substr) {
			return edit
		}
	}
}

func TestMCPFailureNoticeCoalescesAndReconnectClears(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")

	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	if notice.ThreadID != 101 {
		t.Fatalf("notice thread = %d, want 101", notice.ThreadID)
	}
	for _, want := range []string{"initialize_timeout", "Hint: Run xurl auth login", "/mcp reconnect xapi"} {
		if !strings.Contains(notice.Text, want) {
			t.Fatalf("notice missing %q:\n%s", want, notice.Text)
		}
	}
	button, ok := findButton(notice, "Reconnect xapi")
	if !ok || !strings.HasPrefix(button.CallbackData, "mcp:") {
		t.Fatalf("reconnect button = %+v, found=%t", button, ok)
	}
	assertNoMCPMessage(t, h, 100*time.Millisecond)

	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	assertNoMCPMessage(t, h, 100*time.Millisecond)

	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "connection_lost", ""))
	changed := waitMCPEdit(t, h, "connection_lost")
	if changed.ID != notice.ID || !strings.Contains(changed.Text, `MCP server "xapi" is unavailable (connection_lost).`) {
		t.Fatalf("changed failure edit = %+v", changed)
	}
	if strings.Contains(changed.Text, "xurl") {
		t.Fatalf("edited notice kept the old hint:\n%s", changed.Text)
	}
	if _, ok := findButton(changed, "Reconnect xapi"); !ok {
		t.Fatalf("edited notice lost the reconnect button: %+v", changed.Buttons)
	}

	callback := callbackUpdate(10, notice.ID, button.CallbackData)
	callback.CallbackQuery.Message.MessageThreadID = 101
	h.tg.updates <- []telegram.Update{callback}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-1" {
		t.Fatalf("reconnect call = %+v", reconnect)
	}
	answer := receive(t, h.tg.answered)
	if !strings.Contains(answer.Text, "Reconnecting MCP server") {
		t.Fatalf("callback answer = %+v", answer)
	}
	pending := waitMCPEdit(t, h, "Reconnecting…")
	if pending.ID != notice.ID || len(pending.Buttons) != 0 {
		t.Fatalf("pending edit = %+v", pending)
	}

	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-1", Server: "xapi", State: "ready"})
	resolved := waitMCPEdit(t, h, "available again")
	if resolved.ID != notice.ID || len(resolved.Buttons) != 0 || !strings.Contains(resolved.Text, `MCP server "xapi" is available again.`) {
		t.Fatalf("resolved edit = %+v", resolved)
	}
	reconnect.finish <- nil
	assertNoMCPMessage(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{callbackUpdate(11, notice.ID, button.CallbackData)}
	stale := receive(t, h.tg.answered)
	if !strings.Contains(stale.Text, "no longer available") {
		t.Fatalf("stale callback answer = %+v", stale)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPDeferredReadyAndIdleFailures(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	h.delivered(t, "Task queued.")

	call.events.OnMCP(mcpStatusEvent("owner-1", "later", "deferred", "", ""))
	call.events.OnMCP(mcpStatusEvent("owner-1", "ok", "ready", "", ""))
	assertNoMCPMessage(t, h, 150*time.Millisecond)
	assertNoMCPReconnectCall(t, h, 50*time.Millisecond)

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	call.events.OnMCP(mcpStatusEvent("owner-1", "late", "unavailable", "connection_lost", ""))
	notice := h.delivered(t, `MCP server "late" is unavailable`)
	if notice.ThreadID != 101 || !strings.Contains(notice.Text, "connection_lost") {
		t.Fatalf("idle failure notice = %+v", notice)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPFailedReconnectAndRejectionStayVisible(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	if _, ok := findButton(notice, "Reconnect xapi"); !ok {
		t.Fatalf("notice has no reconnect button: %+v", notice.Buttons)
	}

	h.tg.updates <- []telegram.Update{callbackUpdate(10, notice.ID, buttonData(t, notice, "Reconnect xapi"))}
	reconnect := receive(t, h.r.reconnectCalls)
	waitMCPEdit(t, h, "Reconnecting…")
	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-1", Server: "xapi", State: "unavailable", Reason: "initialize_timeout", Hint: "Run xurl auth login"})
	failed := waitMCPEdit(t, h, "MCP reconnect failed")
	if failed.ID != notice.ID || !strings.Contains(failed.Text, `MCP reconnect failed for "xapi" (initialize_timeout).`) {
		t.Fatalf("failed reconnect edit = %+v", failed)
	}
	if strings.Contains(failed.Text, "Reconnecting…") {
		t.Fatalf("failed reconnect edit still shows progress:\n%s", failed.Text)
	}
	if _, ok := findButton(failed, "Reconnect xapi"); !ok {
		t.Fatalf("failed reconnect edit has no retry button: %+v", failed.Buttons)
	}
	reconnect.finish <- nil

	h.tg.updates <- []telegram.Update{callbackUpdate(11, notice.ID, buttonData(t, failed, "Reconnect xapi"))}
	reconnect = receive(t, h.r.reconnectCalls)
	waitMCPEdit(t, h, "Reconnecting…")
	call.events.OnMCP(runner.MCPEvent{
		Kind:    runner.MCPReconnectRejected,
		Owner:   "owner-1",
		Server:  "xapi",
		Code:    "mcp_reconnect_busy",
		Message: "SECRET raw stderr token=abc",
	})
	rejected := waitMCPEdit(t, h, "Reconnect rejected (mcp_reconnect_busy)")
	if rejected.ID != notice.ID || !strings.Contains(rejected.Text, "already reconnecting") {
		t.Fatalf("rejection edit = %+v", rejected)
	}
	if strings.Contains(rejected.Text, "SECRET") || strings.Contains(rejected.Text, "token=abc") {
		t.Fatalf("rejection edit leaked untrusted text:\n%s", rejected.Text)
	}
	if _, ok := findButton(rejected, "Reconnect xapi"); !ok {
		t.Fatalf("rejection edit has no retry button: %+v", rejected.Buttons)
	}
	reconnect.finish <- nil

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPOlderOwnerExplainsExternalRepair(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-old", "prompt_queue")
	call.events.OnMCP(mcpStatusEvent("owner-old", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	if len(notice.Buttons) != 0 {
		t.Fatalf("older owner notice has buttons: %+v", notice.Buttons)
	}
	for _, want := range []string{"does not support live MCP reconnect", "Repair the server externally", "restart cake-bot"} {
		if !strings.Contains(notice.Text, want) {
			t.Fatalf("older owner notice missing %q:\n%s", want, notice.Text)
		}
	}
	if strings.Contains(notice.Text, "Tap Reconnect") {
		t.Fatalf("older owner notice offered reconnect:\n%s", notice.Text)
	}

	h.tg.updates <- []telegram.Update{inTopic(2, 101, "/mcp reconnect xapi")}
	reply := h.delivered(t, "does not support live MCP reconnect")
	if reply.ThreadID != 101 || !strings.Contains(reply.Text, "Repair the server externally") {
		t.Fatalf("command reply = %+v", reply)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	call.finish <- runner.Result{SessionID: "session-owner-old", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPRecoveryThenNewFailureRejectsOldButton(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	first := h.delivered(t, `MCP server "xapi" is unavailable`)
	oldButton := buttonData(t, first, "Reconnect xapi")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "ready", "", ""))
	waitMCPEdit(t, h, "available again")

	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	second := h.delivered(t, `MCP server "xapi" is unavailable`)
	newButton := buttonData(t, second, "Reconnect xapi")
	if newButton == oldButton {
		t.Fatalf("new failure reused the old reconnect button: %q", newButton)
	}

	h.tg.updates <- []telegram.Update{callbackUpdate(10, first.ID, oldButton)}
	stale := receive(t, h.tg.answered)
	if !strings.Contains(stale.Text, "no longer available") {
		t.Fatalf("old button answer = %+v", stale)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{callbackUpdate(11, second.ID, newButton)}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-1" {
		t.Fatalf("new failure reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	reconnect.finish <- nil

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPTopicRebindMovesNoticeAndInvalidatesOldButton(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	oldNotice := h.delivered(t, `MCP server "xapi" is unavailable`)
	if oldNotice.ThreadID != 101 {
		t.Fatalf("old notice thread = %d, want 101", oldNotice.ThreadID)
	}
	oldButton := buttonData(t, oldNotice, "Reconnect xapi")
	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")

	h.tg.updates <- []telegram.Update{inTopic(2, 103, "/bind cake")}
	bound := h.delivered(t, "Bound this topic to cake.")
	if bound.ThreadID != 103 {
		t.Fatalf("bind reply = %+v", bound)
	}
	cleared := waitMCPEdit(t, h, "project topic changed")
	if cleared.ID != oldNotice.ID || len(cleared.Buttons) != 0 {
		t.Fatalf("old topic clearing edit = %+v", cleared)
	}
	moved := h.delivered(t, `MCP server "xapi" is unavailable`)
	if moved.ThreadID != 103 || moved.ID == oldNotice.ID {
		t.Fatalf("moved notice = %+v", moved)
	}
	newButton := buttonData(t, moved, "Reconnect xapi")
	if newButton == oldButton {
		t.Fatalf("topic rebind reused the old reconnect button: %q", newButton)
	}

	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "connection_lost", ""))
	changed := waitMCPEdit(t, h, "connection_lost")
	if changed.ID != moved.ID {
		t.Fatalf("failure update edited message %d, want moved notice %d", changed.ID, moved.ID)
	}

	h.tg.updates <- []telegram.Update{callbackUpdate(10, oldNotice.ID, oldButton)}
	stale := receive(t, h.tg.answered)
	if !strings.Contains(stale.Text, "no longer available") {
		t.Fatalf("old topic button answer = %+v", stale)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{callbackUpdate(11, moved.ID, newButton)}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-1" {
		t.Fatalf("rebound topic reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	reconnect.finish <- nil

	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPShutdownClearsActiveNotices(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "connection_lost", ""))
	waitMCPEdit(t, h, "connection_lost")

	h.cancel()
	waitClosed(t, h.done)
	if h.err != nil {
		t.Fatal(h.err)
	}
	cleared := waitMCPEdit(t, h, "warning cleared because the session owner ended")
	if cleared.ID != notice.ID || len(cleared.Buttons) != 0 {
		t.Fatalf("shutdown clearing edit = %+v", cleared)
	}
}

func TestMCPOwnerReplacementRejectsStaleButtons(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	oldButton := buttonData(t, notice, "Reconnect xapi")

	if err := call.events.OnReady(runner.Owner{
		ID:        "owner-2",
		SessionID: "session-owner-2",
		Protocol:  "cake-serve",
		Version:   1,
		CWD:       h.dirs["cake"],
		Features:  []string{"mcp_reconnect"},
	}); err != nil {
		t.Fatal(err)
	}
	cleared := waitMCPEdit(t, h, "warning cleared because the session owner ended")
	if cleared.ID != notice.ID || len(cleared.Buttons) != 0 {
		t.Fatalf("replacement clearing edit = %+v", cleared)
	}
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "connection_lost", ""))
	assertNoMCPMessage(t, h, 100*time.Millisecond)

	call.events.OnMCP(mcpStatusEvent("owner-2", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice = h.delivered(t, `MCP server "xapi" is unavailable`)
	newButton := buttonData(t, notice, "Reconnect xapi")
	if newButton == oldButton {
		t.Fatalf("owner replacement reused the stale reconnect button: %q", newButton)
	}

	h.tg.updates <- []telegram.Update{callbackUpdate(10, notice.ID, oldButton)}
	stale := receive(t, h.tg.answered)
	if !strings.Contains(stale.Text, "no longer available") {
		t.Fatalf("stale button answer = %+v", stale)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{callbackUpdate(11, notice.ID, newButton)}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-2" {
		t.Fatalf("new owner reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-2", Server: "xapi", State: "ready"})
	waitMCPEdit(t, h, "available again")
	reconnect.finish <- nil

	call.events.OnMCP(mcpStatusEvent("owner-2", "xapi", "unavailable", "connection_lost", ""))
	latest := h.delivered(t, `MCP server "xapi" is unavailable`)
	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPOwnerRetired, Owner: "owner-2"})
	retired := waitMCPEdit(t, h, "warning cleared because the session owner ended")
	if retired.ID != latest.ID || len(retired.Buttons) != 0 {
		t.Fatalf("retirement clearing edit = %+v", retired)
	}
	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPOwnerRetired, Owner: "owner-1"})
	assertNoMCPMessage(t, h, 100*time.Millisecond)

	call.finish <- runner.Result{SessionID: "session-owner-2", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPNewRetiresOwnerAndClearsNotice(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Runner.(*fakeRunner).retireCalls = make(chan string, 10)
	})
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.tg.updates <- []telegram.Update{inTopic(2, 101, "/new")}
	cleared := waitMCPEdit(t, h, "warning cleared because the session owner ended")
	if cleared.ID != notice.ID || len(cleared.Buttons) != 0 {
		t.Fatalf("/new clearing edit = %+v", cleared)
	}
	if lane := receive(t, h.r.retireCalls); lane != "cake" {
		t.Fatalf("retired lane = %q, want cake", lane)
	}
	started := h.delivered(t, "Started a fresh conversation.")
	if started.ThreadID != 101 {
		t.Fatalf("/new reply = %+v", started)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPCommandRoutesTopicAndRejectsGeneral(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, topicMode)
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	h.delivered(t, `MCP server "xapi" is unavailable`)

	h.tg.updates <- []telegram.Update{inTopic(2, 101, "/mcp reconnect xapi")}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-1" {
		t.Fatalf("topic command reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	reply := h.delivered(t, `Reconnecting MCP server "xapi".`)
	if reply.ThreadID != 101 {
		t.Fatalf("topic command reply = %+v", reply)
	}
	call.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-1", Server: "xapi", State: "ready"})
	waitMCPEdit(t, h, "available again")
	reconnect.finish <- nil

	h.tg.updates <- []telegram.Update{update(3, "/mcp reconnect xapi")}
	general := h.delivered(t, "Open the project topic")
	if general.ThreadID != 0 {
		t.Fatalf("General command reply = %+v", general)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{inTopic(4, 101, "/mcp reconnect bad/name")}
	invalid := h.delivered(t, "Invalid MCP server name.")
	if invalid.ThreadID != 101 {
		t.Fatalf("invalid command reply = %+v", invalid)
	}
	h.tg.updates <- []telegram.Update{inTopic(5, 101, "/mcp reconnect")}
	usage := h.delivered(t, "Usage: /mcp reconnect <server>")
	if usage.ThreadID != 101 {
		t.Fatalf("usage reply = %+v", usage)
	}
	h.tg.updates <- []telegram.Update{inTopic(6, 101, "/mcp reconnect xapi")}
	recovered := h.delivered(t, "not unavailable in this lane")
	if recovered.ThreadID != 101 {
		t.Fatalf("recovered command reply = %+v", recovered)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	h.tg.updates <- []telegram.Update{inTopic(7, 101, "/help")}
	help := h.delivered(t, "/mcp reconnect <server>")
	if help.ThreadID != 101 {
		t.Fatalf("help reply = %+v", help)
	}

	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPCommandRoutesSharedChatDefaultAndReply(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, func(d *state.Data) {
		d.ReplyIndex = []state.ReplyEntry{{MessageID: 900, Project: "cake-repl"}}
	}, "", nil, func(b *Bridge) {
		b.Config.Lanes.MaxConcurrent = 2
	})
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	callCake := startMCPCall(t, h, update(1, "cake: work"), "cake", "owner-cake", "mcp_reconnect")
	callRepl := startMCPCall(t, h, update(2, "cake-repl: work"), "cake-repl", "owner-repl", "mcp_reconnect")

	callCake.events.OnMCP(mcpStatusEvent("owner-cake", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	noticeCake := h.delivered(t, `MCP server "xapi" is unavailable`)
	if noticeCake.ThreadID != 0 || !strings.HasPrefix(noticeCake.Text, "cake · ") {
		t.Fatalf("cake notice = %+v", noticeCake)
	}
	callRepl.events.OnMCP(mcpStatusEvent("owner-repl", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	noticeRepl := h.delivered(t, `MCP server "xapi" is unavailable`)
	if noticeRepl.ThreadID != 0 || !strings.HasPrefix(noticeRepl.Text, "cake-repl · ") {
		t.Fatalf("cake-repl notice = %+v", noticeRepl)
	}

	h.tg.updates <- []telegram.Update{update(3, "/mcp reconnect xapi")}
	reconnect := receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake" || reconnect.server != "xapi" || reconnect.owner != "owner-cake" {
		t.Fatalf("default lane reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	reply := h.delivered(t, `Reconnecting MCP server "xapi".`)
	if !strings.HasPrefix(reply.Text, "cake · ") || reply.ThreadID != 0 {
		t.Fatalf("default lane command reply = %+v", reply)
	}
	callCake.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-cake", Server: "xapi", State: "ready"})
	waitMCPEdit(t, h, "available again")
	reconnect.finish <- nil

	replyCommand := replyUpdate(4, 900, "/mcp reconnect xapi")
	replyCommand.Message.ReplyToMessage = &telegram.Message{MessageID: 900, From: &telegram.User{ID: 999}}
	h.tg.updates <- []telegram.Update{replyCommand}
	reconnect = receive(t, h.r.reconnectCalls)
	if reconnect.lane != "cake-repl" || reconnect.server != "xapi" || reconnect.owner != "owner-repl" {
		t.Fatalf("reply-routed reconnect call = %+v", reconnect)
	}
	waitMCPEdit(t, h, "Reconnecting…")
	reply = h.delivered(t, `Reconnecting MCP server "xapi".`)
	if !strings.HasPrefix(reply.Text, "cake-repl · ") || reply.ThreadID != 0 {
		t.Fatalf("reply-routed command reply = %+v", reply)
	}
	callRepl.events.OnMCP(runner.MCPEvent{Kind: runner.MCPReconnectResult, Owner: "owner-repl", Server: "xapi", State: "ready"})
	waitMCPEdit(t, h, "available again")
	reconnect.finish <- nil

	unknown := replyUpdate(5, 901, "/mcp reconnect xapi")
	unknown.Message.ReplyToMessage = &telegram.Message{MessageID: 901, From: &telegram.User{ID: 999}}
	h.tg.updates <- []telegram.Update{unknown}
	unresolved := h.delivered(t, "could not be resolved")
	if unresolved.ThreadID != 0 {
		t.Fatalf("unresolved reply response = %+v", unresolved)
	}
	assertNoMCPReconnectCall(t, h, 100*time.Millisecond)

	callCake.finish <- runner.Result{SessionID: "session-owner-cake", Text: "cake done"}
	h.delivered(t, "cake done")
	callRepl.finish <- runner.Result{SessionID: "session-owner-repl", Text: "repl done"}
	h.delivered(t, "repl done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestMCPLogsExcludeHintsAndUntrustedText(t *testing.T) {
	var logs bytes.Buffer
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Logger = log.New(&logs, "", 0)
	})
	h.r.reconnectCalls = make(chan *reconnectCall, 10)
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "initialize_timeout", "Run xurl auth login"))
	notice := h.delivered(t, `MCP server "xapi" is unavailable`)
	h.tg.updates <- []telegram.Update{callbackUpdate(10, notice.ID, buttonData(t, notice, "Reconnect xapi"))}
	reconnect := receive(t, h.r.reconnectCalls)
	call.events.OnMCP(runner.MCPEvent{
		Kind:    runner.MCPReconnectRejected,
		Owner:   "owner-1",
		Server:  "xapi",
		Code:    "unknown_mcp_server",
		Message: "SECRET raw stderr token=abc",
	})
	rejected := waitMCPEdit(t, h, "Reconnect rejected (unknown_mcp_server)")
	if strings.Contains(rejected.Text, "SECRET") || strings.Contains(rejected.Text, "token=abc") {
		t.Fatalf("rejection notice leaked untrusted text:\n%s", rejected.Text)
	}
	reconnect.finish <- nil
	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
	text := logs.String()
	for _, want := range []string{"MCP server xapi", "initialize_timeout", "code=unknown_mcp_server"} {
		if !strings.Contains(text, want) {
			t.Fatalf("log missing %q:\n%s", want, text)
		}
	}
	for _, secret := range []string{"xurl", "SECRET", "token=abc", "raw stderr"} {
		if strings.Contains(text, secret) {
			t.Fatalf("log leaked %q:\n%s", secret, text)
		}
	}
}

func TestMCPNoticeEscapesHTML(t *testing.T) {
	h := newHarnessProjects(t, []string{"cake", "cake-repl"}, nil, "", nil, func(b *Bridge) {
		topicMode(b)
		b.Config.Telegram.Format = "html"
	})
	call := startMCPCall(t, h, inTopic(1, 101, "work"), "cake", "owner-1", "mcp_reconnect")
	call.events.OnMCP(mcpStatusEvent("owner-1", "xapi", "unavailable", "bad<reason>&x", "Use <token> & retry"))
	notice := h.delivered(t, "MCP server")
	if notice.ParseMode != "HTML" {
		t.Fatalf("parse mode = %q, want HTML", notice.ParseMode)
	}
	for _, want := range []string{"bad&lt;reason&gt;&amp;x", "Use &lt;token&gt; &amp; retry"} {
		if !strings.Contains(notice.Text, want) {
			t.Fatalf("HTML notice missing %q:\n%s", want, notice.Text)
		}
	}
	if strings.Contains(notice.Text, "<token>") || strings.Contains(notice.Text, "<reason>") {
		t.Fatalf("HTML notice contains unescaped markup:\n%s", notice.Text)
	}
	call.finish <- runner.Result{SessionID: "session-owner-1", Text: "work done"}
	h.delivered(t, "work done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

package bridge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

const (
	mcpStateDeferred    = "deferred"
	mcpStateReady       = "ready"
	mcpStateUnavailable = "unavailable"
	mcpReconnectFeature = "mcp_reconnect"
	mcpCallbackPrefix   = "mcp:"
	mcpNoticeRunes      = 900
	mcpShutdownTimeout  = 10 * time.Second
)

type mcpReconnectRuntime interface {
	ReconnectMCP(ctx context.Context, lane, server, ownerID string) error
}

type mcpServerStatus struct {
	state  string
	reason string
	hint   string
}

type mcpNotice struct {
	server      string
	track       string
	threadID    int64
	messageID   int64
	resolved    bool
	resolveText string
	failed      bool
	rejected    string
	lastText    string
	lastButtons string
}

type laneMCP struct {
	ownerID   string
	ownerSet  bool
	reconnect bool
	servers   map[string]mcpServerStatus
	pending   string
	notices   map[string]*mcpNotice
}

type mcpEvent struct {
	lane  string
	event runner.MCPEvent
	ack   chan struct{}
}

type mcpReconnectDone struct {
	lane   string
	server string
	owner  string
	err    error
}

type mcpNoticeCarry struct {
	failed   bool
	rejected string
}

func (s *scheduler) mcpLane(lane string) *laneMCP {
	if s.mcp == nil {
		s.mcp = make(map[string]*laneMCP)
	}
	lm := s.mcp[lane]
	if lm == nil {
		lm = &laneMCP{}
		s.mcp[lane] = lm
	}
	if lm.servers == nil {
		lm.servers = make(map[string]mcpServerStatus)
	}
	if lm.notices == nil {
		lm.notices = make(map[string]*mcpNotice)
	}
	return lm
}

func (lm *laneMCP) activeNotice(server string) *mcpNotice {
	for _, notice := range lm.notices {
		if notice.server == server && !notice.resolved {
			return notice
		}
	}
	return nil
}

func mcpText(raw string, limit int) string {
	raw = sanitizeFailureNotice(raw)
	raw = strings.Join(strings.Fields(raw), " ")
	return truncateRunes(raw, limit)
}

func mcpAvailableText(server string) string {
	return fmt.Sprintf("MCP server %q is available again.", mcpText(server, 48))
}

func mcpDeferredText(server string) string {
	return fmt.Sprintf("MCP server %q is deferred; the warning was cleared.", mcpText(server, 48))
}

func mcpOwnerEndedText(server string) string {
	return fmt.Sprintf("MCP server %q warning cleared because the session owner ended.", mcpText(server, 48))
}

func mcpTopicMovedText(server string) string {
	return fmt.Sprintf("MCP server %q warning cleared because the project topic changed.", mcpText(server, 48))
}

func mcpRejectionText(code string) string {
	code = mcpText(code, 64)
	if code == "" {
		code = "rejected"
	}
	detail := "the session owner rejected the request"
	switch code {
	case "unknown_mcp_server":
		detail = "this session owner does not track that MCP server"
	case "mcp_server_not_failed":
		detail = "that MCP server is not unavailable"
	case "mcp_reconnect_busy":
		detail = "that MCP server is already reconnecting"
	}
	return fmt.Sprintf("Reconnect rejected (%s): %s.", code, detail)
}

func mcpReconnectErrorText(err error) string {
	switch {
	case errors.Is(err, runner.ErrMCPReconnectUnsupported):
		return "This Cake owner does not support live MCP reconnect. Repair the server externally, then start a fresh owner with /new or restart cake-bot."
	case errors.Is(err, runner.ErrNoOwner), errors.Is(err, runner.ErrOwnerRetired), errors.Is(err, runner.ErrStaleOwner):
		return "The Cake session owner is no longer available. Repair the server externally, then send a task to start a fresh owner."
	case errors.Is(err, runner.ErrMCPReconnectBusy):
		return "An MCP reconnect is already in progress."
	default:
		return "Could not send the reconnect request to the Cake session owner. Repair the server externally if it still fails, then send a new task."
	}
}

func mcpReconnectKey(s *scheduler, ownerID, lane string, notice *mcpNotice) string {
	payload := s.epoch + "|" + ownerID + "|" + lane + "|" + notice.server + "|" + strconv.FormatInt(notice.threadID, 10) + "|" + notice.track
	return mcpCallbackPrefix + fmt.Sprintf("%x", digest(payload))
}

func mcpButtonsKey(buttons [][]state.Button) string {
	var b strings.Builder
	for _, row := range buttons {
		for _, button := range row {
			fmt.Fprintf(&b, "%q=%q;", button.Text, button.CallbackData)
		}
	}
	return b.String()
}

func (b *Bridge) nextMCPTrack(s *scheduler, lane, server string) string {
	s.mcpSeq++
	return fmt.Sprintf("mcp:%s:%s:%d", lane, server, s.mcpSeq)
}

func (b *Bridge) mcpNoticeThread(d *state.Data, lane string) (int64, bool) {
	if b.hasTopics() {
		thread := d.Topics[lane]
		if thread <= 0 {
			return 0, false
		}
		return thread, true
	}
	return 0, true
}

func (b *Bridge) detachMCPNotices(s *scheduler, d *state.Data, lane string, threadID int64) map[string]mcpNoticeCarry {
	lm := s.mcp[lane]
	if lm == nil {
		return nil
	}
	var carry map[string]mcpNoticeCarry
	for track, notice := range lm.notices {
		if notice.threadID == threadID {
			continue
		}
		if !notice.resolved {
			if carry == nil {
				carry = make(map[string]mcpNoticeCarry)
			}
			carry[notice.server] = mcpNoticeCarry{failed: notice.failed, rejected: notice.rejected}
		}
		b.removeMCPOutbox(d, track)
		b.removeMCPFailedReplies(d, track)
		notice.resolved = true
		notice.resolveText = mcpTopicMovedText(notice.server)
		b.updateMCPNotice(s, d, lane, notice)
		delete(lm.notices, track)
	}
	return carry
}

func (b *Bridge) attachMCPNotices(s *scheduler, d *state.Data, lane string, carry map[string]mcpNoticeCarry) {
	lm := s.mcp[lane]
	if lm == nil || len(lm.servers) == 0 {
		return
	}
	thread, ok := b.mcpNoticeThread(d, lane)
	if !ok {
		return
	}
	servers := make([]string, 0, len(lm.servers))
	for server := range lm.servers {
		servers = append(servers, server)
	}
	sort.Strings(servers)
	for _, server := range servers {
		if lm.activeNotice(server) != nil {
			continue
		}
		notice := &mcpNotice{
			server:   server,
			track:    b.nextMCPTrack(s, lane, server),
			threadID: thread,
		}
		if old, ok := carry[server]; ok {
			notice.failed = old.failed
			notice.rejected = old.rejected
		}
		lm.notices[notice.track] = notice
		b.updateMCPNotice(s, d, lane, notice)
	}
}

func (b *Bridge) closeMCPNoticesOnShutdown(s *scheduler, d *state.Data) {
	ctx, cancel := context.WithTimeout(context.Background(), mcpShutdownTimeout)
	defer cancel()
	changed := false
	for _, lane := range s.names {
		lm := s.mcp[lane]
		if lm == nil {
			continue
		}
		var notices []*mcpNotice
		for track, notice := range lm.notices {
			if notice.resolved {
				delete(lm.notices, track)
				continue
			}
			b.removeMCPOutbox(d, track)
			b.removeMCPFailedReplies(d, track)
			notices = append(notices, notice)
		}
		if len(notices) > 0 {
			changed = true
		}
		lm.ownerID = ""
		lm.ownerSet = false
		lm.reconnect = false
		lm.servers = make(map[string]mcpServerStatus)
		lm.pending = ""
		for _, notice := range notices {
			delete(lm.notices, notice.track)
			if notice.messageID <= 0 {
				continue
			}
			notice.resolved = true
			notice.resolveText = mcpOwnerEndedText(notice.server)
			text, buttons := b.mcpNoticeContent(s, lane, lm, notice)
			reply := b.buildMCPNoticeReply(lane, notice, text, buttons, notice.messageID)
			reply.NoticeKey = ""
			if _, err := b.sendReply(ctx, reply); err != nil {
				b.Logger.Printf("could not clear MCP notice for project %s during shutdown: %v", lane, err)
				d.FailedReplies = append(d.FailedReplies, reply)
				changed = true
			}
		}
	}
	if changed {
		if err := b.Store.Save(); err != nil {
			b.Logger.Printf("could not save state after clearing MCP notices: %v", err)
		}
	}
}

func (b *Bridge) buildMCPNoticeReply(lane string, notice *mcpNotice, text string, buttons [][]state.Button, editID int64) state.Reply {
	prefix := b.projectLabel(lane, notice.threadID)
	parseMode := ""
	if b.Config.Telegram.Format == "html" {
		text = telegram.EscapeHTML(text)
		prefix = telegram.EscapeHTML(prefix)
		parseMode = "HTML"
	}
	return state.Reply{
		ChatID:    b.Config.OwnerID,
		ThreadID:  notice.threadID,
		Project:   lane,
		Text:      prefix + text,
		ParseMode: parseMode,
		Buttons:   buttons,
		EditID:    editID,
		NoticeKey: notice.track,
	}
}

func (b *Bridge) mcpNoticeContent(s *scheduler, lane string, lm *laneMCP, notice *mcpNotice) (string, [][]state.Button) {
	if notice.resolved {
		return truncateRunes(notice.resolveText, mcpNoticeRunes), nil
	}
	status := lm.servers[notice.server]
	name := mcpText(notice.server, 48)
	var out strings.Builder
	if notice.failed {
		fmt.Fprintf(&out, "MCP reconnect failed for %q", name)
	} else {
		fmt.Fprintf(&out, "MCP server %q is unavailable", name)
	}
	if reason := mcpText(status.reason, 120); reason != "" {
		fmt.Fprintf(&out, " (%s)", reason)
	}
	out.WriteString(".")
	if hint := mcpText(status.hint, 200); hint != "" {
		out.WriteString("\nHint: " + hint)
	}
	if notice.rejected != "" {
		out.WriteString("\n" + mcpText(notice.rejected, 300))
	}
	if lm.pending == notice.server {
		out.WriteString("\nReconnecting…")
		return truncateRunes(out.String(), mcpNoticeRunes), nil
	}
	validName := runner.ValidMCPServerName(notice.server)
	currentThread := !b.hasTopics() || notice.threadID == b.targetThread(lane)
	if lm.reconnect && validName && currentThread && lm.ownerSet {
		fmt.Fprintf(&out, "\nTap Reconnect below or send /mcp reconnect %s.", notice.server)
		key := mcpReconnectKey(s, lm.ownerID, lane, notice)
		buttons := [][]state.Button{{{Text: "Reconnect " + name, CallbackData: key}}}
		return truncateRunes(out.String(), mcpNoticeRunes), buttons
	}
	switch {
	case !lm.reconnect:
		out.WriteString("\nThis Cake owner does not support live MCP reconnect. Repair the server externally, then start a fresh owner with /new or restart cake-bot.")
	case !validName:
		out.WriteString("\nThis MCP server name cannot be reconnected from Telegram. Repair the server externally and restart the lane.")
	default:
		out.WriteString("\nRepair the server externally, then start a fresh owner with /new or restart cake-bot.")
	}
	return truncateRunes(out.String(), mcpNoticeRunes), nil
}

func (b *Bridge) updateMCPNotice(s *scheduler, d *state.Data, lane string, notice *mcpNotice) {
	lm := s.mcp[lane]
	if lm == nil || notice == nil {
		return
	}
	text, buttons := b.mcpNoticeContent(s, lane, lm, notice)
	reply := b.buildMCPNoticeReply(lane, notice, text, buttons, 0)
	buttonKey := mcpButtonsKey(reply.Buttons)
	if notice.resolved && notice.messageID == 0 {
		if d.PendingDelivery != nil && d.PendingDelivery.NoticeKey == notice.track {
			return
		}
		b.removeMCPOutbox(d, notice.track)
		b.removeMCPFailedReplies(d, notice.track)
		delete(lm.notices, notice.track)
		return
	}
	if notice.resolved {
		reply.EditID = notice.messageID
		b.removeMCPFailedReplies(d, notice.track)
		for i := range d.Outbox {
			if d.Outbox[i].NoticeKey == notice.track && d.Outbox[i].EditID == notice.messageID {
				d.Outbox[i] = reply
				delete(lm.notices, notice.track)
				return
			}
		}
		if err := b.enqueueReply(reply); err != nil {
			return
		}
		delete(lm.notices, notice.track)
		return
	}
	if notice.messageID > 0 {
		if notice.lastText == reply.Text && notice.lastButtons == buttonKey {
			return
		}
		reply.EditID = notice.messageID
		for i := range d.Outbox {
			if d.Outbox[i].NoticeKey == notice.track && d.Outbox[i].EditID == notice.messageID {
				d.Outbox[i] = reply
				notice.lastText, notice.lastButtons = reply.Text, buttonKey
				return
			}
		}
		if err := b.enqueueReply(reply); err != nil {
			return
		}
		notice.lastText, notice.lastButtons = reply.Text, buttonKey
		return
	}
	if d.PendingDelivery != nil && d.PendingDelivery.NoticeKey == notice.track {
		return
	}
	for i := range d.Outbox {
		if d.Outbox[i].NoticeKey == notice.track && d.Outbox[i].EditID == 0 {
			d.Outbox[i] = reply
			notice.lastText, notice.lastButtons = reply.Text, buttonKey
			return
		}
	}
	if notice.lastText == reply.Text && notice.lastButtons == buttonKey {
		return
	}
	if err := b.enqueueReply(reply); err != nil {
		return
	}
	notice.lastText, notice.lastButtons = reply.Text, buttonKey
}

func (b *Bridge) removeMCPOutbox(d *state.Data, track string) {
	kept := d.Outbox[:0]
	for _, reply := range d.Outbox {
		if reply.NoticeKey == track {
			continue
		}
		kept = append(kept, reply)
	}
	d.Outbox = kept
}

func (b *Bridge) removeMCPFailedReplies(d *state.Data, track string) {
	kept := d.FailedReplies[:0]
	for _, reply := range d.FailedReplies {
		if reply.NoticeKey == track {
			continue
		}
		kept = append(kept, reply)
	}
	d.FailedReplies = kept
}

func findMCPNotice(s *scheduler, track string) (string, *mcpNotice) {
	for lane, lm := range s.mcp {
		for _, notice := range lm.notices {
			if notice.track == track {
				return lane, notice
			}
		}
	}
	return "", nil
}

func (b *Bridge) finishMCPDelivery(s *scheduler, d *state.Data, reply state.Reply, got deliveryResult) {
	if reply.NoticeKey == "" {
		return
	}
	lane, notice := findMCPNotice(s, reply.NoticeKey)
	if notice == nil {
		return
	}
	if got.err != nil {
		if notice.resolved && notice.messageID == 0 {
			b.removeMCPFailedReplies(d, notice.track)
			delete(s.mcp[lane].notices, notice.track)
		}
		return
	}
	if len(got.messages) == 0 {
		return
	}
	id := got.messages[0].MessageID
	if id <= 0 {
		return
	}
	if reply.EditID > 0 {
		if id != reply.EditID {
			notice.messageID = id
		}
		return
	}
	notice.messageID = id
	notice.lastText = reply.Text
	notice.lastButtons = mcpButtonsKey(reply.Buttons)
	b.updateMCPNotice(s, d, lane, notice)
}

func (b *Bridge) prepareMCPOwner(s *scheduler, d *state.Data, lane string, info runner.Owner) {
	lm := s.mcpLane(lane)
	if lm.ownerSet && lm.ownerID != info.ID {
		b.clearMCPOwner(s, d, lane, true)
		lm = s.mcpLane(lane)
	}
	lm.ownerID = info.ID
	lm.ownerSet = true
	lm.reconnect = info.HasFeature(mcpReconnectFeature)
}

func (b *Bridge) clearMCPOwner(s *scheduler, d *state.Data, lane string, ownerEnded bool) {
	lm := s.mcp[lane]
	if lm == nil {
		return
	}
	var notices []*mcpNotice
	for _, notice := range lm.notices {
		if notice.resolved {
			continue
		}
		notice.resolved = true
		if ownerEnded {
			notice.resolveText = mcpOwnerEndedText(notice.server)
		} else {
			notice.resolveText = mcpAvailableText(notice.server)
		}
		notices = append(notices, notice)
	}
	lm.ownerID = ""
	lm.ownerSet = false
	lm.reconnect = false
	lm.servers = make(map[string]mcpServerStatus)
	lm.pending = ""
	for _, notice := range notices {
		b.updateMCPNotice(s, d, lane, notice)
	}
}

func (b *Bridge) handleMCPEvent(s *scheduler, d *state.Data, lane string, event runner.MCPEvent) {
	lm := s.mcp[lane]
	switch event.Kind {
	case runner.MCPOwnerRetired:
		if lm == nil || !lm.ownerSet || lm.ownerID != event.Owner {
			return
		}
		b.Logger.Printf("MCP notices cleared for project %s because its session owner retired", lane)
		b.clearMCPOwner(s, d, lane, true)
	case runner.MCPStatus:
		if lm == nil || !lm.ownerSet || lm.ownerID != event.Owner {
			return
		}
		b.applyMCPStatus(s, d, lane, event.Server, event.State, event.Reason, event.Hint, false)
	case runner.MCPReconnectResult:
		if lm == nil || !lm.ownerSet || lm.ownerID != event.Owner {
			return
		}
		if lm.pending == event.Server {
			lm.pending = ""
		}
		b.applyMCPStatus(s, d, lane, event.Server, event.State, event.Reason, event.Hint, true)
	case runner.MCPReconnectRejected:
		if lm == nil || !lm.ownerSet || lm.ownerID != event.Owner {
			return
		}
		server := event.Server
		if server == "" {
			server = lm.pending
		}
		lm.pending = ""
		b.Logger.Printf("MCP reconnect rejected for project %s: code=%s", lane, mcpText(event.Code, 64))
		if notice := lm.activeNotice(server); notice != nil {
			notice.rejected = mcpRejectionText(event.Code)
			b.updateMCPNotice(s, d, lane, notice)
		}
	}
}

func (b *Bridge) applyMCPStatus(s *scheduler, d *state.Data, lane, server, stateName, reason, hint string, fromReconnect bool) {
	server = strings.TrimSpace(server)
	stateName = strings.ToLower(strings.TrimSpace(stateName))
	if server == "" {
		b.Logger.Printf("ignoring MCP status without a server for project %s", lane)
		return
	}
	if !runner.ValidMCPServerName(server) {
		b.Logger.Printf("ignoring MCP status with an invalid server name for project %s", lane)
		return
	}
	lm := s.mcpLane(lane)
	switch stateName {
	case mcpStateReady, mcpStateDeferred:
		_, tracked := lm.servers[server]
		if lm.pending == server {
			lm.pending = ""
		}
		delete(lm.servers, server)
		if notice := lm.activeNotice(server); notice != nil {
			notice.resolved = true
			if stateName == mcpStateDeferred {
				notice.resolveText = mcpDeferredText(server)
			} else {
				notice.resolveText = mcpAvailableText(server)
			}
			b.updateMCPNotice(s, d, lane, notice)
		}
		if tracked || fromReconnect {
			b.Logger.Printf("MCP server %s for project %s is %s", mcpText(server, 48), lane, stateName)
		}
	case mcpStateUnavailable:
		status := mcpServerStatus{
			state:  stateName,
			reason: mcpText(reason, 120),
			hint:   mcpText(hint, 200),
		}
		previous, existed := lm.servers[server]
		if existed && previous == status && !fromReconnect {
			return
		}
		lm.servers[server] = status
		notice := lm.activeNotice(server)
		if notice == nil {
			thread, ok := b.mcpNoticeThread(d, lane)
			if !ok {
				b.Logger.Printf("MCP server %s for project %s is unavailable (reason=%s); no bound topic for notice", mcpText(server, 48), lane, status.reason)
				return
			}
			notice = &mcpNotice{
				server:   server,
				track:    b.nextMCPTrack(s, lane, server),
				threadID: thread,
			}
			lm.notices[notice.track] = notice
		}
		if fromReconnect {
			notice.failed = true
			notice.rejected = ""
		}
		b.Logger.Printf("MCP server %s for project %s is unavailable (reason=%s)", mcpText(server, 48), lane, status.reason)
		b.updateMCPNotice(s, d, lane, notice)
	default:
		b.Logger.Printf("ignoring unknown MCP server state for project %s", lane)
	}
}

func (b *Bridge) startMCPReconnect(ctx context.Context, s *scheduler, d *state.Data, lane, server, ownerID string, threadID int64) (string, bool) {
	if !runner.ValidMCPServerName(server) {
		return "Invalid MCP server name.", false
	}
	lm := s.mcp[lane]
	if lm == nil || !lm.ownerSet {
		return "No live Cake session owner is running for this lane. Repair the MCP server externally, then send a task to start a fresh owner.", false
	}
	if ownerID != "" && lm.ownerID != ownerID {
		return "This MCP reconnect is no longer available.", false
	}
	if !lm.reconnect {
		return "This Cake owner does not support live MCP reconnect. Repair the server externally, then start a fresh owner with /new or restart cake-bot.", false
	}
	if lm.pending != "" {
		return fmt.Sprintf("An MCP reconnect is already in progress for %q.", mcpText(lm.pending, 48)), false
	}
	status, ok := lm.servers[server]
	if !ok || status.state != mcpStateUnavailable {
		return "This MCP server is not unavailable in this lane.", false
	}
	if b.hasTopics() && threadID != b.targetThread(lane) {
		return "This MCP reconnect is no longer available.", false
	}
	reconnector, ok := b.Runner.(mcpReconnectRuntime)
	if !ok {
		return "This runner cannot reconnect MCP servers. Repair the server externally and restart.", false
	}
	notice := lm.activeNotice(server)
	if notice == nil {
		notice = &mcpNotice{
			server:   server,
			track:    b.nextMCPTrack(s, lane, server),
			threadID: threadID,
		}
		lm.notices[notice.track] = notice
	}
	notice.failed = false
	notice.rejected = ""
	lm.pending = server
	b.updateMCPNotice(s, d, lane, notice)
	owner := lm.ownerID
	if s.mcpDone == nil {
		s.mcpDone = make(chan mcpReconnectDone, 4)
	}
	done := s.mcpDone
	go func() {
		err := reconnector.ReconnectMCP(ctx, lane, server, owner)
		select {
		case done <- mcpReconnectDone{lane: lane, server: server, owner: owner, err: err}:
		case <-ctx.Done():
		}
	}()
	return fmt.Sprintf("Reconnecting MCP server %q.", mcpText(server, 48)), true
}

func (b *Bridge) finishMCPReconnect(s *scheduler, d *state.Data, got mcpReconnectDone) {
	if errors.Is(got.err, context.Canceled) {
		return
	}
	lm := s.mcp[got.lane]
	if lm == nil || !lm.ownerSet || lm.ownerID != got.owner {
		return
	}
	if got.err == nil {
		if lm.pending == got.server {
			lm.pending = ""
			if notice := lm.activeNotice(got.server); notice != nil {
				b.updateMCPNotice(s, d, got.lane, notice)
			}
		}
		return
	}
	b.Logger.Printf("MCP reconnect for project %s failed: %v", got.lane, got.err)
	if lm.pending == got.server {
		lm.pending = ""
	}
	if notice := lm.activeNotice(got.server); notice != nil {
		notice.rejected = mcpReconnectErrorText(got.err)
		b.updateMCPNotice(s, d, got.lane, notice)
	}
}

func (b *Bridge) handleMCPCallback(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler) {
	for _, lane := range s.names {
		lm := s.mcp[lane]
		if lm == nil || !lm.ownerSet || !lm.reconnect {
			continue
		}
		currentThread := b.targetThread(lane)
		for _, notice := range lm.notices {
			if notice.resolved || notice.threadID != currentThread {
				continue
			}
			if cq.Data != mcpReconnectKey(s, lm.ownerID, lane, notice) {
				continue
			}
			message, _ := b.startMCPReconnect(ctx, s, d, lane, notice.server, lm.ownerID, notice.threadID)
			b.answerCallback(ctx, cq.ID, message)
			return
		}
	}
	b.answerCallback(ctx, cq.ID, "This MCP reconnect is no longer available.")
}

func (b *Bridge) handleMCPCommand(ctx context.Context, m *telegram.Message, d *state.Data, s *scheduler, topic, text string) {
	fields := strings.Fields(text)
	if len(fields) != 3 || !strings.EqualFold(fields[1], "reconnect") {
		b.respond(m, "Usage: /mcp reconnect <server>", "", nil)
		return
	}
	server := fields[2]
	if !runner.ValidMCPServerName(server) {
		b.respond(m, "Invalid MCP server name.", "", nil)
		return
	}
	target := topic
	if target == "" {
		if b.hasTopics() {
			b.respond(m, "Open the project topic that reported the MCP failure, then send /mcp reconnect <server>.", "", nil)
			return
		}
		target = d.DefaultLane
		if b.Config.Routing.Reply && m.ReplyToMessage != nil && (m.ReplyToMessage.From == nil || m.ReplyToMessage.From.ID != b.Config.OwnerID) {
			name, found := d.ReplyProject(m.ReplyToMessage.MessageID)
			if !found || !projectConfigured(name, s.names) {
				b.respond(m, "This reply’s project could not be resolved. Send /mcp reconnect <server> without replying to use the default project.", "", nil)
				return
			}
			target = name
		}
		if !projectConfigured(target, s.names) {
			b.respond(m, "The selected project is unavailable. Use /project to select a configured project.", "", nil)
			return
		}
	}
	message, _ := b.startMCPReconnect(ctx, s, d, target, server, "", b.targetThread(target))
	b.respondToProject(m, message, target, nil)
}

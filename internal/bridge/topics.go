package bridge

import (
	"context"
	"fmt"
	"time"

	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

const topicIdentityAttempts = 3

func (b *Bridge) setupTopics(ctx context.Context, d *state.Data, names []string) error {
	b.topicBot = ""
	if b.Config.Routing.Topics != "auto" {
		return nil
	}
	info, err := b.lookupTopicBot(ctx)
	if err != nil {
		switch code := telegram.ErrorCode(err); {
		case code == 401:
			return fmt.Errorf("Telegram getMe rejected credentials (401); check the bot token: %w", err)
		case !topicTransientError(err):
			return b.disableTopics(d, fmt.Sprintf("Private topics disabled: Telegram getMe failed: %v", err))
		case ctx.Err() != nil:
			return ctx.Err()
		case d.BotUsername != "":
			b.topicBot = d.BotUsername
			b.Logger.Printf("Private topics degraded: Telegram getMe failed after %d attempts: %v; keeping cached identity @%s for existing topic bindings", topicIdentityAttempts, err, d.BotUsername)
			return nil
		default:
			b.Logger.Printf("Private topics unavailable: Telegram getMe failed after %d attempts: %v; using the shared-chat picker", topicIdentityAttempts, err)
			return nil
		}
	}
	identityChanged := d.BotID != 0 && info.ID != 0 && d.BotID != info.ID
	if !info.HasTopicsEnabled || info.Username == "" {
		reason := "Private topics unavailable: Telegram reports has_topics_enabled=false"
		if info.Username == "" {
			reason = "Private topics disabled: Telegram getMe returned no bot username"
		}
		if identityChanged {
			if err := b.resetTopicState(d, d.BotID, d.BotUsername, info.ID, info.Username); err != nil {
				return err
			}
		}
		return b.disableTopics(d, reason)
	}
	if identityChanged {
		if err := b.resetTopicState(d, d.BotID, d.BotUsername, info.ID, info.Username); err != nil {
			return err
		}
	} else if d.BotID != info.ID || d.BotUsername != info.Username {
		d.BotID = info.ID
		d.BotUsername = info.Username
		if err := b.Store.Save(); err != nil {
			return err
		}
	}
	b.topicBot = info.Username
	if d.Topics == nil {
		d.Topics = map[string]int64{}
	}
	for _, name := range names {
		if _, exists := d.Topics[name]; exists {
			continue
		}
		// A lost create response must not create a second topic on restart.
		d.Topics[name] = 0
		if err := b.Store.Save(); err != nil {
			return err
		}
		title := name
		if len(title) > 128 {
			title = title[:128]
		}
		id, err := b.Telegram.CreateTopic(ctx, b.Config.OwnerID, title)
		if err != nil {
			b.reply(b.Config.OwnerID, fmt.Sprintf("Topic creation for %s was unsuccessful or uncertain. Open the intended topic and send /bind %s, or use /project to see available projects.", name, name))
		} else {
			d.Topics[name] = id
		}
		if err := b.Store.Save(); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bridge) lookupTopicBot(ctx context.Context) (telegram.BotInfo, error) {
	var lastErr error
	for attempt := 1; attempt <= topicIdentityAttempts; attempt++ {
		info, err := b.Telegram.GetMe(ctx)
		if err == nil {
			return info, nil
		}
		lastErr = err
		if !topicTransientError(err) || attempt == topicIdentityAttempts {
			break
		}
		delay := b.topicBackoff(attempt)
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return telegram.BotInfo{}, ctx.Err()
		case <-timer.C:
		}
	}
	return telegram.BotInfo{}, lastErr
}

func (b *Bridge) topicBackoff(attempt int) time.Duration {
	if b.topicRetry != nil {
		return b.topicRetry(attempt)
	}
	delay := 500 * time.Millisecond
	for i := 1; i < attempt && delay < 2*time.Second; i++ {
		delay *= 2
	}
	if delay > 2*time.Second {
		return 2 * time.Second
	}
	return delay
}

func topicTransientError(err error) bool {
	code := telegram.ErrorCode(err)
	return code == 0 || code == 429 || code >= 500
}

func (b *Bridge) disableTopics(d *state.Data, reason string) error {
	b.topicBot = ""
	b.Logger.Printf("%s; using the shared-chat picker", reason)
	if d.BotID == 0 && d.BotUsername == "" {
		return nil
	}
	d.BotID = 0
	d.BotUsername = ""
	return b.Store.Save()
}

// resetTopicState treats a changed bot identity as a new topic namespace.
// Old bot message and topic IDs are invalid for the new bot, so stale
// references are cleared before new topics are created.
func (b *Bridge) resetTopicState(d *state.Data, oldID int64, oldUsername string, newID int64, newUsername string) error {
	b.Logger.Printf("Telegram bot identity changed from %s (%d) to %s (%d); clearing saved topic bindings and stale Telegram references", botIdentityLabel(oldUsername), oldID, botIdentityLabel(newUsername), newID)
	d.Topics = map[string]int64{}
	clearStaleTopicReferences(d)
	d.BotID = newID
	d.BotUsername = newUsername
	return b.Store.Save()
}

func botIdentityLabel(username string) string {
	if username == "" {
		return "(unknown bot)"
	}
	return "@" + username
}

func clearStaleTopicReferences(d *state.Data) {
	clearJob := func(job *state.Job) {
		job.ThreadID = 0
		job.ReplyToMessageID = 0
	}
	for _, lane := range d.Lanes {
		if lane == nil {
			continue
		}
		for i := range lane.Pending {
			clearJob(&lane.Pending[i])
		}
		if lane.Active != nil {
			clearJob(lane.Active)
		}
		if lane.Failed != nil {
			clearJob(&lane.Failed.Job)
		}
	}
	clearReply := func(reply *state.Reply) {
		reply.ThreadID = 0
		reply.ReplyToMessageID = 0
		reply.ReceiptID = 0
		reply.EditID = 0
		reply.PinID = 0
	}
	for i := range d.Outbox {
		clearReply(&d.Outbox[i])
	}
	for i := range d.FailedReplies {
		clearReply(&d.FailedReplies[i])
	}
	if d.PendingDelivery != nil {
		clearReply(d.PendingDelivery)
	}
	// Message IDs from the old bot cannot be edited, pinned, or replied to by
	// the new bot, and update IDs are scoped to the bot that produced them.
	d.DirectoryID = 0
	d.Receipts = nil
	d.ReplyIndex = nil
	d.Offset = 0
	for token, choice := range d.Choices {
		choice.ThreadID = 0
		choice.MessageID = 0
		d.Choices[token] = choice
	}
}

func (b *Bridge) hasTopics() bool {
	if b.topicBot != "" {
		for _, id := range b.Store.Data.Topics {
			if id > 0 {
				return true
			}
		}
	}
	return false
}

func (b *Bridge) topicProject(thread int64) string {
	if thread == 0 || b.topicBot == "" {
		return ""
	}
	for name, id := range b.Store.Data.Topics {
		if id == thread {
			return name
		}
	}
	return ""
}

func (b *Bridge) topicDirectory(m *telegram.Message, d *state.Data, s *scheduler) {
	var rows [][]state.Button
	for _, name := range s.names {
		btn := state.Button{Text: name + " · " + laneStatus(d.Lanes[name])}
		if id := d.Topics[name]; id > 0 && b.topicBot != "" {
			// Telegram documents private-chat topic links as
			// https://t.me/<bot_username>/<message_thread_id>.
			btn.URL = fmt.Sprintf("https://t.me/%s/%d", b.topicBot, id)
		} else {
			btn.CallbackData = projectKey(name)
		}
		rows = append(rows, []state.Button{btn})
	}
	b.respond(m, "Choose a project. Projects with topics open in their own conversations.", "", rows)
}

// Binding is an explicit owner action after uncertain creation or deletion.
// Pending deliveries to the old topic follow this authorized replacement.
func (b *Bridge) bindTopic(m *telegram.Message, d *state.Data, s *scheduler, fields []string) {
	if b.topicBot == "" || m.MessageThreadID == 0 || len(fields) != 2 {
		b.respond(m, "Open the intended topic and send /bind <project> with topic mode enabled.", "", nil)
		return
	}
	names := matches(s.names, fields[1])
	if len(names) != 1 {
		b.respond(m, "Specify one exact project alias.", "", nil)
		return
	}
	name := names[0]
	if other := b.topicProject(m.MessageThreadID); other != "" && other != name {
		b.respond(m, "This topic already belongs to "+other+".", "", nil)
		return
	}
	if d.Lanes[name].Active != nil {
		b.respond(m, "Wait until the active turn finishes before changing its topic.", "", nil)
		return
	}
	old := d.Topics[name]
	if old != m.MessageThreadID && d.PendingDelivery != nil && d.PendingDelivery.Project == name {
		b.respond(m, "A reply is being delivered. Try /bind again when it finishes.", "", nil)
		return
	}
	carry := b.detachMCPNotices(s, d, name, m.MessageThreadID)
	if old > 0 && old != m.MessageThreadID {
		lane := d.Lanes[name]
		for i := range lane.Pending {
			j := &lane.Pending[i]
			if j.ThreadID == old {
				j.ThreadID = m.MessageThreadID
				j.ReplyToMessageID = 0
			}
		}
		if lane.Failed != nil && lane.Failed.Job.ThreadID == old {
			lane.Failed.Job.ThreadID = m.MessageThreadID
			lane.Failed.Job.ReplyToMessageID = 0
		}
		for _, replies := range [][]state.Reply{d.Outbox, d.FailedReplies} {
			for i := range replies {
				r := &replies[i]
				if r.Project == name && r.ThreadID == old && r.NoticeKey == "" {
					// The old source message is gone. Deliver the saved text receipt.
					r.ReceiptID = 0
					r.ThreadID = m.MessageThreadID
					r.ReplyToMessageID = 0
					r.EditID = 0
				}
			}
		}
		delete(d.Receipts, name)
	}
	d.Topics[name] = m.MessageThreadID
	b.respond(m, "Bound this topic to "+name+". Use /resend for failed replies.", name, nil)
	b.attachMCPNotices(s, d, name, carry)
}

func (b *Bridge) updateDirectory(d *state.Data) {
	if b.hasTopics() {
		return
	}
	if len(b.Config.Projects) < 2 {
		b.retireDirectory(d)
		return
	}
	r := state.Reply{ChatID: b.Config.OwnerID, Text: "Current project · " + d.DefaultLane, Directory: true, Buttons: [][]state.Button{{{Text: "Switch project", CallbackData: "picker"}}}}
	for i := range d.Outbox {
		if d.Outbox[i].Directory {
			d.Outbox[i] = r
			return
		}
	}
	if err := b.enqueueReply(r); err != nil {
		return
	}
}

// retireDirectory removes the project-picker buttons when the chat no longer
// has more than one project. It only touches an existing or pending directory
// message so a single-project startup does not create one.
func (b *Bridge) retireDirectory(d *state.Data) {
	r := state.Reply{ChatID: b.Config.OwnerID, Text: "Current project · " + d.DefaultLane, Directory: true}
	for i := range d.Outbox {
		if d.Outbox[i].Directory {
			d.Outbox[i] = r
			return
		}
	}
	if d.DirectoryID == 0 {
		return
	}
	if err := b.enqueueReply(r); err != nil {
		return
	}
}

func (b *Bridge) prepareDelivery(d *state.Data, r *state.Reply) {
	if r.Directory {
		r.Text = "Current project · " + d.DefaultLane
		r.EditID = d.DirectoryID
	}
	if receipt := d.Receipts[r.Project]; r.BurstID > 0 && receipt.BurstID == r.BurstID {
		r.EditID = receipt.MessageID
	}
}

func (b *Bridge) finishDelivery(d *state.Data, r state.Reply, result deliveryResult) {
	if result.err != nil {
		if r.ThreadID > 0 && telegram.ThreadMissing(result.err) && r.Project != "" {
			b.reply(b.Config.OwnerID, "Telegram could not find the topic for "+r.Project+". Open its replacement, send /bind "+r.Project+", then /resend.")
		}
		return
	}
	if len(result.messages) == 0 {
		return
	}
	id := result.messages[0].MessageID
	if r.Directory && d.DirectoryID != id {
		d.DirectoryID = id
		b.enqueueReply(state.Reply{ChatID: r.ChatID, PinID: id})
	}
	if r.BurstID > 0 {
		if d.Receipts == nil {
			d.Receipts = map[string]state.BurstReceipt{}
		}
		d.Receipts[r.Project] = state.BurstReceipt{BurstID: r.BurstID, MessageID: id}
	}
}

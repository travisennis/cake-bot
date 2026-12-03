package bridge

import (
	"context"
	"fmt"

	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func (b *Bridge) setupTopics(ctx context.Context, d *state.Data, names []string) error {
	b.topicBot = ""
	if b.Config.Routing.Topics != "auto" {
		return nil
	}
	info, err := b.Telegram.GetMe(ctx)
	if err == nil && d.BotID != 0 && d.BotID != info.ID {
		return fmt.Errorf("saved topics belong to a different bot")
	}
	if err != nil || !info.HasTopicsEnabled || info.Username == "" {
		b.Logger.Print("Private topics unavailable; using the shared-chat picker")
		return nil
	}
	b.topicBot = info.Username
	d.BotID = info.ID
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
			b.reply(b.Config.OwnerID, fmt.Sprintf("Topic creation for %s was unsuccessful or uncertain. You can select it in the shared chat, or open the intended topic and send /bind %s.", name, name))
		} else {
			d.Topics[name] = id
		}
		if err := b.Store.Save(); err != nil {
			return err
		}
	}
	return nil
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
	if old > 0 && old != m.MessageThreadID {
		for i := range d.Lanes[name].Pending {
			j := &d.Lanes[name].Pending[i]
			if j.ThreadID == old {
				j.ThreadID = m.MessageThreadID
				j.ReplyToMessageID = 0
			}
		}
		for _, replies := range [][]state.Reply{d.Outbox, d.FailedReplies} {
			for i := range replies {
				r := &replies[i]
				if r.Project == name && r.ThreadID == old {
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
}

func (b *Bridge) updateDirectory(d *state.Data) {
	if len(b.Config.Projects) < 2 || b.hasTopics() {
		return
	}
	r := state.Reply{ChatID: b.Config.OwnerID, Text: "Current project · " + d.DefaultLane, Directory: true, Buttons: [][]state.Button{{{Text: "Switch project", CallbackData: "picker"}}}}
	for i := range d.Outbox {
		if d.Outbox[i].Directory {
			d.Outbox[i] = r
			return
		}
	}
	d.Outbox = append(d.Outbox, r)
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
		d.Outbox = append(d.Outbox, state.Reply{ChatID: r.ChatID, PinID: id})
	}
	if r.BurstID > 0 {
		if d.Receipts == nil {
			d.Receipts = map[string]state.BurstReceipt{}
		}
		d.Receipts[r.Project] = state.BurstReceipt{BurstID: r.BurstID, MessageID: id}
	}
}

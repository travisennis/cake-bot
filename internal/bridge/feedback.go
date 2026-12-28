package bridge

import (
	"context"
	"fmt"
	"strings"

	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func waitReason(d *state.Data, s *scheduler, name string, capacity int) string {
	lane := d.Lanes[name]
	if lane.Active != nil || len(lane.Pending) == 0 || capacity <= 0 || len(s.running) < capacity {
		return ""
	}
	var names []string
	for _, n := range s.names {
		if s.running[n] != nil {
			names = append(names, n)
		}
	}
	if len(names) > 1 {
		return fmt.Sprintf("%s is waiting for an available slot. Working projects: %s.", name, strings.Join(names, ", "))
	}
	return name + " is waiting for " + names[0] + " to finish."
}

func pendingLabel(n int) string {
	if n == 1 {
		return "1 waiting message"
	}
	return fmt.Sprintf("%d waiting messages", n)
}

func actionKey(s *scheduler, lane *state.Lane, name, action string) string {
	// Bind each action to the work it changes. A retry must stay valid while
	// other work is running or queued, and a withdraw must not expire because a
	// retained failure changed. Legacy fields are deliberately excluded.
	work := state.Lane{}
	switch action {
	case "retry":
		work.Failed = lane.Failed
	case "withdraw":
		work.Pending = lane.Pending
	default:
		work.Pending = lane.Pending
		work.Failed = lane.Failed
	}
	return "lane:" + action + ":" + fmt.Sprintf("%x", digest(s.epoch+"|"+name+"|"+laneSnapshot(&work)))
}

func (b *Bridge) laneButtons(d *state.Data, s *scheduler, name string) [][]state.Button {
	lane := d.Lanes[name]
	n := len(lane.Pending)
	var rows [][]state.Button
	add := func(label, action string) {
		rows = append(rows, []state.Button{{Text: label, CallbackData: actionKey(s, lane, name, action)}})
	}
	if lane.Failed != nil {
		add("Try again", "retry")
	}
	if n > 0 {
		add("Withdraw "+pendingLabel(n), "withdraw")
	}
	rows = append(rows, []state.Button{{Text: "Details", CallbackData: fmt.Sprintf("details:%x", digest(name))}})
	return rows
}

// failureButtons is the single action attached to a failure notice. The notice
// text already explains the failure; retrying is the only decision to offer.
func (b *Bridge) failureButtons(d *state.Data, s *scheduler, name string) [][]state.Button {
	lane := d.Lanes[name]
	if lane == nil || lane.Failed == nil {
		return nil
	}
	return [][]state.Button{{{Text: "Try again", CallbackData: actionKey(s, lane, name, "retry")}}}
}

func (b *Bridge) overviewButtons(d *state.Data) [][]state.Button {
	if len(d.FailedReplies) == 0 {
		return nil
	}
	return [][]state.Button{{{Text: "Resend failed replies", CallbackData: "resend-replies"}}}
}

func (b *Bridge) showStatus(m *telegram.Message, d *state.Data, s *scheduler, topic string) {
	if topic == "" && b.hasTopics() {
		b.respond(m, b.topicOverview(d, s), "", b.overviewButtons(d))
		return
	}
	name := topic
	var text string
	if name == "" {
		name = d.DefaultLane
		text = statusText(d, s)
		for _, n := range s.names {
			if why := waitReason(d, s, n, b.Config.Lanes.MaxConcurrent); why != "" {
				text += "\n" + why
			}
		}
	} else {
		text = statusLaneLine(name, d.Lanes[name], s.running[name])
		if why := waitReason(d, s, name, b.Config.Lanes.MaxConcurrent); why != "" {
			text += "\n" + why
		}
	}
	text += b.versionLine()
	buttons := b.laneButtons(d, s, name)
	if len(d.FailedReplies) > 0 {
		buttons = append(buttons, []state.Button{{Text: "Resend failed replies", CallbackData: "resend-replies"}})
	}
	if topic != "" {
		buttons = append(buttons, []state.Button{{Text: "All projects", CallbackData: "overview"}})
	}
	b.respond(m, text, topic, buttons)
}

func (b *Bridge) handleProjectAction(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler) bool {
	if data, ok := strings.CutPrefix(cq.Data, "choose:"); ok {
		b.chooseDestination(ctx, cq, d, s, data)
		return true
	}
	switch cq.Data {
	case "picker":
		b.sendProjectPicker(cq.Message, d, s)
		b.answerCallback(ctx, cq.ID, "")
		return true
	case "overview":
		b.queueInThread(cq.Message.Chat.ID, b.topicOverview(d, s), 0, 0, "", b.overviewButtons(d), false)
		b.answerCallback(ctx, cq.ID, "Showing all projects in General.")
		return true
	}
	if !strings.HasPrefix(cq.Data, "lane:") && !strings.HasPrefix(cq.Data, "details:") {
		return false
	}
	for _, name := range s.names {
		lane := d.Lanes[name]
		if cq.Data == fmt.Sprintf("details:%x", digest(name)) {
			session := d.Sessions[name]
			if session == "" {
				session = "fresh conversation"
			}
			b.respondToProject(cq.Message, fmt.Sprintf("%s\nSession: %s\nRunning: %d of %d", statusLaneLine(name, lane, s.running[name]), session, len(s.running), b.Config.Lanes.MaxConcurrent), name, nil)
			b.answerCallback(ctx, cq.ID, "")
			return true
		}
		count := len(lane.Pending)
		if lane.Failed != nil && cq.Data == actionKey(s, lane, name, "retry") {
			if count >= b.Config.Lanes.MaxPendingPerProject {
				b.answerCallback(ctx, cq.ID, "Queue is full. Try again after pending work finishes.")
				return true
			}
			failed := *lane.Failed
			retry := failed.Job
			retry.Retry = true
			busy := lane.Active != nil || count > 0
			lane.Failed = nil
			lane.Pending = append(lane.Pending, retry)
			text := "Retrying the failed task. Completed changes are not undone; some work may be repeated."
			if busy {
				text = "Retrying the failed task after the current work. Completed changes are not undone; some work may be repeated."
			}
			b.respondToProject(cq.Message, text, name, nil)
		} else if count > 0 && cq.Data == actionKey(s, lane, name, "withdraw") {
			lane.Pending = nil
			b.respondToProject(cq.Message, "Withdrew "+pendingLabel(count)+".", name, nil)
		} else {
			continue
		}
		b.answerCallback(ctx, cq.ID, "Done.")
		return true
	}
	b.answerCallback(ctx, cq.ID, "Work changed. Open status for the current actions.")
	return true
}

func (b *Bridge) queueReceipt(m *telegram.Message, d *state.Data, s *scheduler, job state.Job, ack string) {
	name := job.Project
	if m.MessageID > 0 {
		b.enqueueReply(state.Reply{ChatID: m.Chat.ID, Project: name, ThreadID: m.MessageThreadID, ReceiptID: m.MessageID, ReplyToMessageID: m.MessageID, Text: b.projectLabel(name, m.MessageThreadID) + "Received."})
	}
	pending := d.Lanes[name].Pending
	first := len(pending) - 1
	if b.Config.Lanes.Coalesce {
		for first > 0 && pending[first-1].Kind == "" && !pending[first-1].Retry && pending[first-1].ThreadID == job.ThreadID {
			first--
		}
	}
	if count := len(pending) - first; count > 1 {
		ack = fmt.Sprintf("%d follow-ups saved for the next turn.", count)
	}
	if why := waitReason(d, s, name, b.Config.Lanes.MaxConcurrent); why != "" {
		ack += " " + why
	}
	r := state.Reply{ChatID: job.ChatID, ReplyToMessageID: job.ReplyToMessageID, ThreadID: job.ThreadID, Project: name, Text: b.projectLabel(name, job.ThreadID) + ack, Buttons: b.laneButtons(d, s, name)}
	if ids := pending[first].UpdateIDs; len(ids) > 0 {
		r.BurstID = ids[0]
	}
	if r.BurstID > 0 {
		for i := range d.Outbox {
			if d.Outbox[i].BurstID == r.BurstID {
				d.Outbox[i] = r
				return
			}
		}
	}
	b.enqueueReply(r)
}

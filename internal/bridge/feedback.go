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
	if lane.Held || lane.Active != nil || len(lane.Pending) == 0 || len(s.running) == 0 || len(s.running) < capacity {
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
	// The snapshot includes source update IDs and prompt edits, not just a count.
	// Held feedback may be generated while the failed turn is still unwinding.
	work := state.Lane{Pending: lane.Pending, Held: lane.Held, PauseID: lane.PauseID, Failed: lane.Failed}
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
		add("Retry failed task", "retry")
	}
	if lane.Held {
		label := "Resume project"
		if n > 0 {
			label = "Run " + pendingLabel(n)
		}
		add(label, "resume")
	}
	if lane.Failed != nil {
		add("Discard failed task", "discard-failed")
	}
	if n > 0 {
		verb := "Withdraw "
		if lane.Held {
			verb = "Discard "
		}
		add(verb+pendingLabel(n), "discard")
	}
	rows = append(rows, []state.Button{{Text: "Details", CallbackData: fmt.Sprintf("details:%x", digest(name))}})
	return rows
}

func (b *Bridge) showStatus(m *telegram.Message, d *state.Data, s *scheduler, topic string) {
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
	buttons := b.laneButtons(d, s, name)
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
		b.respond(cq.Message, statusText(d, s), "", nil)
		b.answerCallback(ctx, cq.ID, "")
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
			if lane.Active != nil || lane.Compacting {
				b.answerCallback(ctx, cq.ID, "Wait for the active work to finish before retrying.")
				return true
			}
			failed := *lane.Failed
			retry := failed.Job
			retry.Retry = true
			lane.Failed = nil
			lane.Held = false
			lane.Pending = append([]state.Job{retry}, lane.Pending...)
			b.respondToProject(cq.Message, "Retrying the failed task. Completed changes are not undone; some work may be repeated.", name, nil)
		} else if lane.Failed != nil && cq.Data == actionKey(s, lane, name, "discard-failed") {
			lane.Failed = nil
			if count == 0 {
				lane.Held = false
			}
			text := "Discarded the failed task."
			if count > 0 {
				text += fmt.Sprintf(" %s still paused; use Run %s or Discard %s.", pendingLabel(count), pendingLabel(count), pendingLabel(count))
			}
			b.respondToProject(cq.Message, text, name, nil)
		} else if lane.Held && cq.Data == actionKey(s, lane, name, "resume") {
			lane.Held = false
			lane.Failed = nil
			b.respondToProject(cq.Message, fmt.Sprintf("Released %d waiting. The interrupted or failed task will not be repeated.", count), name, nil)
		} else if count > 0 && cq.Data == actionKey(s, lane, name, "discard") {
			lane.Pending = nil
			lane.Held = lane.Failed != nil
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
		d.Outbox = append(d.Outbox, state.Reply{ChatID: m.Chat.ID, Project: name, ThreadID: m.MessageThreadID, ReceiptID: m.MessageID, ReplyToMessageID: m.MessageID, Text: b.projectLabel(name) + "Received."})
	}
	pending := d.Lanes[name].Pending
	first := len(pending) - 1
	if b.Config.Lanes.Coalesce {
		for first > 0 && pending[first-1].Kind == "" && pending[first-1].ThreadID == job.ThreadID {
			first--
		}
	}
	if count := len(pending) - first; count > 1 {
		ack = fmt.Sprintf("%d follow-ups saved for the next turn.", count)
	}
	if why := waitReason(d, s, name, b.Config.Lanes.MaxConcurrent); why != "" {
		ack += " " + why
	}
	r := state.Reply{ChatID: job.ChatID, ReplyToMessageID: job.ReplyToMessageID, ThreadID: job.ThreadID, Project: name, Text: b.projectLabel(name) + ack, Buttons: b.laneButtons(d, s, name)}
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
	d.Outbox = append(d.Outbox, r)
}

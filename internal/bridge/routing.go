package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func projectKey(name string) string {
	if len(projectCallbackPrefix)+len(name) <= projectCallbackLimit {
		return projectCallbackPrefix + name
	}
	return fmt.Sprintf("project#%x", digest(name))
}

func digest(v string) [16]byte {
	hash := sha256.Sum256([]byte(v))
	return [16]byte(hash[:16])
}

func oneOffPrompt(text string, fields []string) string {
	afterCommand := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
	return strings.TrimSpace(strings.TrimPrefix(afterCommand, fields[1]))
}

func matches(names []string, alias string) []string {
	var found []string
	for _, name := range names {
		if name == alias {
			return []string{name}
		}
		if strings.EqualFold(name, alias) {
			found = append(found, name)
		}
	}
	return found
}

func (b *Bridge) respond(m *telegram.Message, text, project string, buttons [][]state.Button) {
	b.queueInThread(m.Chat.ID, text, m.MessageID, m.MessageThreadID, project, buttons, false)
}

func sourceReply(m *telegram.Message, thread int64) int64 {
	if thread != m.MessageThreadID {
		return 0
	}
	return m.MessageID
}

func (b *Bridge) targetThread(project string) int64 {
	if b.topicBot != "" {
		return b.Store.Data.Topics[project]
	}
	return 0
}

func (b *Bridge) respondToProject(m *telegram.Message, text, project string, buttons [][]state.Button) {
	thread := b.targetThread(project)
	b.queueInThread(m.Chat.ID, text, sourceReply(m, thread), thread, project, buttons, false)
}

func (b *Bridge) jobFeedback(job state.Job, text string, buttons [][]state.Button) {
	b.queueInThread(b.replyChat(job.ChatID), text, job.ReplyToMessageID, job.ThreadID, job.Project, buttons, false)
}

func (b *Bridge) assistantFeedback(job state.Job, text string, buttons [][]state.Button) {
	b.queueInThread(b.replyChat(job.ChatID), text, job.ReplyToMessageID, job.ThreadID, job.Project, buttons, true)
}

// routeInput resolves tasks and project controls before either can mutate a lane.
func (b *Bridge) routeInput(ctx context.Context, u telegram.Update, d *state.Data, s *scheduler, command, arg, text string, attachments, images []string) {
	m := u.Message
	topic := b.topicProject(m.MessageThreadID)
	prefixStripped := false
	var candidates []string
	ask := func(reason string) {
		if len(candidates) == 0 {
			candidates = s.names
		}
		b.askDestination(m, d, u.UpdateID, command, text, attachments, images, candidates, reason)
	}
	if arg != "" {
		candidates = matches(s.names, arg)
	} else if topic != "" {
		candidates = []string{topic}
		if command == "" && b.Config.Routing.Prefix {
			alias, rest, ok := strings.Cut(text, ":")
			if ok {
				if names := matches(s.names, alias); len(names) > 0 {
					candidates = names
					text = strings.TrimSpace(rest)
					prefixStripped = true
				}
			}
		}
	} else if m.MessageThreadID != 0 || b.hasTopics() && len(s.names) > 1 {
		ask("Choose a project for this message.")
		return
	} else if b.Config.Routing.Reply && m.ReplyToMessage != nil && (m.ReplyToMessage.From == nil || m.ReplyToMessage.From.ID != b.Config.OwnerID) {
		name, found := d.ReplyProject(m.ReplyToMessage.MessageID)
		if !found || !projectConfigured(name, s.names) {
			ask("This reply’s project could not be resolved.")
			return
		}
		candidates = []string{name}
	} else if command == "" && b.Config.Routing.Prefix {
		alias, rest, ok := strings.Cut(text, ":")
		if ok {
			candidates = matches(s.names, alias)
			if len(candidates) > 0 {
				text = strings.TrimSpace(rest)
				prefixStripped = true
			}
		}
	}
	if m.MessageThreadID != 0 && (topic == "" || len(candidates) != 1 || candidates[0] != topic) {
		if topic == "" {
			ask("This topic has no project binding.")
			return
		}
		b.topicDirectory(m, d, s)
		return
	}
	if len(candidates) == 0 && arg == "" {
		candidates = []string{d.DefaultLane}
	}
	if len(candidates) != 1 {
		ask("Choose the intended project.")
		return
	}
	target := candidates[0]
	if command == "/switch" && b.topicBot != "" && d.Topics[target] > 0 {
		b.topicDirectory(m, d, s)
		return
	}
	b.applyInput(ctx, m, u.UpdateID, d, s, command, target, text, attachments, images, prefixStripped)
}

func laneSnapshot(l *state.Lane) string {
	raw, _ := json.Marshal(l)
	return fmt.Sprintf("%x", digest(string(raw)))
}

func (b *Bridge) askDestination(m *telegram.Message, d *state.Data, updateID int64, command, text string, attachments, images []string, names []string, reason string) {
	token, err := newStopToken()
	if err != nil {
		b.respond(m, "Could not prepare the picker. Please resend your message.", "", nil)
		return
	}
	choice := state.Choice{UpdateID: updateID, MessageID: m.MessageID, ThreadID: m.MessageThreadID, Text: text, Attachments: attachments, Images: images, Command: command, Projects: names, CreatedAt: time.Now().Unix()}
	var rows [][]state.Button
	for i, name := range names {
		label := "Send to " + name
		if command != "" {
			label = command + " " + name
		}
		if command != "" && command != "/switch" {
			if choice.Snapshots == nil {
				choice.Snapshots = map[string]string{}
			}
			choice.Snapshots[name] = laneSnapshot(d.Lanes[name])
			if command == "/stop" || command == "/cancel" {
				label = fmt.Sprintf("Stop %s · %s", name, laneStatus(d.Lanes[name]))
			}
		}
		rows = append(rows, []state.Button{{Text: label, CallbackData: fmt.Sprintf("choose:%s:%d", token, i)}})
	}
	rows = append(rows, []state.Button{{Text: "Dismiss", CallbackData: "choose:" + token + ":dismiss"}})
	if d.Choices == nil {
		d.Choices = map[string]state.Choice{}
	}
	d.Choices[token] = choice
	b.respond(m, reason+" Select a destination or dismiss.", "", rows)
}

func (b *Bridge) chooseDestination(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler, data string) {
	token, option, _ := strings.Cut(data, ":")
	choice, ok := d.Choices[token]
	if !ok {
		b.answerCallback(ctx, cq.ID, "This choice has expired.")
		return
	}
	if option == "dismiss" {
		delete(d.Choices, token)
		b.answerCallback(ctx, cq.ID, "Dismissed.")
		return
	}
	i, err := strconv.Atoi(option)
	if err != nil || i < 0 || i >= len(choice.Projects) {
		b.answerCallback(ctx, cq.ID, "Invalid choice.")
		return
	}
	name := choice.Projects[i]
	m := &telegram.Message{Chat: cq.Message.Chat, MessageID: choice.MessageID, MessageThreadID: choice.ThreadID}
	delete(d.Choices, token)
	if !projectConfigured(name, s.names) || (choice.Snapshots[name] != "" && choice.Snapshots[name] != laneSnapshot(d.Lanes[name])) {
		b.askDestination(m, d, choice.UpdateID, choice.Command, choice.Text, choice.Attachments, choice.Images, s.names, "Work changed. Choose again.")
		b.answerCallback(ctx, cq.ID, "Work changed.")
		return
	}
	b.applyInput(ctx, m, choice.UpdateID, d, s, choice.Command, name, choice.Text, choice.Attachments, choice.Images, false)
	b.answerCallback(ctx, cq.ID, "Selected "+name+".")
}

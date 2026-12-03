package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/travisennis/cake-bot/internal/compact"
	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

type Telegram interface {
	GetUpdates(context.Context, int64) ([]telegram.Update, error)
	SendMessage(context.Context, int64, string, int64) ([]telegram.Message, error)
	SendMessageWithKeyboard(context.Context, int64, string, int64, [][]telegram.InlineKeyboardButton) ([]telegram.Message, error)
	AnswerCallbackQuery(context.Context, string, string) error
	SetMyCommands(context.Context, int64, []telegram.BotCommand) error
}

// primaryCommands is the owner's Telegram command menu. Compatibility aliases
// remain usable when typed but are omitted to keep the menu short.
var primaryCommands = []telegram.BotCommand{
	{Command: "project", Description: "Show or switch the default project"},
	{Command: "new", Description: "Start a fresh conversation after pending work"},
	{Command: "status", Description: "Show project lanes, queues, and delivery failures"},
	{Command: "resume", Description: "Resume a held project and run its queue"},
	{Command: "stop", Description: "Stop a project or all projects and clear queues"},
	{Command: "retry", Description: "Resend failed or uncertain replies"},
	{Command: "help", Description: "Show commands and routing"},
}

type Runner interface {
	Run(context.Context, string, string, string, func(string) error, func(string) error) runner.Result
}
type Compactor interface {
	Compact(context.Context, compact.Options) compact.Result
}
type Bridge struct {
	Config    config.Config
	Store     *state.Store
	Telegram  Telegram
	Runner    Runner
	Compactor Compactor
	Logger    *log.Logger
}
type batch struct {
	updates []telegram.Update
	ack     chan int64
}
type sessionRequest struct {
	lane string
	id   string
	ack  chan error
}
type messageEvent struct {
	lane string
	text string
	ack  chan error
}
type jobRun struct {
	lane        string
	job         state.Job
	ctx         context.Context
	cancel      context.CancelFunc
	canceling   bool
	interrupted bool
	streamed    bool
	lastText    string
}
type compactionRun struct {
	lane      string
	cancel    context.CancelFunc
	canceling bool
}
type jobResult struct {
	lane   string
	result runner.Result
}
type compactionResult struct {
	lane   string
	result compact.Result
}
type deliveryResult struct {
	messages []telegram.Message
	err      error
}
type stopAllConfirmation struct {
	token    string
	snapshot string
}

type scheduler struct {
	running    map[string]*jobRun
	compacting map[string]*compactionRun
	names      []string
	next       int
	stopAll    *stopAllConfirmation
}

// Run owns all state mutations. Network and cake workers communicate through channels.
func (b *Bridge) Run(ctx context.Context) error {
	if b.Logger == nil {
		b.Logger = log.Default()
	}
	if b.Config.Compaction.Enabled && b.Compactor == nil {
		return errors.New("compaction is enabled but no compactor is configured")
	}
	if b.Config.Lanes.MaxConcurrent < 1 {
		b.Config.Lanes.MaxConcurrent = 1
	}
	if b.Config.Lanes.MaxPendingPerProject < 1 {
		b.Config.Lanes.MaxPendingPerProject = 20
	}
	d := &b.Store.Data
	if d.OwnerID != 0 && d.OwnerID != b.Config.OwnerID {
		return errors.New("state belongs to a different Telegram owner; use a separate state_path")
	}
	d.OwnerID = b.Config.OwnerID
	if d.ProjectPaths == nil {
		d.ProjectPaths = map[string]string{}
	}
	for name, old := range d.ProjectPaths {
		if path, ok := b.Config.Projects[name]; !ok || path != old {
			return fmt.Errorf("saved project %q has moved or been removed; restore its path or use a separate state_path", name)
		}
	}
	for name, path := range b.Config.Projects {
		d.ProjectPaths[name] = path
	}
	names := projectNames(b.Config.Projects)
	if err := state.MigrateLanes(d, names, b.Config.DefaultProject); err != nil {
		return err
	}
	d.TrimReplyIndex()
	if d.PendingDelivery != nil {
		d.FailedReplies = append(d.FailedReplies, *d.PendingDelivery)
		d.PendingDelivery = nil
		b.reply(b.Config.OwnerID, "A reply delivery was interrupted. Use /status and /retry to recover it; retrying may duplicate a message.")
	}
	for _, name := range names {
		lane := d.Lanes[name]
		if lane.Active == nil {
			continue
		}
		chat := b.replyChat(lane.Active.ChatID)
		job := *lane.Active
		b.replyTo(chat, fmt.Sprintf("The bridge restarted during your previous task. It may have changed files. I will not repeat it automatically. Queued follow-ups were kept; the lane is held. Use /resume %s to resume them or /stop %s to drop them.", name, name), job.ReplyToMessageID, name)
		lane.Active = nil
		lane.Compacting = false
		lane.Held = true
	}
	if err := b.Store.Save(); err != nil {
		return err
	}
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	if err := b.Telegram.SetMyCommands(workCtx, b.Config.OwnerID, primaryCommands); err != nil && workCtx.Err() == nil {
		b.Logger.Printf("could not register the Telegram command menu: %v", err)
	}
	batches := make(chan batch)
	go b.poll(workCtx, d.Offset, batches)
	results := make(chan jobResult)
	compactions := make(chan compactionResult)
	sessions := make(chan sessionRequest)
	messages := make(chan messageEvent)
	deliveries := make(chan deliveryResult, 1)
	s := &scheduler{
		running:    make(map[string]*jobRun),
		compacting: make(map[string]*compactionRun),
		names:      names,
	}
	sending, stopping := false, false
	defer func() {
		stop()
		for _, run := range s.running {
			run.cancel()
		}
		for _, comp := range s.compacting {
			comp.cancel()
		}
		for i := 0; i < len(s.running); i++ {
			<-results
		}
		for i := 0; i < len(s.compacting); i++ {
			<-compactions
		}
		if sending {
			<-deliveries
		}
	}()
	done := ctx.Done()
	for {
		if !stopping && ctx.Err() != nil {
			stopping = true
			done = nil
			s.interrupt()
		}
		if !stopping {
			if err := b.schedule(workCtx, d, s, sessions, messages, results); err != nil {
				return err
			}
		}
		if !stopping && !sending && len(d.Outbox) > 0 {
			r := d.Outbox[0]
			d.Outbox = d.Outbox[1:]
			d.PendingDelivery = &r
			if err := b.Store.Save(); err != nil {
				return err
			}
			sending = true
			go func() {
				messages, err := b.sendReply(workCtx, r)
				deliveries <- deliveryResult{messages: messages, err: err}
			}()
		}
		if stopping && len(s.running) == 0 && len(s.compacting) == 0 {
			return nil
		}
		select {
		case <-done:
			stopping = true
			done = nil
			s.interrupt()
		case batch := <-batches:
			for _, u := range batch.updates {
				if u.UpdateID < d.Offset {
					continue
				}
				if cq := u.CallbackQuery; cq != nil {
					if callbackAllowed(cq, b.Config.OwnerID) {
						b.handleCallback(workCtx, cq, d, s)
					} else if cq.ID != "" {
						b.answerCallback(workCtx, cq.ID, "Not authorized.")
					}
					d.Offset = u.UpdateID + 1
					continue
				}
				m := u.Message
				edited := false
				if m == nil && u.EditedMessage != nil {
					m = u.EditedMessage
					edited = true
				}
				if m != nil && m.From != nil && m.From.ID == b.Config.OwnerID && m.Chat.Type == "private" && m.Chat.ID == b.Config.OwnerID {
					if edited {
						b.handleEdited(u, d, s)
					} else {
						b.handle(u, d, s)
					}
				}
				d.Offset = u.UpdateID + 1
			}
			if err := b.Store.Save(); err != nil {
				return err
			}
			batch.ack <- d.Offset
		case req := <-sessions:
			if s.running[req.lane] == nil {
				req.ack <- fmt.Errorf("session update for inactive lane %q", req.lane)
				continue
			}
			d.Sessions[req.lane] = req.id
			err := b.Store.Save()
			req.ack <- err
			if err != nil {
				return err
			}
		case ev := <-messages:
			run := s.running[ev.lane]
			if run == nil {
				ev.ack <- fmt.Errorf("assistant message for inactive lane %q", ev.lane)
				continue
			}
			if stopping || run.canceling || run.interrupted {
				ev.ack <- nil
				continue
			}
			text := ev.text
			if !run.streamed {
				run.streamed = true
				if count := jobMessageCount(run.job); count > 1 {
					text = fmt.Sprintf("Handled %d queued messages as one turn.\n\n%s", count, text)
				}
			}
			run.lastText = ev.text
			b.replyTo(b.replyChat(run.job.ChatID), text, run.job.ReplyToMessageID, run.job.Project)
			if err := b.Store.Save(); err != nil {
				ev.ack <- err
				return err
			}
			ev.ack <- nil
		case got := <-results:
			run := s.running[got.lane]
			if run == nil {
				return fmt.Errorf("runner completed for inactive lane %q", got.lane)
			}
			delete(s.running, got.lane)
			lane := d.Lanes[got.lane]
			if lane == nil || lane.Active == nil {
				return fmt.Errorf("runner completed without an active job in lane %q", got.lane)
			}
			if !run.canceling && got.result.Err != nil && (run.interrupted || stopping || ctx.Err() != nil) {
				// Leave the active job in place so restart recovery reports it as
				// interrupted. The job itself is never replayed.
				if err := b.Store.Save(); err != nil {
					return err
				}
				break
			}
			job := *lane.Active
			mismatch := got.result.ContextMismatch()
			if mismatch {
				delete(d.Sessions, job.Project)
				b.Logger.Printf("session context mismatch for project %s; cleared saved session", job.Project)
			} else if got.result.SessionID != "" {
				d.Sessions[job.Project] = got.result.SessionID
			}
			sessionID := d.Sessions[job.Project]
			text := got.result.Text
			if run.streamed && strings.TrimSpace(text) == strings.TrimSpace(run.lastText) {
				text = ""
			}
			held := false
			if got.result.Err != nil {
				if text != "" {
					text += "\n\n"
				}
				text += "Task stopped: " + got.result.Err.Error()
				if mismatch {
					text += "\nCake could not resume the saved conversation because its project context changed. The saved session was cleared; the next task will start a fresh conversation."
				}
				if !run.canceling {
					lane.Held = true
					held = true
					text += fmt.Sprintf("\nPaused after a failed task. Use /resume %s to resume its queued messages or /stop %s to drop them.", job.Project, job.Project)
				}
			}
			if text == "" && !run.streamed {
				text = "Cake finished without a text response."
			}
			if count := jobMessageCount(job); count > 1 && !run.streamed {
				text = fmt.Sprintf("Handled %d queued messages as one turn.\n\n%s", count, text)
			}
			if text != "" {
				b.replyTo(b.replyChat(job.ChatID), text, job.ReplyToMessageID, job.Project)
			}
			shouldCompact := !stopping && !held && !run.canceling && got.result.Err == nil && b.Config.Compaction.Enabled && sessionID != ""
			if shouldCompact {
				// Keep the active job and its context alive until the compactor
				// settles. The lane cannot start another job while compacting.
				lane.Compacting = true
				if err := b.Store.Save(); err != nil {
					run.cancel()
					return err
				}
				opts := compact.Options{
					Bin:              b.Config.Compaction.Binary,
					Cwd:              b.Config.Projects[job.Project],
					SessionID:        sessionID,
					CakeBin:          b.Config.CakeBinary,
					ThresholdPercent: b.Config.Compaction.ThresholdPercent,
					KeepTokens:       b.Config.Compaction.KeepTokens,
					DebugLog:         b.Logger.Writer(),
				}
				comp := &compactionRun{lane: got.lane, cancel: run.cancel}
				s.compacting[got.lane] = comp
				go func() { compactions <- compactionResult{lane: got.lane, result: b.Compactor.Compact(run.ctx, opts)} }()
			} else {
				lane.Active = nil
				lane.Compacting = false
				run.cancel()
				if err := b.Store.Save(); err != nil {
					return err
				}
			}
		case got := <-compactions:
			comp := s.compacting[got.lane]
			if comp == nil {
				return fmt.Errorf("compactor completed for inactive lane %q", got.lane)
			}
			delete(s.compacting, got.lane)
			lane := d.Lanes[got.lane]
			if lane == nil || lane.Active == nil {
				return fmt.Errorf("compactor completed without an active job in lane %q", got.lane)
			}
			job := *lane.Active
			if text := b.compactionNotice(d.Sessions[job.Project], got.result); text != "" {
				b.replyTo(b.replyChat(job.ChatID), text, job.ReplyToMessageID, job.Project)
			}
			lane.Active = nil
			lane.Compacting = false
			comp.cancel()
			if err := b.Store.Save(); err != nil {
				return err
			}
		case got := <-deliveries:
			sending = false
			r := d.PendingDelivery
			if r == nil {
				return errors.New("reply delivery completed without a pending reply")
			}
			for _, message := range got.messages {
				d.RecordReply(message.MessageID, r.Project)
			}
			if got.err != nil {
				b.Logger.Printf("reply delivery failed; use /retry to resend (may duplicate): %v", got.err)
				d.FailedReplies = append(d.FailedReplies, *r)
			}
			d.PendingDelivery = nil
			if err := b.Store.Save(); err != nil {
				return err
			}
		}
	}
}

// schedule processes queued /new barriers and starts ready prompt jobs. The
// scheduler keeps at most one job per lane and at most the configured global
// cap, choosing ready lanes round-robin.
func (b *Bridge) schedule(ctx context.Context, d *state.Data, s *scheduler, sessions chan<- sessionRequest, messages chan<- messageEvent, results chan<- jobResult) error {
	for {
		if err := b.dispatchControl(d, s); err != nil {
			return err
		}
		if len(s.running) >= b.Config.Lanes.MaxConcurrent {
			return nil
		}
		name, ok := s.nextReady(d)
		if !ok {
			return nil
		}
		lane := d.Lanes[name]
		job := mergeJobs(b.takePending(lane))
		lane.Active = &job
		if err := b.Store.Save(); err != nil {
			return err
		}
		jobCtx, cancel := context.WithCancel(ctx)
		run := &jobRun{lane: name, job: job, ctx: jobCtx, cancel: cancel}
		s.running[name] = run
		dir := b.Config.Projects[name]
		id := d.Sessions[name]
		go func() {
			result := b.Runner.Run(jobCtx, dir, id, job.Prompt, func(id string) error {
				req := sessionRequest{lane: name, id: id, ack: make(chan error, 1)}
				select {
				case sessions <- req:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-req.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			}, func(text string) error {
				ev := messageEvent{lane: name, text: text, ack: make(chan error, 1)}
				select {
				case messages <- ev:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-ev.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			})
			results <- jobResult{lane: name, result: result}
		}()
	}
}

// takePending removes the next runnable group from a lane. With coalescing
// enabled it stops at a control job, which remains as a barrier.
func (b *Bridge) takePending(lane *state.Lane) []state.Job {
	count := 1
	if b.Config.Lanes.Coalesce {
		count = 0
		for count < len(lane.Pending) && count < b.Config.Lanes.MaxPendingPerProject && lane.Pending[count].Kind == "" {
			count++
		}
		if count == 0 {
			count = 1
		}
	}
	jobs := append([]state.Job(nil), lane.Pending[:count]...)
	lane.Pending = lane.Pending[count:]
	return jobs
}

// mergeJobs combines consecutive task messages into one prompt with numbered
// parts. The final reply threads to the last source message.
func mergeJobs(jobs []state.Job) state.Job {
	if len(jobs) == 1 {
		return jobs[0]
	}
	last := jobs[len(jobs)-1]
	merged := state.Job{
		ChatID:           last.ChatID,
		Project:          jobs[0].Project,
		ReplyToMessageID: last.ReplyToMessageID,
	}
	parts := make([]string, 0, len(jobs))
	for _, job := range jobs {
		merged.UpdateIDs = append(merged.UpdateIDs, job.UpdateIDs...)
		sources := job.SourceMessageIDs
		if len(sources) == 0 && job.ReplyToMessageID != 0 {
			sources = []int64{job.ReplyToMessageID}
		}
		merged.SourceMessageIDs = append(merged.SourceMessageIDs, sources...)
		parts = append(parts, job.Prompt)
	}
	merged.Prompt = coalescedPrompt(parts)
	return merged
}

func coalescedPrompt(parts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The following %d messages were sent in order. Treat them as one request; later messages override earlier messages on conflict.\n\n", len(parts))
	for i, part := range parts {
		fmt.Fprintf(&b, "%d. %s\n", i+1, strings.ReplaceAll(strings.TrimSpace(part), "\n", "\n   "))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func jobMessageCount(job state.Job) int {
	if len(job.SourceMessageIDs) > 0 {
		return len(job.SourceMessageIDs)
	}
	if job.ReplyToMessageID != 0 {
		return 1
	}
	if len(job.UpdateIDs) > 1 {
		return len(job.UpdateIDs)
	}
	return 1
}

// dispatchControl applies command barriers at the head of idle lanes. Commands
// are never merged into task prompts or sent to cake.
func (b *Bridge) dispatchControl(d *state.Data, s *scheduler) error {
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		for lane.Active == nil && !lane.Compacting && !lane.Held && len(lane.Pending) > 0 && lane.Pending[0].Kind == state.JobNew {
			job := lane.Pending[0]
			lane.Pending = lane.Pending[1:]
			delete(d.Sessions, name)
			b.replyTo(b.replyChat(job.ChatID), "Started a fresh conversation.", job.ReplyToMessageID, name)
			if err := b.Store.Save(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *scheduler) interrupt() {
	for _, run := range s.running {
		run.interrupted = true
		run.cancel()
	}
	for _, comp := range s.compacting {
		comp.canceling = true
		comp.cancel()
	}
}

func (s *scheduler) nextReady(d *state.Data) (string, bool) {
	names := s.names
	for offset := 0; offset < len(names); offset++ {
		idx := (s.next + offset) % len(names)
		name := names[idx]
		lane := d.Lanes[name]
		if lane == nil || lane.Held || lane.Active != nil || lane.Compacting {
			continue
		}
		if s.running[name] != nil || s.compacting[name] != nil {
			continue
		}
		if len(lane.Pending) == 0 || lane.Pending[0].Kind != "" {
			continue
		}
		s.next = (idx + 1) % len(names)
		return name, true
	}
	return "", false
}

func (b *Bridge) poll(ctx context.Context, offset int64, out chan<- batch) {
	for ctx.Err() == nil {
		updates, err := b.Telegram.GetUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.Logger.Printf("Telegram polling failed: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		if len(updates) == 0 {
			continue
		}
		// Telegram normally orders updates; sort defensively before advancing offset.
		sort.Slice(updates, func(i, j int) bool { return updates[i].UpdateID < updates[j].UpdateID })
		v := batch{updates: updates, ack: make(chan int64, 1)}
		select {
		case out <- v:
		case <-ctx.Done():
			return
		}
		select {
		case offset = <-v.ack:
		case <-ctx.Done():
			return
		}
	}
}

func (b *Bridge) reply(chat int64, text string) {
	b.replyTo(chat, text, 0, "")
}

// projectLabel returns the visible destination for a project-addressed reply.
// A single-project chat omits it because there is no ambiguity.
func (b *Bridge) projectLabel(project string) string {
	if project == "" || len(b.Config.Projects) < 2 {
		return ""
	}
	return project + " · "
}

// replyTo queues chunked text with an optional source message and project. The
// project is recorded only after Telegram returns the sent message id. With
// several projects configured, the destination label keeps later messages
// recognizable even when the user has switched context.
func (b *Bridge) replyTo(chat int64, text string, replyToMessageID int64, project string) {
	b.queueReply(chat, text, replyToMessageID, project, nil)
}

// replyKeyboard attaches an inline keyboard to the first chunk of a reply.
func (b *Bridge) replyKeyboard(chat int64, text string, replyToMessageID int64, project string, buttons [][]state.Button) {
	b.queueReply(chat, text, replyToMessageID, project, buttons)
}

func (b *Bridge) queueReply(chat int64, text string, replyToMessageID int64, project string, buttons [][]state.Button) {
	text = b.projectLabel(project) + text
	for i, chunk := range telegram.Split(text) {
		reply := state.Reply{
			ChatID:           chat,
			Text:             chunk,
			ReplyToMessageID: replyToMessageID,
			Project:          project,
		}
		if i == 0 {
			reply.Buttons = buttons
		}
		b.Store.Data.Outbox = append(b.Store.Data.Outbox, reply)
	}
}

func (b *Bridge) sendReply(ctx context.Context, reply state.Reply) ([]telegram.Message, error) {
	if len(reply.Buttons) == 0 {
		return b.Telegram.SendMessage(ctx, reply.ChatID, reply.Text, reply.ReplyToMessageID)
	}
	keyboard := make([][]telegram.InlineKeyboardButton, 0, len(reply.Buttons))
	for _, row := range reply.Buttons {
		buttons := make([]telegram.InlineKeyboardButton, 0, len(row))
		for _, button := range row {
			if button.Text == "" || button.CallbackData == "" {
				continue
			}
			buttons = append(buttons, telegram.InlineKeyboardButton{Text: button.Text, CallbackData: button.CallbackData})
		}
		if len(buttons) > 0 {
			keyboard = append(keyboard, buttons)
		}
	}
	if len(keyboard) == 0 {
		return b.Telegram.SendMessage(ctx, reply.ChatID, reply.Text, reply.ReplyToMessageID)
	}
	return b.Telegram.SendMessageWithKeyboard(ctx, reply.ChatID, reply.Text, reply.ReplyToMessageID, keyboard)
}

func (b *Bridge) replyChat(chat int64) int64 {
	if chat == 0 {
		return b.Config.OwnerID
	}
	return chat
}

func projectNames(projects map[string]string) []string {
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

const (
	projectCallbackPrefix = "project:"
	projectCallbackLimit  = 64
	projectButtonsPerRow  = 2

	stopAllCallbackPrefix = "stop-all:"
	stopAllConfirmChoice  = "c"
	stopAllKeepChoice     = "k"
	stopAllTokenBytes     = 8
)

func projectPickerButtons(names []string) [][]state.Button {
	rows := make([][]state.Button, 0, (len(names)+1)/projectButtonsPerRow)
	for _, name := range names {
		data := projectCallbackPrefix + name
		if len(data) > projectCallbackLimit {
			continue
		}
		button := state.Button{Text: name, CallbackData: data}
		if len(rows) == 0 || len(rows[len(rows)-1]) == projectButtonsPerRow {
			rows = append(rows, []state.Button{button})
			continue
		}
		rows[len(rows)-1] = append(rows[len(rows)-1], button)
	}
	return rows
}

func projectButtonCount(rows [][]state.Button) int {
	count := 0
	for _, row := range rows {
		count += len(row)
	}
	return count
}

func projectCallbackName(data string) (string, bool) {
	name, ok := strings.CutPrefix(data, projectCallbackPrefix)
	return name, ok && name != ""
}

func newStopToken() (string, error) {
	var raw [stopAllTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func stopAllCallback(data string) (choice, token string, ok bool) {
	rest, found := strings.CutPrefix(data, stopAllCallbackPrefix)
	if !found {
		return "", "", false
	}
	choice, token, found = strings.Cut(rest, ":")
	if !found || token == "" || (choice != stopAllConfirmChoice && choice != stopAllKeepChoice) {
		return "", "", false
	}
	return choice, token, true
}

// stopAllSignature binds a confirmation to the exact work shown. A changed
// active turn, queue, or held lane invalidates the old buttons.
func stopAllSignature(d *state.Data, s *scheduler) string {
	h := sha256.New()
	for _, name := range s.names {
		lane := d.Lanes[name]
		_, running := s.running[name]
		_, compacting := s.compacting[name]
		fmt.Fprintf(h, "name=%q;running=%t;compacting=%t;", name, running, compacting)
		if lane == nil {
			h.Write([]byte("lane=nil;"))
			continue
		}
		fmt.Fprintf(h, "held=%t;lane_compacting=%t;active=%+v;pending=%+v;", lane.Held, lane.Compacting, lane.Active, lane.Pending)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func stopAllPrompt(d *state.Data, s *scheduler) (string, bool) {
	lines := []string{"Stop all projects?"}
	affected := 0
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		status := laneStatus(lane)
		if status == "ready" {
			continue
		}
		affected++
		lines = append(lines, name+": "+status)
	}
	if affected == 0 {
		return "No active task or queued messages. Nothing to stop.", false
	}
	lines = append(lines, "This cancels active work and clears every queue. Completed work is not undone.")
	return strings.Join(lines, "\n"), true
}

func (b *Bridge) requestStopAll(m *telegram.Message, d *state.Data, s *scheduler) {
	s.stopAll = nil
	text, ok := stopAllPrompt(d, s)
	if !ok {
		b.replyTo(m.Chat.ID, text, m.MessageID, "")
		return
	}
	token, err := newStopToken()
	if err != nil {
		b.Logger.Printf("stop-all confirmation token failed: %v", err)
		b.replyTo(m.Chat.ID, "Could not prepare the confirmation. Nothing was stopped.", m.MessageID, "")
		return
	}
	s.stopAll = &stopAllConfirmation{token: token, snapshot: stopAllSignature(d, s)}
	buttons := [][]state.Button{{
		{Text: "Stop all projects", CallbackData: stopAllCallbackPrefix + stopAllConfirmChoice + ":" + token},
		{Text: "Keep working", CallbackData: stopAllCallbackPrefix + stopAllKeepChoice + ":" + token},
	}}
	b.replyKeyboard(m.Chat.ID, text, m.MessageID, "", buttons)
}

func (b *Bridge) sendProjectPicker(m *telegram.Message, d *state.Data, s *scheduler) {
	if len(s.names) == 1 {
		b.replyTo(m.Chat.ID, "Current project: "+d.DefaultLane+"\nProjects: "+strings.Join(s.names, ", "), m.MessageID, "")
		return
	}
	buttons := projectPickerButtons(s.names)
	text := "Current project: " + d.DefaultLane + "\nTap a project to switch. Queued work is unchanged."
	if projectButtonCount(buttons) < len(s.names) {
		text += "\nSome aliases are too long for buttons; use /switch <name>."
	}
	b.replyKeyboard(m.Chat.ID, text, m.MessageID, "", buttons)
}

func callbackAllowed(cq *telegram.CallbackQuery, owner int64) bool {
	return cq != nil && cq.ID != "" && cq.From != nil && cq.From.ID == owner &&
		cq.Message != nil && cq.Message.Chat.Type == "private" && cq.Message.Chat.ID == owner
}

func (b *Bridge) handleCallback(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler) {
	if strings.HasPrefix(cq.Data, stopAllCallbackPrefix) {
		choice, token, ok := stopAllCallback(cq.Data)
		if !ok {
			b.answerCallback(ctx, cq.ID, "Unknown confirmation action.")
			return
		}
		b.handleStopAllCallback(ctx, cq, d, s, choice, token)
		return
	}
	name, ok := projectCallbackName(cq.Data)
	if !ok {
		b.answerCallback(ctx, cq.ID, "Unknown picker action.")
		return
	}
	if !projectConfigured(name, s.names) {
		b.answerCallback(ctx, cq.ID, "That project is no longer configured. Use /switch.")
		return
	}
	d.DefaultLane = name
	b.replyTo(cq.Message.Chat.ID, "Default project set to "+b.Config.Projects[name]+". Queued work is unchanged.", cq.Message.MessageID, "")
	b.answerCallback(ctx, cq.ID, "Switched to "+name+".")
}

func (b *Bridge) handleStopAllCallback(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler, choice, token string) {
	pending := s.stopAll
	if pending == nil || pending.token != token {
		b.replyTo(cq.Message.Chat.ID, "That confirmation expired. Run /stop all again.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Confirmation expired.")
		return
	}
	s.stopAll = nil
	if choice == stopAllKeepChoice {
		b.replyTo(cq.Message.Chat.ID, "Kept working. Nothing was stopped.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Nothing was stopped.")
		return
	}
	if stopAllSignature(d, s) != pending.snapshot {
		b.replyTo(cq.Message.Chat.ID, "Work changed since the confirmation was shown. Nothing was stopped. Run /stop all again.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Work changed; nothing was stopped.")
		return
	}
	active := b.cancelAll(d, s)
	if active {
		b.replyTo(cq.Message.Chat.ID, "Cancellation requested for all lanes; queued messages were cleared. Completed work is not undone.", cq.Message.MessageID, "")
	} else {
		b.replyTo(cq.Message.Chat.ID, "No active task. All queues were cleared.", cq.Message.MessageID, "")
	}
	b.answerCallback(ctx, cq.ID, "Stop requested for all projects.")
}

func (b *Bridge) answerCallback(ctx context.Context, id, text string) {
	if id == "" {
		return
	}
	go func() {
		answerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := b.Telegram.AnswerCallbackQuery(answerCtx, id, text); err != nil && answerCtx.Err() == nil {
			b.Logger.Printf("Telegram callback answer failed: %v", err)
		}
	}()
}

// routeMessage applies deterministic routing in precedence order: reply, alias
// prefix, default lane. It never mutates the default lane or calls a model.
func routeMessage(m *telegram.Message, d *state.Data, projects []string, routing config.Routing) (project, prompt string) {
	text := strings.TrimSpace(m.Text)
	if routing.Reply && m.ReplyToMessage != nil {
		if project, ok := d.ReplyProject(m.ReplyToMessage.MessageID); ok && projectConfigured(project, projects) {
			return project, text
		}
	}
	if routing.Prefix {
		if project, prompt, ok := aliasPrefix(text, projects); ok {
			return project, prompt
		}
	}
	return d.DefaultLane, text
}

func aliasPrefix(text string, projects []string) (project, prompt string, ok bool) {
	i := strings.IndexByte(text, ':')
	if i <= 0 {
		return "", "", false
	}
	candidate := text[:i]
	match := ""
	for _, name := range projects {
		if name == candidate {
			match = name
			break
		}
		if match == "" && strings.EqualFold(name, candidate) {
			match = name
		}
	}
	if match == "" {
		return "", "", false
	}
	return match, strings.TrimSpace(text[i+1:]), true
}

func projectConfigured(project string, projects []string) bool {
	for _, name := range projects {
		if name == project {
			return true
		}
	}
	return false
}

// commandTarget resolves the project a slash command acts on. A valid explicit
// project argument wins, then a reply to a recorded bot message, then the
// current project. Commands honor routing.reply like ordinary replies.
func (b *Bridge) commandTarget(m *telegram.Message, d *state.Data, s *scheduler, arg string) (string, bool) {
	if arg != "" {
		if !projectConfigured(arg, s.names) {
			b.replyTo(m.Chat.ID, "Unknown project. Use /project to list configured projects.", m.MessageID, "")
			return "", false
		}
		return arg, true
	}
	if b.Config.Routing.Reply && m.ReplyToMessage != nil {
		if project, ok := d.ReplyProject(m.ReplyToMessage.MessageID); ok {
			if projectConfigured(project, s.names) {
				return project, true
			}
			b.replyTo(m.Chat.ID, "This reply is linked to a project that is no longer configured. Send the command with a project name.", m.MessageID, "")
			return "", false
		}
	}
	return d.DefaultLane, true
}

func fieldArg(fields []string) string {
	if len(fields) == 2 {
		return fields[1]
	}
	return ""
}

// compactionNotice turns one compactor result into a user-facing line. A no-op
// is silent; failures leave the conversation unchanged and never alter the
// turn's outcome.
func (b *Bridge) compactionNotice(sessionID string, res compact.Result) string {
	if res.Canceled {
		b.Logger.Printf("context compaction canceled for session %s", sessionID)
		return ""
	}
	if res.Err != nil {
		b.Logger.Printf("context compaction failed for session %s: %v", sessionID, res.Err)
		return "Context compaction failed; the conversation is unchanged."
	}
	if res.ExitCode != 0 {
		b.Logger.Printf("context compaction failed for session %s (exit %d): %s", sessionID, res.ExitCode, res.Stderr)
		return "Context compaction failed; the conversation is unchanged."
	}
	doc := res.Document
	if doc == nil {
		b.Logger.Printf("context compaction returned no document for session %s", sessionID)
		return "Context compaction failed; the conversation is unchanged."
	}
	if !doc.Compacted {
		b.Logger.Printf("context compaction skipped for session %s: %s", sessionID, doc.Reason)
		return ""
	}
	if !doc.InPlace || doc.SessionID != sessionID || (doc.SourceSessionID != "" && doc.SourceSessionID != sessionID) {
		b.Logger.Printf("context compaction result did not match session %s (in_place=%v source=%s result=%s)", sessionID, doc.InPlace, doc.SourceSessionID, doc.SessionID)
		return "Context compaction was not applied; the conversation is unchanged."
	}
	b.Logger.Printf("context compacted: session=%s before=%d after=%d checkpoint=%s", sessionID, doc.BeforeTokens, doc.AfterTokens, doc.CheckpointID)
	if doc.BeforeTokens <= 0 && doc.AfterTokens <= 0 {
		return "Context compacted."
	}
	return fmt.Sprintf("Context compacted: ~%d → ~%d estimated tokens.", doc.BeforeTokens, doc.AfterTokens)
}

func (b *Bridge) handle(u telegram.Update, d *state.Data, s *scheduler) {
	m := u.Message
	reply := func(text string) {
		b.replyTo(m.Chat.ID, text, m.MessageID, "")
	}
	replyProject := func(text, project string) {
		b.replyTo(m.Chat.ID, text, m.MessageID, project)
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		reply("Send a text message; attachments and voice messages are not supported yet.")
		return
	}
	fields := strings.Fields(text)
	command := strings.SplitN(fields[0], "@", 2)[0]
	switch command {
	case "/start", "/help":
		reply("Send a task to work in the default project. Follow-ups continue its conversation. Consecutive queued tasks run as one turn; later messages win.\n/project [name] — show project buttons or set the default project\n/switch [name] — alias for /project\n/new [project] — start a fresh conversation after pending work\n/status — current project first, other projects below\n/queue — alias for /status\n/resume [project|all] — release held lanes and run pending messages (alias /continue)\n/stop [project|all] — stop lanes and clear queues; all confirms first (alias /cancel)\n/retry — resend failed replies (may duplicate)\n/help — this help\nWith several projects, project replies start with the project name.")
	case "/project", "/switch":
		if len(fields) == 1 {
			b.sendProjectPicker(m, d, s)
			return
		}
		if len(fields) != 2 {
			reply("Usage: " + command + " [name]")
			return
		}
		path, ok := b.Config.Projects[fields[1]]
		if !ok {
			reply("Unknown project. Use /project to list configured projects.")
			return
		}
		d.DefaultLane = fields[1]
		reply("Default project set to " + path + ". Queued work is unchanged.")
	case "/new":
		if len(fields) > 2 {
			reply("Usage: /new [project]")
			return
		}
		target, ok := b.commandTarget(m, d, s, fieldArg(fields))
		if !ok {
			return
		}
		lane, ok := d.Lanes[target]
		if !ok || lane == nil {
			reply("Unknown project. Use /project to list configured projects.")
			return
		}
		if lane.Held {
			replyProject("Paused after a failed task. Use /resume "+target+" to resume its pending messages or /stop "+target+" to reset it.", target)
			return
		}
		if lane.Active == nil && !lane.Compacting && len(lane.Pending) == 0 {
			delete(d.Sessions, target)
			replyProject("Started a fresh conversation.", target)
			return
		}
		if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
			replyProject(fmt.Sprintf("Queue is full (%d messages). Wait or use /stop %s.", b.Config.Lanes.MaxPendingPerProject, target), target)
			return
		}
		lane.Pending = append(lane.Pending, state.Job{
			UpdateIDs:        []int64{u.UpdateID},
			SourceMessageIDs: []int64{m.MessageID},
			ChatID:           m.Chat.ID,
			Project:          target,
			ReplyToMessageID: m.MessageID,
			Kind:             state.JobNew,
		})
		replyProject("Queued /new after its pending work.", target)
	case "/status", "/queue":
		reply(statusText(d, s.names))
	case "/retry":
		if len(d.FailedReplies) == 0 {
			reply("No failed replies.")
			return
		}
		d.Outbox = append(d.Outbox, d.FailedReplies...)
		d.FailedReplies = nil
	case "/resume", "/continue":
		if len(fields) > 2 {
			reply("Usage: " + command + " [project|all]")
			return
		}
		if len(fields) == 2 && fields[1] == "all" {
			resumed := 0
			for _, name := range s.names {
				if lane := d.Lanes[name]; lane != nil && lane.Held {
					lane.Held = false
					resumed++
				}
			}
			if resumed == 0 {
				reply("No held lanes.")
			} else {
				reply(fmt.Sprintf("Resumed %d held lane(s).", resumed))
			}
			return
		}
		target, ok := b.commandTarget(m, d, s, fieldArg(fields))
		if !ok {
			return
		}
		lane, ok := d.Lanes[target]
		if !ok || lane == nil {
			reply("Unknown project. Use /project to list configured projects.")
			return
		}
		if !lane.Held {
			replyProject("Not held.", target)
			return
		}
		lane.Held = false
		if len(lane.Pending) == 0 {
			replyProject("Resumed. It has no pending messages.", target)
		} else {
			replyProject("Resumed. Its pending messages will run now.", target)
		}
	case "/stop", "/cancel":
		if len(fields) > 2 {
			reply("Usage: " + command + " [project|all]")
			return
		}
		if len(fields) == 2 && fields[1] == "all" {
			b.requestStopAll(m, d, s)
			return
		}
		target, ok := b.commandTarget(m, d, s, fieldArg(fields))
		if !ok {
			return
		}
		active := b.cancelLane(d, s, target)
		if active {
			replyProject("Cancellation requested; queued messages were cleared. Completed work is not undone.", target)
		} else {
			replyProject("No active task. Its queue was cleared.", target)
		}
	default:
		if strings.HasPrefix(text, "/") {
			reply("Unknown command. Use /help.")
			return
		}
		project, prompt := routeMessage(m, d, s.names, b.Config.Routing)
		b.enqueueTask(d, s, m, u.UpdateID, project, prompt, "Task queued.")
	}
}

func (b *Bridge) enqueueTask(d *state.Data, s *scheduler, m *telegram.Message, updateID int64, project, prompt, ack string) bool {
	lane := d.Lanes[project]
	if lane == nil {
		b.replyTo(m.Chat.ID, "The selected project is unavailable. Use /project to select a configured project.", m.MessageID, "")
		return false
	}
	if prompt == "" {
		b.replyTo(m.Chat.ID, "Send a task after the project prefix.", m.MessageID, project)
		return false
	}
	if lane.Held {
		b.replyTo(m.Chat.ID, "Paused after a failed task. Use /resume "+project+" to resume its pending messages or /stop "+project+" to reset it.", m.MessageID, project)
		return false
	}
	if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
		b.replyTo(m.Chat.ID, fmt.Sprintf("Queue is full (%d messages). Wait or use /stop %s.", b.Config.Lanes.MaxPendingPerProject, project), m.MessageID, project)
		return false
	}
	joined := b.Config.Lanes.Coalesce && len(lane.Pending) > 0 && lane.Pending[len(lane.Pending)-1].Kind == ""
	job := state.Job{
		UpdateIDs:        []int64{updateID},
		ChatID:           m.Chat.ID,
		Project:          project,
		Prompt:           prompt,
		ReplyToMessageID: m.MessageID,
	}
	if m.MessageID > 0 {
		job.SourceMessageIDs = []int64{m.MessageID}
	}
	lane.Pending = append(lane.Pending, job)
	if !joined {
		b.replyTo(m.Chat.ID, ack, m.MessageID, project)
	}
	return true
}

func (b *Bridge) handleEdited(u telegram.Update, d *state.Data, s *scheduler) {
	m := u.EditedMessage
	reply := func(text string) {
		b.replyTo(m.Chat.ID, text, m.MessageID, "")
	}
	replyProject := func(text, project string) {
		b.replyTo(m.Chat.ID, text, m.MessageID, project)
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		reply("Send a text message; attachments and voice messages are not supported yet.")
		return
	}
	if strings.HasPrefix(text, "/") {
		reply("Edited commands are not supported. Send the command as a new message.")
		return
	}
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		for i := range lane.Pending {
			job := &lane.Pending[i]
			if !jobHasMessage(*job, m.MessageID) {
				continue
			}
			if job.Kind != "" {
				replyProject("That queued command cannot be edited. Use /stop "+name+" to drop it.", name)
				return
			}
			prompt := editedPrompt(text, name, b.Config.Routing)
			if prompt == "" {
				replyProject("Send a task after the project prefix.", name)
				return
			}
			job.Prompt = prompt
			replyProject("Updated the queued message.", name)
			return
		}
	}
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil || lane.Active == nil || !jobHasMessage(*lane.Active, m.MessageID) {
			continue
		}
		project, prompt := routeMessage(m, d, s.names, b.Config.Routing)
		b.enqueueTask(d, s, m, u.UpdateID, project, prompt, "Edited message queued.")
		return
	}
	reply("That message is no longer queued. Send it as a new message if needed.")
}

func editedPrompt(text, project string, routing config.Routing) string {
	text = strings.TrimSpace(text)
	if routing.Prefix {
		if match, prompt, ok := aliasPrefix(text, []string{project}); ok && match == project {
			return prompt
		}
	}
	return text
}

func jobHasMessage(job state.Job, messageID int64) bool {
	if messageID <= 0 {
		return false
	}
	if job.ReplyToMessageID == messageID {
		return true
	}
	for _, id := range job.SourceMessageIDs {
		if id == messageID {
			return true
		}
	}
	return false
}

func statusText(d *state.Data, names []string) string {
	current := d.DefaultLane
	lines := []string{"Current project: " + current}
	currentSeen := false
	for _, name := range names {
		if name == current {
			lines = append(lines, statusLaneLine(name, d.Lanes[name]))
			currentSeen = true
			break
		}
	}
	if !currentSeen {
		lines = append(lines, statusLaneLine(current, d.Lanes[current]))
	}
	others := make([]string, 0, len(names))
	for _, name := range names {
		if name != current {
			others = append(others, statusLaneLine(name, d.Lanes[name]))
		}
	}
	if len(others) > 0 {
		lines = append(lines, "Other projects:")
		lines = append(lines, others...)
	}
	lines = append(lines, fmt.Sprintf("Failed or uncertain replies: %d", len(d.FailedReplies)))
	return strings.Join(lines, "\n")
}

func statusLaneLine(name string, lane *state.Lane) string {
	line := name + ": " + laneStatus(lane)
	if lane != nil && len(lane.Pending) > 0 {
		line += ", next: " + statusPreview(lane.Pending[0].Label())
	}
	return line
}

const statusPreviewRunes = 60

func statusPreview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= statusPreviewRunes {
		return text
	}
	return string(runes[:statusPreviewRunes-1]) + "…"
}

func laneStatus(lane *state.Lane) string {
	if lane == nil {
		return "unavailable"
	}
	parts := make([]string, 0, 3)
	if lane.Compacting {
		parts = append(parts, "summarizing context")
	} else if lane.Active != nil {
		parts = append(parts, "working")
	}
	if lane.Held {
		parts = append(parts, "paused after an error")
	}
	if len(lane.Pending) > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", len(lane.Pending)))
	}
	if len(parts) == 0 {
		return "ready"
	}
	return strings.Join(parts, ", ")
}

func (b *Bridge) cancelLane(d *state.Data, s *scheduler, name string) bool {
	active := false
	if run := s.running[name]; run != nil {
		run.canceling = true
		run.cancel()
		active = true
	}
	if comp := s.compacting[name]; comp != nil {
		comp.canceling = true
		comp.cancel()
		active = true
	}
	lane := d.Lanes[name]
	if lane != nil {
		lane.Pending = nil
		lane.Held = false
	}
	return active
}

func (b *Bridge) cancelAll(d *state.Data, s *scheduler) bool {
	active := false
	for _, name := range s.names {
		if b.cancelLane(d, s, name) {
			active = true
		}
	}
	return active
}

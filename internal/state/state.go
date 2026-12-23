// Package state stores the bridge's durable work and session state.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type Job struct {
	ThreadID  int64   `json:"thread_id,omitempty"`
	UpdateIDs []int64 `json:"update_ids,omitempty"`
	// UpdateID is a decode-only legacy field. MigrateLanes moves it into
	// UpdateIDs and clears it; it remains so older state decodes under
	// DisallowUnknownFields.
	UpdateID         int64   `json:"update_id,omitempty"`
	SourceMessageIDs []int64 `json:"source_message_ids,omitempty"`
	ChatID           int64   `json:"chat_id"`
	Project          string  `json:"project"`
	Prompt           string  `json:"prompt"`
	// PrefixStripped records that an alias prefix was removed when this job
	// was routed, so editing the source message strips it the same way.
	PrefixStripped   bool     `json:"prefix_stripped,omitempty"`
	ReplyToMessageID int64    `json:"reply_to_message_id,omitempty"`
	Attachments      []string `json:"attachments,omitempty"`
	Images           []string `json:"images,omitempty"`
	Kind             string   `json:"kind,omitempty"`
	Retry            bool     `json:"retry,omitempty"`
}

// JobNew is a queued /new command. An empty Kind is an ordinary task.
const JobNew = "new"

func (j Job) Label() string {
	if j.Kind == JobNew {
		return "/new"
	}
	return j.Prompt
}

// FailedJob is a turn that failed and can be retried without retyping its prompt.
type FailedJob struct {
	Job   Job    `json:"job"`
	Error string `json:"error,omitempty"`
	// FailedAt and SessionID are decode-only legacy fields. MigrateLanes clears
	// them; they remain so older state decodes under DisallowUnknownFields.
	FailedAt  int64  `json:"failed_at,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// TurnSummary is the bounded telemetry retained for the last completed turn.
type TurnSummary struct {
	DurationMS        uint64   `json:"duration_ms,omitempty"`
	TurnCount         uint32   `json:"turn_count,omitempty"`
	ToolCallCount     uint32   `json:"tool_call_count,omitempty"`
	InputTokens       uint64   `json:"input_tokens,omitempty"`
	CachedInputTokens uint64   `json:"cached_input_tokens,omitempty"`
	OutputTokens      uint64   `json:"output_tokens,omitempty"`
	ReasoningTokens   uint64   `json:"reasoning_tokens,omitempty"`
	TotalTokens       uint64   `json:"total_tokens,omitempty"`
	DenialCount       int      `json:"denial_count,omitempty"`
	PermissionDenials []string `json:"permission_denials,omitempty"`
	Model             string   `json:"model,omitempty"`
	ModelConfig       string   `json:"model_config,omitempty"`
}

type Lane struct {
	// PauseID is a decode-only legacy field. MigrateLanes clears it; it remains
	// so older state decodes under DisallowUnknownFields.
	PauseID  int64        `json:"pause_update_id,omitempty"`
	Pending  []Job        `json:"pending,omitempty"`
	Active   *Job         `json:"active,omitempty"`
	LastTurn *TurnSummary `json:"last_turn,omitempty"`
	Failed   *FailedJob   `json:"failed,omitempty"`
	// Compacting is legacy state written by releases that ran cake-compact;
	// MigrateLanes clears it.
	Compacting bool `json:"compacting,omitempty"`
	// Held is a decode-only legacy field from versions that paused a lane after
	// a failure. MigrateLanes clears it; it remains so older state decodes under
	// DisallowUnknownFields.
	Held bool `json:"held,omitempty"`
}

type Button struct {
	URL          string `json:"url,omitempty"`
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type Reply struct {
	ThreadID         int64      `json:"thread_id,omitempty"`
	ReceiptID        int64      `json:"receipt_id,omitempty"`
	BurstID          int64      `json:"burst_id,omitempty"`
	EditID           int64      `json:"edit_id,omitempty"`
	Directory        bool       `json:"directory,omitempty"`
	PinID            int64      `json:"pin_id,omitempty"`
	ChatID           int64      `json:"chat_id"`
	Text             string     `json:"text"`
	ParseMode        string     `json:"parse_mode,omitempty"`
	ReplyToMessageID int64      `json:"reply_to_message_id,omitempty"`
	Project          string     `json:"project,omitempty"`
	Buttons          [][]Button `json:"buttons,omitempty"`
	NoticeKey        string     `json:"-"`
}

// ReplyEntry records a bot message that routes a reply back to a project.
type ReplyEntry struct {
	MessageID int64  `json:"message_id"`
	Project   string `json:"project"`
}

// ReplyIndexLimit bounds the durable reply index. Reply routing only needs a
// recent window of bot messages; the oldest entry is evicted first and an
// evicted reply falls back to the destination picker.
const ReplyIndexLimit = 200

// Choice is an acknowledged update awaiting an explicit destination.
type Choice struct {
	UpdateID    int64             `json:"update_id"`
	MessageID   int64             `json:"message_id"`
	ThreadID    int64             `json:"thread_id,omitempty"`
	Command     string            `json:"command,omitempty"`
	Text        string            `json:"text,omitempty"`
	Attachments []string          `json:"attachments,omitempty"`
	Images      []string          `json:"images,omitempty"`
	Projects    []string          `json:"projects"`
	Snapshots   map[string]string `json:"snapshots,omitempty"`
	CreatedAt   int64             `json:"created_at,omitempty"`
}

type BurstReceipt struct {
	BurstID   int64 `json:"burst_id"`
	MessageID int64 `json:"message_id"`
}

type Data struct {
	SchemaVersion int               `json:"schema_version"`
	Choices       map[string]Choice `json:"choices,omitempty"`
	// A zero thread ID records creation intent before contacting Telegram.
	Topics          map[string]int64        `json:"topics,omitempty"`
	BotID           int64                   `json:"bot_id,omitempty"`
	BotUsername     string                  `json:"bot_username,omitempty"`
	DirectoryID     int64                   `json:"directory_id,omitempty"`
	Receipts        map[string]BurstReceipt `json:"burst_receipts,omitempty"`
	OwnerID         int64                   `json:"owner_id,omitempty"`
	ProjectPaths    map[string]string       `json:"project_paths,omitempty"`
	PendingDelivery *Reply                  `json:"pending_delivery,omitempty"`
	FailedReplies   []Reply                 `json:"failed_replies,omitempty"`
	Offset          int64                   `json:"offset"`
	DefaultLane     string                  `json:"default_lane,omitempty"`
	ReplyIndex      []ReplyEntry            `json:"reply_index,omitempty"`
	Sessions        map[string]string       `json:"sessions"`
	Lanes           map[string]*Lane        `json:"lanes,omitempty"`
	Outbox          []Reply                 `json:"outbox"`

	// Legacy global queue fields, read once and cleared by MigrateLanes. They
	// remain decode-only compatibility shims for DisallowUnknownFields.
	Project string `json:"project,omitempty"`
	Queue   []Job  `json:"queue,omitempty"`
	Active  *Job   `json:"active,omitempty"`
}

// Store is used by a single event loop. Close releases its exclusive process lock.
type Store struct {
	Data Data
	path string
	lock *os.File
}

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := openRegular(path+".lock", syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock state (another bridge may be running): %w", err)
	}
	s := &Store{path: path, lock: lock, Data: Data{SchemaVersion: CurrentSchemaVersion, Sessions: make(map[string]string)}}
	migrated := false
	f, err := openRegular(path, syscall.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open state: %w", err)
	}
	contents, err := io.ReadAll(f)
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		var version int
		var data Data
		version, data, err = decodeState(contents)
		if err == nil {
			s.Data = data
			if version < CurrentSchemaVersion {
				if e := backupState(path, contents, version); e != nil {
					err = fmt.Errorf("back up state before schema migration: %w", e)
				}
			}
		}
		if err == nil {
			s.Data.SchemaVersion = CurrentSchemaVersion
			migrated = version < CurrentSchemaVersion
		}
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("read state: %w", err)
	}
	if s.Data.Sessions == nil {
		s.Data.Sessions = make(map[string]string)
	}
	now := time.Now()
	if migrated {
		for token, choice := range s.Data.Choices {
			if choice.CreatedAt == 0 {
				choice.CreatedAt = now.Unix()
				s.Data.Choices[token] = choice
			}
		}
	}
	s.Data.Prune(now)
	return s, nil
}

func openRegular(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("state path is not a regular file")
	}
	if err == nil {
		err = f.Chmod(0600)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Save atomically replaces the state and syncs both its contents and directory.
// A sync failure is returned even if the rename has already taken effect.
func (s *Store) Save() error {
	if s.lock == nil {
		return errors.New("state store is closed")
	}
	if s.Data.SchemaVersion == 0 {
		s.Data.SchemaVersion = CurrentSchemaVersion
	}
	if s.Data.SchemaVersion != CurrentSchemaVersion {
		return fmt.Errorf("refuse to save state schema version %d; this release supports version %d", s.Data.SchemaVersion, CurrentSchemaVersion)
	}
	if info, err := os.Lstat(s.path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("state path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	contents, err := json.MarshalIndent(s.Data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(contents, '\n')); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	return syncDir(dir)
}

func (s *Store) Close() error {
	if s.lock == nil {
		return nil
	}
	err := s.lock.Close()
	s.lock = nil
	return err
}

// RecordReply appends or refreshes a bot message in the bounded reply index.
func (d *Data) RecordReply(messageID int64, project string) {
	if messageID <= 0 || project == "" {
		return
	}
	for i := range d.ReplyIndex {
		if d.ReplyIndex[i].MessageID == messageID {
			d.ReplyIndex = append(d.ReplyIndex[:i], d.ReplyIndex[i+1:]...)
			break
		}
	}
	d.ReplyIndex = append(d.ReplyIndex, ReplyEntry{MessageID: messageID, Project: project})
	d.TrimReplyIndex()
}

// ReplyProject returns the project recorded for a bot message.
func (d *Data) ReplyProject(messageID int64) (string, bool) {
	for i := len(d.ReplyIndex) - 1; i >= 0; i-- {
		if d.ReplyIndex[i].MessageID == messageID {
			return d.ReplyIndex[i].Project, true
		}
	}
	return "", false
}

// TrimReplyIndex enforces ReplyIndexLimit, dropping oldest entries first.
func (d *Data) TrimReplyIndex() {
	if len(d.ReplyIndex) <= ReplyIndexLimit {
		return
	}
	trimmed := make([]ReplyEntry, ReplyIndexLimit)
	copy(trimmed, d.ReplyIndex[len(d.ReplyIndex)-ReplyIndexLimit:])
	d.ReplyIndex = trimmed
}

// MigrateLanes moves the one-version legacy global queue into per-project
// lanes. It also creates missing lanes for newly configured projects and fails
// closed when a saved lane or job references a removed project.
func MigrateLanes(d *Data, projects []string, defaultProject string) error {
	configured := make(map[string]bool, len(projects))
	for _, name := range projects {
		configured[name] = true
	}
	if len(configured) == 0 {
		return errors.New("configure at least one project lane")
	}
	if d.Lanes == nil {
		d.Lanes = make(map[string]*Lane)
	}
	for name := range d.Lanes {
		if !configured[name] {
			return fmt.Errorf("saved lane %q is no longer configured", name)
		}
	}
	defaultLane := d.DefaultLane
	if d.Project != "" {
		if defaultLane != "" && defaultLane != d.Project {
			return errors.New("state has conflicting default projects")
		}
		if defaultLane == "" {
			defaultLane = d.Project
		}
	}
	if defaultLane == "" {
		defaultLane = defaultProject
	}
	if !configured[defaultLane] {
		return fmt.Errorf("saved default project %q is no longer configured", defaultLane)
	}
	d.DefaultLane = defaultLane
	for _, name := range projects {
		if d.Lanes[name] == nil {
			d.Lanes[name] = &Lane{}
		}
	}

	legacyDefault := d.Project
	if legacyDefault == "" {
		legacyDefault = d.DefaultLane
	}
	for _, old := range d.Queue {
		job := normalizeJob(old)
		if job.Project == "" {
			job.Project = legacyDefault
		}
		if !configured[job.Project] {
			return fmt.Errorf("queued project %q is no longer configured", job.Project)
		}
		lane := d.Lanes[job.Project]
		lane.Pending = append(lane.Pending, job)
	}
	d.Queue = nil
	if d.Active != nil {
		job := normalizeJob(*d.Active)
		if job.Project == "" {
			job.Project = legacyDefault
		}
		if !configured[job.Project] {
			return fmt.Errorf("active project %q is no longer configured", job.Project)
		}
		lane := d.Lanes[job.Project]
		if lane.Active != nil {
			return fmt.Errorf("lane %q has more than one active job", job.Project)
		}
		lane.Active = &job
		d.Active = nil
	}
	d.Project = ""
	for name, lane := range d.Lanes {
		for i := range lane.Pending {
			job := normalizeJob(lane.Pending[i])
			if job.Project == "" {
				job.Project = name
			}
			if job.Project != name {
				return fmt.Errorf("lane %q contains a job for project %q", name, job.Project)
			}
			if job.Kind != "" && job.Kind != JobNew {
				return fmt.Errorf("lane %q contains unsupported job kind %q", name, job.Kind)
			}
			lane.Pending[i] = job
		}
		if lane.Active != nil {
			job := normalizeJob(*lane.Active)
			if job.Project == "" {
				job.Project = name
			}
			if job.Project != name {
				return fmt.Errorf("lane %q has an active job for project %q", name, job.Project)
			}
			if job.Kind != "" {
				return fmt.Errorf("lane %q has an unsupported active job kind %q", name, job.Kind)
			}
			lane.Active = &job
		}
		lane.PauseID = 0
		lane.Compacting = false
		lane.Held = false
		if lane.Failed != nil {
			lane.Failed.Job = normalizeJob(lane.Failed.Job)
			lane.Failed.FailedAt = 0
			lane.Failed.SessionID = ""
		}
	}
	return nil
}

// ProjectNames returns every project referenced by saved state, including
// legacy queue fields and delivery-only records. Callers sort and compare the
// result with the configured projects.
func (d *Data) ProjectNames() []string {
	names := make(map[string]bool)
	add := func(name string) {
		if name != "" {
			names[name] = true
		}
	}
	for name := range d.ProjectPaths {
		add(name)
	}
	for name := range d.Lanes {
		add(name)
	}
	for name := range d.Sessions {
		add(name)
	}
	for name := range d.Topics {
		add(name)
	}
	for name := range d.Receipts {
		add(name)
	}
	for _, entry := range d.ReplyIndex {
		add(entry.Project)
	}
	for _, reply := range d.Outbox {
		add(reply.Project)
	}
	for _, reply := range d.FailedReplies {
		add(reply.Project)
	}
	if d.PendingDelivery != nil {
		add(d.PendingDelivery.Project)
	}
	for _, choice := range d.Choices {
		for _, name := range choice.Projects {
			add(name)
		}
		for name := range choice.Snapshots {
			add(name)
		}
	}
	legacyDefault := d.Project
	if legacyDefault == "" {
		legacyDefault = d.DefaultLane
	}
	add(d.Project)
	for _, job := range d.Queue {
		name := job.Project
		if name == "" {
			name = legacyDefault
		}
		add(name)
	}
	if d.Active != nil {
		name := d.Active.Project
		if name == "" {
			name = legacyDefault
		}
		add(name)
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	return result
}

// ProjectWork describes unfinished active or queued work that a restart would
// resume for one project. Retained failed-task records are display and action
// state only and do not block retirement. It returns an empty string when the
// project can be retired. Legacy global queue fields are included because they
// are migrated on startup.
func (d *Data) ProjectWork(name string) string {
	if lane := d.Lanes[name]; lane != nil {
		switch {
		case lane.Active != nil:
			return "an active task"
		case len(lane.Pending) > 0:
			return fmt.Sprintf("%d queued message(s)", len(lane.Pending))
		}
	}
	legacyDefault := d.Project
	if legacyDefault == "" {
		legacyDefault = d.DefaultLane
	}
	for _, job := range d.Queue {
		project := job.Project
		if project == "" {
			project = legacyDefault
		}
		if project == name {
			return "a queued legacy message"
		}
	}
	if d.Active != nil {
		project := d.Active.Project
		if project == "" {
			project = legacyDefault
		}
		if project == name {
			return "an active legacy task"
		}
	}
	return ""
}

// RemoveProject deletes every saved record for one project: its path, lane,
// session, topic binding, reply routing, queued delivery, destination-picker
// candidates, and default selection. It refuses while the lane or legacy
// queue still has active or queued work that a restart would resume.
func (d *Data) RemoveProject(name string) error {
	if work := d.ProjectWork(name); work != "" {
		return errors.New(work)
	}
	delete(d.ProjectPaths, name)
	delete(d.Lanes, name)
	delete(d.Sessions, name)
	delete(d.Topics, name)
	delete(d.Receipts, name)
	if d.DefaultLane == name {
		d.DefaultLane = ""
	}
	if d.Project == name {
		d.Project = ""
	}
	if d.PendingDelivery != nil && d.PendingDelivery.Project == name {
		d.PendingDelivery = nil
	}
	d.Outbox = removeProjectReplies(d.Outbox, name)
	d.FailedReplies = removeProjectReplies(d.FailedReplies, name)
	kept := make([]ReplyEntry, 0, len(d.ReplyIndex))
	for _, entry := range d.ReplyIndex {
		if entry.Project != name {
			kept = append(kept, entry)
		}
	}
	d.ReplyIndex = kept
	for token, choice := range d.Choices {
		delete(choice.Snapshots, name)
		if len(choice.Projects) == 0 {
			delete(d.Choices, token)
			continue
		}
		projects := choice.Projects[:0]
		for _, project := range choice.Projects {
			if project != name {
				projects = append(projects, project)
			}
		}
		if len(projects) == 0 {
			delete(d.Choices, token)
			continue
		}
		choice.Projects = projects
		d.Choices[token] = choice
	}
	return nil
}

func removeProjectReplies(replies []Reply, name string) []Reply {
	kept := replies[:0]
	for _, reply := range replies {
		if reply.Project != name {
			kept = append(kept, reply)
		}
	}
	return kept
}

func normalizeJob(j Job) Job {
	if len(j.UpdateIDs) == 0 && j.UpdateID != 0 {
		j.UpdateIDs = []int64{j.UpdateID}
	}
	j.UpdateID = 0
	if len(j.SourceMessageIDs) == 0 && j.ReplyToMessageID != 0 {
		j.SourceMessageIDs = []int64{j.ReplyToMessageID}
	}
	return j
}

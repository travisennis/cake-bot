package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Data.Sessions == nil {
		t.Fatal("nil sessions")
	}
	want := Data{
		SchemaVersion: CurrentSchemaVersion,
		Offset:        42,
		DefaultLane:   "cake",
		BotID:         9,
		BotUsername:   "fixture_bot",
		Topics:        map[string]int64{"cake": 101},
		Sessions:      map[string]string{"cake": "session"},
		ReplyIndex:    []ReplyEntry{{MessageID: 900, Project: "cake"}},
		Lanes: map[string]*Lane{
			"cake": {
				Pending: []Job{{UpdateIDs: []int64{43}, SourceMessageIDs: []int64{8}, ChatID: 1, Project: "cake", Prompt: "hello", PrefixStripped: true, Attachments: []string{"/state/attachments/pending.txt"}, Images: []string{"/state/attachments/pending-photo.jpg"}}},
				Active:  &Job{UpdateIDs: []int64{41}, SourceMessageIDs: []int64{7}, ChatID: 1, Project: "cake", Prompt: "active", Attachments: []string{"/state/attachments/active.txt"}, Images: []string{"/state/attachments/active-photo.jpg"}},
				Failed: &FailedJob{
					Job:       Job{UpdateIDs: []int64{40}, ChatID: 1, Project: "cake", Prompt: "failed", Attachments: []string{"/state/attachments/failed.txt"}},
					Error:     "boom",
					FailedAt:  123,
					SessionID: "old-session",
				},
			},
			"other": {},
		},
		Outbox: []Reply{{
			ChatID: 1, Text: "reply", ReplyToMessageID: 12, Project: "cake",
			Buttons: [][]Button{{{Text: "cake", CallbackData: "project:cake"}}},
		}},
	}
	s.Data = want
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !reflect.DeepEqual(s.Data, want) {
		t.Fatalf("got %#v, want %#v", s.Data, want)
	}
	for p, mode := range map[string]os.FileMode{path: 0600, path + ".lock": 0600, filepath.Dir(path): 0700} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode %o, want %o", p, info.Mode().Perm(), mode)
		}
	}
}

func TestReplyIndexIsBoundedAndPersistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= ReplyIndexLimit+5; i++ {
		s.Data.RecordReply(i, "p")
	}
	if len(s.Data.ReplyIndex) != ReplyIndexLimit {
		t.Fatalf("index length = %d", len(s.Data.ReplyIndex))
	}
	if _, ok := s.Data.ReplyProject(5); ok {
		t.Fatal("oldest entry was not evicted")
	}
	if project, ok := s.Data.ReplyProject(6); !ok || project != "p" {
		t.Fatalf("first retained = %q %t", project, ok)
	}
	if project, ok := s.Data.ReplyProject(ReplyIndexLimit + 5); !ok || project != "p" {
		t.Fatalf("newest = %q %t", project, ok)
	}
	// Refreshing an existing id moves it to the newest position.
	s.Data.RecordReply(6, "other")
	if project, ok := s.Data.ReplyProject(6); !ok || project != "other" {
		t.Fatalf("refreshed = %q %t", project, ok)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if project, ok := s.Data.ReplyProject(ReplyIndexLimit + 5); !ok || project != "p" {
		t.Fatalf("persisted newest = %q %t", project, ok)
	}
	if project, ok := s.Data.ReplyProject(6); !ok || project != "other" {
		t.Fatalf("persisted refreshed = %q %t", project, ok)
	}
}

func TestTrimReplyIndexDropsOldestFirst(t *testing.T) {
	d := Data{ReplyIndex: make([]ReplyEntry, ReplyIndexLimit+3)}
	for i := range d.ReplyIndex {
		d.ReplyIndex[i] = ReplyEntry{MessageID: int64(i + 1), Project: "p"}
	}
	d.TrimReplyIndex()
	if len(d.ReplyIndex) != ReplyIndexLimit || d.ReplyIndex[0].MessageID != 4 || d.ReplyIndex[len(d.ReplyIndex)-1].MessageID != int64(ReplyIndexLimit+3) {
		t.Fatalf("trimmed index = %d entries, first=%d last=%d", len(d.ReplyIndex), d.ReplyIndex[0].MessageID, d.ReplyIndex[len(d.ReplyIndex)-1].MessageID)
	}
}

func TestMigrateLanesLegacyState(t *testing.T) {
	d := Data{
		Project:  "cake",
		Sessions: map[string]string{"cake": "session"},
		Queue: []Job{
			{UpdateID: 43, ChatID: 1, Project: "cake", Prompt: "first", ReplyToMessageID: 8},
			{UpdateID: 44, Project: "other", Prompt: "other"},
			{UpdateID: 45, ChatID: 1, Prompt: "defaulted"},
		},
		Active: &Job{UpdateID: 41, ChatID: 1, Project: "cake", Prompt: "active"},
	}
	if err := MigrateLanes(&d, []string{"cake", "other"}, "cake"); err != nil {
		t.Fatal(err)
	}
	if d.Project != "" || d.DefaultLane != "cake" || d.Queue != nil || d.Active != nil {
		t.Fatalf("legacy fields were not cleared: %#v", d)
	}
	cake := d.Lanes["cake"]
	if cake == nil || len(cake.Pending) != 2 || cake.Active == nil {
		t.Fatalf("cake lane = %#v", cake)
	}
	if got := cake.Pending[0]; !reflect.DeepEqual(got.UpdateIDs, []int64{43}) || got.UpdateID != 0 || got.ReplyToMessageID != 8 || !reflect.DeepEqual(got.SourceMessageIDs, []int64{8}) {
		t.Fatalf("first job = %#v", got)
	}
	if got := cake.Pending[1]; !reflect.DeepEqual(got.UpdateIDs, []int64{45}) || got.Project != "cake" {
		t.Fatalf("defaulted job = %#v", got)
	}
	if got := cake.Active; !reflect.DeepEqual(got.UpdateIDs, []int64{41}) || got.Project != "cake" {
		t.Fatalf("active job = %#v", got)
	}
	if other := d.Lanes["other"]; other == nil || len(other.Pending) != 1 || other.Pending[0].Prompt != "other" {
		t.Fatalf("other lane = %#v", other)
	}
}

func TestMigrateLanesFailsClosedForRemovedProjects(t *testing.T) {
	for _, tc := range []struct {
		name string
		data Data
	}{
		{"lane", Data{Lanes: map[string]*Lane{"gone": {}}}},
		{"queued job", Data{Queue: []Job{{Project: "gone"}}}},
		{"active job", Data{Active: &Job{Project: "gone"}}},
		{"default", Data{DefaultLane: "gone"}},
		{"legacy default", Data{Project: "gone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.data
			if err := MigrateLanes(&d, []string{"p"}, "p"); err == nil {
				t.Fatal("migration accepted a removed project")
			}
		})
	}
}

func TestRemoveProjectClearsOnlyThatProject(t *testing.T) {
	d := Data{
		ProjectPaths:    map[string]string{"cake": "/saved/cake", "notes": "/saved/notes"},
		Lanes:           map[string]*Lane{"cake": {}, "notes": {}},
		Sessions:        map[string]string{"cake": "cake-session", "notes": "notes-session"},
		Topics:          map[string]int64{"cake": 101, "notes": 102},
		Receipts:        map[string]BurstReceipt{"cake": {BurstID: 1, MessageID: 11}, "notes": {BurstID: 2, MessageID: 12}},
		DefaultLane:     "cake",
		ReplyIndex:      []ReplyEntry{{MessageID: 1, Project: "cake"}, {MessageID: 2, Project: "notes"}, {MessageID: 3, Project: "cake"}},
		PendingDelivery: &Reply{Project: "cake", Text: "pending cake"},
		Outbox: []Reply{
			{Project: "cake", Text: "cake reply"},
			{Project: "notes", Text: "notes reply"},
			{Text: "global reply"},
		},
		FailedReplies: []Reply{
			{Project: "cake", Text: "failed cake"},
			{Project: "notes", Text: "failed notes"},
		},
		Choices: map[string]Choice{
			"both":       {Projects: []string{"cake", "notes"}, Snapshots: map[string]string{"cake": "a", "notes": "b"}},
			"only-cake":  {Projects: []string{"cake"}},
			"only-notes": {Projects: []string{"notes"}, Snapshots: map[string]string{"notes": "b"}},
			"empty":      {Snapshots: map[string]string{"cake": "a"}},
		},
	}
	if err := d.RemoveProject("cake"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.ProjectPaths["cake"]; ok {
		t.Fatal("project path was kept")
	}
	if _, ok := d.Lanes["cake"]; ok {
		t.Fatal("lane was kept")
	}
	if _, ok := d.Sessions["cake"]; ok {
		t.Fatal("session was kept")
	}
	if _, ok := d.Topics["cake"]; ok {
		t.Fatal("topic binding was kept")
	}
	if _, ok := d.Receipts["cake"]; ok {
		t.Fatal("burst receipt was kept")
	}
	if d.Receipts["notes"].MessageID != 12 {
		t.Fatal("unrelated burst receipt changed")
	}
	if d.DefaultLane != "" {
		t.Fatalf("default lane = %q, want empty", d.DefaultLane)
	}
	if d.PendingDelivery != nil {
		t.Fatalf("pending delivery = %#v, want nil", d.PendingDelivery)
	}
	if len(d.Outbox) != 2 || d.Outbox[0].Project != "notes" || d.Outbox[1].Text != "global reply" {
		t.Fatalf("outbox = %#v", d.Outbox)
	}
	if len(d.FailedReplies) != 1 || d.FailedReplies[0].Project != "notes" {
		t.Fatalf("failed replies = %#v", d.FailedReplies)
	}
	if len(d.ReplyIndex) != 1 || d.ReplyIndex[0].MessageID != 2 || d.ReplyIndex[0].Project != "notes" {
		t.Fatalf("reply index = %#v", d.ReplyIndex)
	}
	if choice := d.Choices["both"]; !reflect.DeepEqual(choice.Projects, []string{"notes"}) || choice.Snapshots["cake"] != "" || choice.Snapshots["notes"] != "b" {
		t.Fatalf("both choice = %#v", choice)
	}
	if _, ok := d.Choices["only-cake"]; ok {
		t.Fatal("choice with no remaining projects was kept")
	}
	if _, ok := d.Choices["empty"]; ok {
		t.Fatal("choice without projects was kept")
	}
	if choice, ok := d.Choices["only-notes"]; !ok || !reflect.DeepEqual(choice.Projects, []string{"notes"}) {
		t.Fatalf("unrelated choice changed: %#v", choice)
	}
	if d.ProjectPaths["notes"] != "/saved/notes" || d.Lanes["notes"] == nil || d.Sessions["notes"] != "notes-session" || d.Topics["notes"] != 102 {
		t.Fatal("unrelated project state changed")
	}
}

func TestProjectNamesIncludesDeliveryAndLegacyState(t *testing.T) {
	d := Data{
		ProjectPaths:    map[string]string{"paths": "/p"},
		Lanes:           map[string]*Lane{"lanes": {}},
		Sessions:        map[string]string{"sessions": "s"},
		Topics:          map[string]int64{"topics": 1},
		Receipts:        map[string]BurstReceipt{"receipts": {}},
		ReplyIndex:      []ReplyEntry{{Project: "replies"}},
		Outbox:          []Reply{{Project: "outbox"}},
		FailedReplies:   []Reply{{Project: "failed"}},
		PendingDelivery: &Reply{Project: "pending"},
		Choices:         map[string]Choice{"choice": {Projects: []string{"choice-project"}, Snapshots: map[string]string{"choice-snapshot": "s"}}},
		Project:         "legacy",
		Queue:           []Job{{}, {Project: "queued"}},
		Active:          &Job{},
	}
	got := map[string]bool{}
	for _, name := range d.ProjectNames() {
		got[name] = true
	}
	for _, want := range []string{"paths", "lanes", "sessions", "topics", "receipts", "replies", "outbox", "failed", "pending", "choice-project", "choice-snapshot", "legacy", "queued"} {
		if !got[want] {
			t.Fatalf("ProjectNames missing %q: %#v", want, d.ProjectNames())
		}
	}
}

func TestRemoveProjectRefusesLegacyWorkAndClearsLegacyDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		data Data
		want string
	}{
		{"queued", Data{Project: "gone", Queue: []Job{{Project: "gone"}}}, "queued legacy message"},
		{"active", Data{Project: "gone", Active: &Job{Project: "gone"}}, "active legacy task"},
		{"defaulted queue", Data{Project: "gone", Queue: []Job{{}}}, "queued legacy message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.data
			err := d.RemoveProject("gone")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RemoveProject error = %v, want %q", err, tc.want)
			}
		})
	}

	d := Data{
		Project:      "gone",
		DefaultLane:  "gone",
		ProjectPaths: map[string]string{"gone": "/saved/gone"},
		Lanes:        map[string]*Lane{"gone": {}},
	}
	if err := d.RemoveProject("gone"); err != nil {
		t.Fatal(err)
	}
	if d.Project != "" || d.DefaultLane != "" {
		t.Fatalf("legacy defaults were not cleared: project=%q default=%q", d.Project, d.DefaultLane)
	}
}

func TestRemoveProjectKeepsPendingDeliveryForAnotherProject(t *testing.T) {
	d := Data{PendingDelivery: &Reply{Project: "notes", Text: "still pending"}}
	if err := d.RemoveProject("cake"); err != nil {
		t.Fatal(err)
	}
	if d.PendingDelivery == nil || d.PendingDelivery.Project != "notes" || d.PendingDelivery.Text != "still pending" {
		t.Fatalf("pending delivery = %#v", d.PendingDelivery)
	}
}

func TestRemoveProjectRefusesUnfinishedWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		lane *Lane
		want string
	}{
		{"active", &Lane{Active: &Job{}}, "active task"},
		{"pending", &Lane{Pending: []Job{{}, {}}}, "2 queued message(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Data{
				ProjectPaths: map[string]string{"gone": "/saved/gone"},
				Lanes:        map[string]*Lane{"gone": tc.lane},
				Sessions:     map[string]string{"gone": "session"},
			}
			err := d.RemoveProject("gone")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RemoveProject error = %v, want %q", err, tc.want)
			}
			if d.ProjectPaths["gone"] != "/saved/gone" || d.Lanes["gone"] != tc.lane || d.Sessions["gone"] != "session" {
				t.Fatal("state changed despite refusal")
			}
		})
	}
}

func TestRemoveProjectAllowsRetainedFailureOnly(t *testing.T) {
	d := Data{
		ProjectPaths: map[string]string{"gone": "/saved/gone"},
		Lanes:        map[string]*Lane{"gone": {Failed: &FailedJob{Job: Job{Prompt: "failed"}}}},
		Sessions:     map[string]string{"gone": "session"},
	}
	if err := d.RemoveProject("gone"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Lanes["gone"]; ok {
		t.Fatalf("lane kept after removing project: %#v", d.Lanes)
	}
	if _, ok := d.Sessions["gone"]; ok {
		t.Fatalf("session kept after removing project: %#v", d.Sessions)
	}
}

func TestLegacyCompactingFlagLoadsAndMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	legacy := `{"schema_version":2,"project_paths":{"p":"/saved/p"},"sessions":{"p":"s"},"lanes":{"p":{"compacting":true}}}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open failed on legacy compacting state: %v", err)
	}
	if !s.Data.Lanes["p"].Compacting {
		t.Fatal("legacy compacting flag was not decoded")
	}
	if err := MigrateLanes(&s.Data, []string{"p"}, "p"); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if s.Data.Lanes["p"].Compacting {
		t.Fatal("MigrateLanes did not clear legacy compacting flag")
	}
	if err := s.Save(); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), `"compacting"`) {
		t.Fatalf("legacy compacting field persisted: %s", contents)
	}
}

func TestMigrateLanesIsIdempotentAndCreatesNewLanes(t *testing.T) {
	d := Data{Queue: []Job{{UpdateID: 1, Project: "a", Prompt: "one"}}, Project: "a"}
	if err := MigrateLanes(&d, []string{"a", "b"}, "a"); err != nil {
		t.Fatal(err)
	}
	if err := MigrateLanes(&d, []string{"a", "b"}, "a"); err != nil {
		t.Fatal(err)
	}
	if len(d.Lanes["a"].Pending) != 1 || len(d.Lanes["b"].Pending) != 0 {
		t.Fatalf("lanes = %#v", d.Lanes)
	}
	if d.Lanes["a"].Pending[0].UpdateID != 0 || !reflect.DeepEqual(d.Lanes["a"].Pending[0].UpdateIDs, []int64{1}) {
		t.Fatalf("job = %#v", d.Lanes["a"].Pending[0])
	}
}

func TestMigratedStateOmitsLegacyFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	legacy := `{"project":"p","sessions":{"p":"s"},"queue":[{"update_id":2,"chat_id":1,"project":"p","prompt":"queued"}],"active":{"update_id":1,"chat_id":1,"project":"p","prompt":"active"},"outbox":[]}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := MigrateLanes(&s.Data, []string{"p"}, "p"); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(contents, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"project", "queue", "active"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("legacy field %q was persisted: %s", key, contents)
		}
	}
	for _, key := range []string{"default_lane", "lanes"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("lane field %q missing: %s", key, contents)
		}
	}
}

func TestLegacyLaneFieldsDecodeAndClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	legacy := `{
		"schema_version": 3,
		"project_paths": {"p": "/saved/p"},
		"sessions": {"p": "s"},
		"lanes": {
			"p": {
				"pause_update_id": 7,
				"compacting": true,
				"held": true,
				"pending": [{"update_id": 9, "chat_id": 1, "project": "p", "prompt": "queued"}],
				"failed": {
					"job": {"update_id": 8, "chat_id": 1, "project": "p", "prompt": "failed"},
					"error": "boom",
					"failed_at": 123,
					"session_id": "old-session"
				}
			}
		}
	}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lane := s.Data.Lanes["p"]
	if lane.PauseID != 7 || !lane.Compacting || !lane.Held || lane.Failed == nil || lane.Failed.FailedAt != 123 || lane.Failed.SessionID != "old-session" || lane.Pending[0].UpdateID != 9 || lane.Failed.Job.UpdateID != 8 {
		t.Fatalf("legacy fields were not decoded: %#v", lane)
	}
	if err := MigrateLanes(&s.Data, []string{"p"}, "p"); err != nil {
		s.Close()
		t.Fatal(err)
	}
	lane = s.Data.Lanes["p"]
	if lane.PauseID != 0 || lane.Compacting || lane.Held || lane.Failed == nil || lane.Failed.FailedAt != 0 || lane.Failed.SessionID != "" {
		t.Fatalf("legacy lane fields were not cleared: %#v", lane)
	}
	if lane.Pending[0].UpdateID != 0 || !reflect.DeepEqual(lane.Pending[0].UpdateIDs, []int64{9}) {
		t.Fatalf("legacy pending update_id was not normalized: %#v", lane.Pending[0])
	}
	if lane.Failed.Job.UpdateID != 0 || !reflect.DeepEqual(lane.Failed.Job.UpdateIDs, []int64{8}) {
		t.Fatalf("legacy failed update_id was not normalized: %#v", lane.Failed.Job)
	}
	if err := s.Save(); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"pause_update_id"`, `"compacting"`, `"held"`, `"failed_at"`, `"session_id"`, `"update_id":`} {
		if strings.Contains(string(contents), key) {
			t.Fatalf("legacy field %s was persisted: %s", key, contents)
		}
	}
	if !strings.Contains(string(contents), `"update_ids"`) {
		t.Fatalf("normalized update_ids missing: %s", contents)
	}
}

func TestExclusiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if other, err := Open(path); err == nil {
		other.Close()
		t.Fatal("second open acquired lock")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
	if err := s.Save(); err == nil {
		t.Fatal("saved closed store")
	}
}

func TestPreservesExistingParentPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0755 {
		t.Fatalf("existing directory mode changed to %o", info.Mode().Perm())
	}
}

func TestCorruptStateFailsClosed(t *testing.T) {
	for _, contents := range []string{"", "{", "null", "[]", "{} {}", `{"offset":"bad"}`, `{"unknown":1}`, `{"schema_version":-1}`} {
		t.Run(contents, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			if s, err := Open(path); err == nil {
				s.Close()
				t.Fatal("accepted malformed state")
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != contents {
				t.Fatal("modified corrupt state")
			}
		})
	}
}

func TestRejectSymlinks(t *testing.T) {
	for _, suffix := range []string{"", ".lock"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "state.json")
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path+suffix); err != nil {
				t.Fatal(err)
			}
			if s, err := Open(path); err == nil {
				s.Close()
				t.Fatal("accepted symlink")
			}
		})
	}
}

func TestOpenPreTopicLaneState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	// Previous release, including a picker that had not yet reached Telegram.
	const previous = `{
  "offset":91,"default_lane":"repl","sessions":{"cake":"session-a","repl":"session-b"},
  "lanes":{"cake":{"pending":[{"update_ids":[90],"source_message_ids":[3],"chat_id":7,"project":"cake","prompt":"queued","reply_to_message_id":3}]},"repl":{}},
  "outbox":[{"chat_id":7,"text":"Choose","buttons":[[{"text":"cake","callback_data":"project:cake"}]]}],
  "failed_replies":[{"chat_id":7,"text":"saved output","project":"repl","reply_to_message_id":2}]
 }`
	if err := os.WriteFile(path, []byte(previous), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	d := &store.Data
	if err = MigrateLanes(d, []string{"cake", "repl"}, "cake"); err != nil {
		t.Fatal(err)
	}
	job := d.Lanes["cake"].Pending[0]
	if d.Offset != 91 || d.DefaultLane != "repl" || d.Sessions["repl"] != "session-b" || job.Prompt != "queued" || job.ThreadID != 0 || d.Outbox[0].Buttons[0][0].CallbackData != "project:cake" || d.FailedReplies[0].Text != "saved output" {
		t.Fatalf("incomplete migration: %+v", d)
	}
}

func TestOldSchemaIsBackedUpOnceAndMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	original := []byte(`{"offset":7,"sessions":{}}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Data.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema version = %d", s.Data.SchemaVersion)
	}
	backup := path + ".v0.bak"
	got, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("backup = %q, want %q", got, original)
	}
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("backup mode = %o", info.Mode().Perm())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// A later load must not replace the one-time backup.
	if err := os.WriteFile(backup, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "keep" {
		t.Fatalf("backup was replaced: %q, %v", got, err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(contents, &raw); err != nil {
		t.Fatal(err)
	}
	if raw.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("persisted schema version = %d: %s", raw.SchemaVersion, contents)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Data.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("reloaded schema version = %d", s.Data.SchemaVersion)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "keep" {
		t.Fatalf("migrated backup was replaced: %q, %v", got, err)
	}
}

func TestVersionOneStateIsBackedUpAndLoadsAttachments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := []byte(`{"schema_version":1,"offset":5,"sessions":{"p":"session"},"default_lane":"p","lanes":{"p":{"pending":[{"chat_id":1,"project":"p","prompt":"queued","attachments":["/state/attachments/report.pdf"]}]}}}`)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Data.SchemaVersion != CurrentSchemaVersion || s.Data.Offset != 5 {
		t.Fatalf("state = %+v", s.Data)
	}
	job := s.Data.Lanes["p"].Pending[0]
	if job.Prompt != "queued" || len(job.Attachments) != 1 || job.Attachments[0] != "/state/attachments/report.pdf" {
		t.Fatalf("job = %+v", job)
	}
	backup, err := os.ReadFile(path + ".v1.bak")
	if err != nil || string(backup) != string(contents) {
		t.Fatalf("backup = %q, %v", backup, err)
	}
}

func TestVersionTwoStateIsBackedUpOnMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := []byte(`{"schema_version":2,"offset":5,"sessions":{"p":"session"},"default_lane":"p","lanes":{"p":{"pending":[{"chat_id":1,"project":"p","prompt":"queued","attachments":["/state/attachments/report.pdf"]}]}}}`)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Data.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema = %d, want %d", s.Data.SchemaVersion, CurrentSchemaVersion)
	}
	job := s.Data.Lanes["p"].Pending[0]
	if job.Prompt != "queued" || len(job.Attachments) != 1 || len(job.Images) != 0 {
		t.Fatalf("job = %+v", job)
	}
	backup, err := os.ReadFile(path + ".v2.bak")
	if err != nil || string(backup) != string(contents) {
		t.Fatalf("backup = %q, %v", backup, err)
	}
}

func TestVersionThreeStateIsBackedUpBeforeSchemaFour(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := []byte(`{"schema_version":3,"offset":5,"sessions":{"p":"session"},"default_lane":"p","lanes":{"p":{"pending":[{"chat_id":1,"project":"p","prompt":"queued","images":["/state/photo.jpg"]}]}}}`)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Data.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema = %d, want %d", s.Data.SchemaVersion, CurrentSchemaVersion)
	}
	job := s.Data.Lanes["p"].Pending[0]
	if job.Prompt != "queued" || job.PrefixStripped || len(job.Images) != 1 {
		t.Fatalf("job = %+v", job)
	}
	backup, err := os.ReadFile(path + ".v3.bak")
	if err != nil || string(backup) != string(contents) {
		t.Fatalf("backup = %q, %v", backup, err)
	}
}

func TestOldSchemaChoicesStartTTLAtMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	const old = `{"choices":{"token":{"update_id":1,"message_id":2,"projects":["p"]}},"sessions":{}}`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	choice, ok := s.Data.Choices["token"]
	if !ok || choice.CreatedAt == 0 {
		t.Fatalf("migrated choice = %#v", choice)
	}
}

func TestFutureSchemaFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := []byte(`{"schema_version":5,"future_field":true}`)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("future schema loaded")
	} else if !strings.Contains(err.Error(), "newer than supported") || !strings.Contains(err.Error(), "upgrade cake-bot") {
		t.Fatalf("future schema error = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(contents) {
		t.Fatalf("future state was overwritten: %s", got)
	}
	if matches, err := filepath.Glob(path + ".v*.bak"); err != nil || len(matches) != 0 {
		t.Fatalf("future state was backed up: %v, %v", matches, err)
	}
}

func TestBackupFailureLeavesStateUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := []byte(`{"offset":7,"sessions":{}}`)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".v0.bak", 0700); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("loaded without a usable backup")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(contents) {
		t.Fatalf("state changed after backup failure: %s", got)
	}
}

func TestSaveRefusesUnsupportedSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Data.SchemaVersion = CurrentSchemaVersion + 1
	if err := s.Save(); err == nil {
		t.Fatal("saved unsupported schema")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsupported schema wrote state: %v", err)
	}
}

func TestTrimChoicesExpiresAndDropsOldest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	d := Data{Choices: map[string]Choice{
		"fresh":   {CreatedAt: now.Add(-time.Minute).Unix()},
		"expired": {CreatedAt: now.Add(-ChoiceTTL - time.Second).Unix()},
		"legacy":  {},
	}}
	d.TrimChoices(now)
	if len(d.Choices) != 1 {
		t.Fatalf("choices = %#v", d.Choices)
	}
	if _, ok := d.Choices["fresh"]; !ok {
		t.Fatal("fresh choice was pruned")
	}

	choices := make(map[string]Choice, ChoiceLimit+5)
	for i := 0; i < ChoiceLimit+5; i++ {
		choices[fmt.Sprintf("%03d", i)] = Choice{CreatedAt: now.Unix() + int64(i)}
	}
	d = Data{Choices: choices}
	d.TrimChoices(now.Add(time.Duration(ChoiceLimit+5) * time.Second))
	if len(d.Choices) != ChoiceLimit {
		t.Fatalf("choice count = %d", len(d.Choices))
	}
	for i := 0; i < 5; i++ {
		if _, ok := d.Choices[fmt.Sprintf("%03d", i)]; ok {
			t.Fatalf("oldest choice %d survived", i)
		}
	}
	if _, ok := d.Choices["005"]; !ok {
		t.Fatal("first retained choice is missing")
	}
	if _, ok := d.Choices[fmt.Sprintf("%03d", ChoiceLimit+4)]; !ok {
		t.Fatal("newest choice is missing")
	}
}

func TestTrimFailedRepliesByCount(t *testing.T) {
	d := Data{FailedReplies: make([]Reply, FailedReplyLimit+5)}
	for i := range d.FailedReplies {
		d.FailedReplies[i] = Reply{Text: fmt.Sprintf("failed-%03d", i)}
	}
	d.TrimFailedReplies()
	if len(d.FailedReplies) != FailedReplyLimit {
		t.Fatalf("failed reply count = %d", len(d.FailedReplies))
	}
	if d.FailedReplies[0].Text != "failed-005" || d.FailedReplies[len(d.FailedReplies)-1].Text != fmt.Sprintf("failed-%03d", FailedReplyLimit+4) {
		t.Fatalf("failed replies were not trimmed oldest first: first=%q last=%q", d.FailedReplies[0].Text, d.FailedReplies[len(d.FailedReplies)-1].Text)
	}
}

func TestTrimFailedRepliesByBytes(t *testing.T) {
	d := Data{}
	body := strings.Repeat("x", 300*1024)
	for i := 0; i < 8; i++ {
		d.FailedReplies = append(d.FailedReplies, Reply{Text: fmt.Sprintf("%d:%s", i, body)})
	}
	d.TrimFailedReplies()
	total := 0
	for _, reply := range d.FailedReplies {
		total += replyBytes(reply)
	}
	if total > FailedReplyByteLimit {
		t.Fatalf("failed reply bytes = %d", total)
	}
	if len(d.FailedReplies) == 0 || !strings.HasPrefix(d.FailedReplies[0].Text, "5:") || !strings.HasPrefix(d.FailedReplies[len(d.FailedReplies)-1].Text, "7:") {
		t.Fatalf("failed replies were not trimmed oldest first: %d entries", len(d.FailedReplies))
	}
}

func TestOutboxRejectsCountOverflow(t *testing.T) {
	d := Data{}
	for i := 0; i < OutboxLimit; i++ {
		if err := d.EnqueueReply(Reply{Text: fmt.Sprintf("queued-%04d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	before := append([]Reply(nil), d.Outbox...)
	err := d.EnqueueReply(Reply{Text: "overflow"})
	if !errors.Is(err, ErrOutboxFull) || !strings.Contains(err.Error(), "outbox") {
		t.Fatalf("overflow error = %v", err)
	}
	if !reflect.DeepEqual(d.Outbox, before) {
		t.Fatal("outbox changed after refusal")
	}
}

func TestOutboxRejectsOverflowAtomically(t *testing.T) {
	d := Data{Outbox: make([]Reply, OutboxLimit-1)}
	before := len(d.Outbox)
	if err := d.EnqueueReplies([]Reply{{Text: "one"}, {Text: "two"}}); !errors.Is(err, ErrOutboxFull) {
		t.Fatalf("bulk overflow error = %v", err)
	}
	if len(d.Outbox) != before {
		t.Fatalf("partial outbox append: %d, want %d", len(d.Outbox), before)
	}

	d = Data{}
	if err := d.EnqueueReply(Reply{Text: strings.Repeat("x", OutboxByteLimit)}); !errors.Is(err, ErrOutboxFull) {
		t.Fatalf("byte overflow error = %v", err)
	}
	if len(d.Outbox) != 0 {
		t.Fatal("byte overflow was partially admitted")
	}
}

func TestPrunePreservesTerminalWork(t *testing.T) {
	now := time.Now()
	pending := Job{UpdateIDs: []int64{2}, ChatID: 1, Project: "p", Prompt: "queued"}
	active := Job{UpdateIDs: []int64{1}, ChatID: 1, Project: "p", Prompt: "active"}
	failed := &FailedJob{Job: Job{ChatID: 1, Project: "p", Prompt: "failed"}, Error: "boom", FailedAt: 10, SessionID: "s"}
	pendingDelivery := Reply{ChatID: 1, Text: "delivering", Project: "p"}
	d := Data{
		Choices:         make(map[string]Choice),
		FailedReplies:   make([]Reply, FailedReplyLimit+5),
		ReplyIndex:      make([]ReplyEntry, ReplyIndexLimit+5),
		Outbox:          make([]Reply, OutboxLimit+5),
		PendingDelivery: &pendingDelivery,
		Sessions:        map[string]string{"p": "session"},
		Lanes: map[string]*Lane{"p": {
			PauseID: 7,
			Pending: []Job{pending},
			Active:  &active,
			Failed:  failed,
			Held:    true,
		}},
	}
	for i := 0; i < ChoiceLimit+5; i++ {
		d.Choices[fmt.Sprintf("%03d", i)] = Choice{CreatedAt: now.Unix() + int64(i)}
	}
	for i := range d.FailedReplies {
		d.FailedReplies[i] = Reply{Text: fmt.Sprintf("failed-%03d", i)}
	}
	for i := range d.ReplyIndex {
		d.ReplyIndex[i] = ReplyEntry{MessageID: int64(i + 1), Project: "p"}
	}
	for i := range d.Outbox {
		d.Outbox[i] = Reply{Text: fmt.Sprintf("outbox-%04d", i)}
	}
	lane := *d.Lanes["p"]
	d.Prune(now.Add(time.Duration(ChoiceLimit+5) * time.Second))
	if len(d.Choices) != ChoiceLimit || len(d.FailedReplies) != FailedReplyLimit || len(d.ReplyIndex) != ReplyIndexLimit {
		t.Fatalf("bounded lengths = choices %d, failed %d, index %d", len(d.Choices), len(d.FailedReplies), len(d.ReplyIndex))
	}
	if len(d.Outbox) != OutboxLimit+5 {
		t.Fatalf("outbox was pruned to %d", len(d.Outbox))
	}
	if !reflect.DeepEqual(*d.Lanes["p"], lane) {
		t.Fatalf("lane changed: %#v", d.Lanes["p"])
	}
	if !reflect.DeepEqual(d.PendingDelivery, &pendingDelivery) {
		t.Fatalf("pending delivery changed: %#v", d.PendingDelivery)
	}
}

func TestOpenPrunesLoadedState(t *testing.T) {
	now := time.Now()
	d := Data{
		SchemaVersion: CurrentSchemaVersion,
		Sessions:      map[string]string{},
		Choices: map[string]Choice{
			"fresh":  {CreatedAt: now.Unix()},
			"legacy": {},
		},
		FailedReplies: make([]Reply, FailedReplyLimit+5),
		ReplyIndex:    make([]ReplyEntry, ReplyIndexLimit+5),
		Outbox:        []Reply{{Text: "pending"}},
	}
	for i := range d.FailedReplies {
		d.FailedReplies[i] = Reply{Text: fmt.Sprintf("failed-%03d", i)}
	}
	for i := range d.ReplyIndex {
		d.ReplyIndex[i] = ReplyEntry{MessageID: int64(i + 1), Project: "p"}
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(s.Data.Choices) != 1 || len(s.Data.FailedReplies) != FailedReplyLimit || len(s.Data.ReplyIndex) != ReplyIndexLimit {
		t.Fatalf("loaded lengths = choices %d, failed %d, index %d", len(s.Data.Choices), len(s.Data.FailedReplies), len(s.Data.ReplyIndex))
	}
	if len(s.Data.Outbox) != 1 || s.Data.Outbox[0].Text != "pending" {
		t.Fatalf("outbox changed on load: %#v", s.Data.Outbox)
	}
}

package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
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
		Offset:      42,
		DefaultLane: "cake",
		BotID:       9,
		BotUsername: "fixture_bot",
		Topics:      map[string]int64{"cake": 101},
		Sessions:    map[string]string{"cake": "session"},
		ReplyIndex:  []ReplyEntry{{MessageID: 900, Project: "cake"}},
		Lanes: map[string]*Lane{
			"cake": {
				Pending: []Job{{UpdateIDs: []int64{43}, SourceMessageIDs: []int64{8}, ChatID: 1, Project: "cake", Prompt: "hello"}},
				Active:  &Job{UpdateIDs: []int64{41}, SourceMessageIDs: []int64{7}, ChatID: 1, Project: "cake", Prompt: "active"},
				Failed: &FailedJob{
					Job:       Job{UpdateIDs: []int64{40}, ChatID: 1, Project: "cake", Prompt: "failed"},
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
	for _, contents := range []string{"", "{", "null", "[]", "{} {}", `{"offset":"bad"}`, `{"unknown":1}`} {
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

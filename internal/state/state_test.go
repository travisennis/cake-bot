package state

import (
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
	want := Data{Offset: 42, Project: "cake", Sessions: map[string]string{"cake": "session"}, Queue: []Job{{UpdateID: 43, ChatID: 1, Project: "cake", Prompt: "hello"}}, Active: &Job{UpdateID: 41, Prompt: "active"}, Outbox: []Reply{{ChatID: 1, Text: "reply"}}}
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

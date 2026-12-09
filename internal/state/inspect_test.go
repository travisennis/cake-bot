package state

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectDoesNotLockMutateOrChmod(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.Data.Offset = 42
	store.Data.Sessions["cake"] = "session"
	store.Data.Lanes = map[string]*Lane{"cake": {Held: true}}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	inspection, err := Inspect(path)
	if err != nil {
		t.Fatal(err)
	}
	if !inspection.Exists {
		t.Fatal("state reported missing")
	}
	if inspection.SchemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema = %d, want %d", inspection.SchemaVersion, CurrentSchemaVersion)
	}
	if inspection.Size != info.Size() {
		t.Fatalf("size = %d, want %d", inspection.Size, info.Size())
	}
	if inspection.Mode != 0644 {
		t.Fatalf("mode = %04o, want 0644", inspection.Mode)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("inspection rewrote state")
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if afterInfo.Mode().Perm() != 0644 {
		t.Fatalf("inspection changed mode to %04o", afterInfo.Mode().Perm())
	}
	if !afterInfo.ModTime().Equal(info.ModTime()) {
		t.Fatalf("inspection changed modification time: %v -> %v", info.ModTime(), afterInfo.ModTime())
	}
}

func TestPeekDecodesWithoutMutatingLocksOrBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	legacy := []byte(`{"project":"cake","offset":7,"sessions":{"cake":"session"},"queue":[{"update_id":1,"chat_id":2,"project":"cake","prompt":"wait"}]}`)
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	data, exists, err := Peek(path)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || data.Project != "cake" || len(data.Queue) != 1 || data.Sessions["cake"] != "session" {
		t.Fatalf("peeked data = %#v, exists=%t", data, exists)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, legacy) {
		t.Fatal("peek migrated or rewrote the legacy state")
	}
	if _, err := os.Stat(path + ".v0.bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peek created a backup: %v", err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peek created a lock file: %v", err)
	}
}

func TestInspectLegacyDoesNotMigrateOrBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	legacy := []byte("{\"offset\":7,\"sessions\":{\"cake\":\"session\"}}\n")
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	inspection, err := Inspect(path)
	if err != nil {
		t.Fatal(err)
	}
	if inspection.SchemaVersion != 0 {
		t.Fatalf("schema = %d, want 0", inspection.SchemaVersion)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, legacy) {
		t.Fatal("inspection migrated or rewrote the legacy state")
	}
	if _, err := os.Stat(path + ".v0.bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created a backup: %v", err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created a lock file: %v", err)
	}
}

func TestInspectRejectsInvalidState(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "future schema", content: `{"schema_version":3}`, want: "newer than supported"},
		{name: "negative schema", content: `{"schema_version":-1}`, want: "invalid"},
		{name: "unknown field", content: `{"schema_version":2,"unknown":true}`, want: "unknown field"},
		{name: "null", content: `null`, want: "JSON object"},
		{name: "malformed", content: `{`, want: "parse state schema version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(tt.content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Inspect(path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestInspectMissingAndSymlink(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	inspection, err := Inspect(missing)
	if err != nil {
		t.Fatal(err)
	}
	if inspection.Exists {
		t.Fatal("missing state reported as present")
	}

	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte(`{"schema_version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Inspect(link); err == nil {
		t.Fatal("inspection followed a symlink")
	}
}

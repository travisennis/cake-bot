package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/state"
)

type fakeDirCommands struct {
	calls         []string
	status        string
	invalidReason string
	statusErr     error
	trustErr      error
}

func (f *fakeDirCommands) RunDir(dir, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	for _, arg := range args {
		if arg == "--status" {
			if f.statusErr != nil {
				return []byte("status failed"), f.statusErr
			}
			state := f.status
			if state == "" {
				state = "not_required"
			}
			return []byte(fmt.Sprintf(`{"data":{"state":%q,"invalid_reason":%q,"authority":[{"path":".cake/hooks.json"}]}}`, state, f.invalidReason)), nil
		}
	}
	if f.trustErr != nil {
		return []byte("trust failed"), f.trustErr
	}
	return []byte("Trusted project root: " + dir + "\n"), nil
}

func (f *fakeDirCommands) saw(suffix string) bool {
	for _, call := range f.calls {
		if strings.HasSuffix(strings.TrimSpace(call), suffix) {
			return true
		}
	}
	return false
}

func newProjectTestManager(t *testing.T, paths Paths, out *strings.Builder, commands *fakeCommands, trust *fakeDirCommands) ProjectManager {
	t.Helper()
	return ProjectManager{
		Paths:       paths,
		Out:         out,
		Getwd:       func() (string, error) { return "", errors.New("unexpected Getwd") },
		LookPath:    func(string) (string, error) { return "/usr/local/bin/cake", nil },
		Commands:    commands,
		DirCommands: trust,
		UID:         501,
	}
}

func TestProjectAddWritesConfigAndBackup(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	second := filepath.Join(t.TempDir(), "book-agent")
	if err := os.MkdirAll(second, 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Add(AddOptions{Directory: second}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(second)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Projects["book-agent"] != resolved {
		t.Fatalf("book-agent path = %q, want %q", cfg.Projects["book-agent"], resolved)
	}
	if cfg.DefaultProject != "cake" {
		t.Fatalf("default project = %q, want cake", cfg.DefaultProject)
	}
	if _, err := os.Stat(paths.ConfigPath + ".bak"); err != nil {
		t.Fatalf("configuration backup: %v", err)
	}
	if !strings.Contains(out.String(), `Added project "book-agent"`) {
		t.Fatalf("output = %q", out.String())
	}

	out.Reset()
	if err := manager.Add(AddOptions{Directory: second}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already configured") {
		t.Fatalf("idempotent output = %q", out.String())
	}
}

func TestProjectAddValidatesAliasAndDirectory(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(other, 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Add(AddOptions{Directory: other, Alias: "bad alias"}); err == nil {
		t.Fatal("accepted an invalid alias")
	}
	if err := manager.Add(AddOptions{Directory: other, Alias: "cake"}); err == nil || !strings.Contains(err.Error(), "already points") {
		t.Fatalf("alias collision error = %v", err)
	}
	if err := manager.Add(AddOptions{Directory: other, Alias: "CAKE"}); err == nil || !strings.Contains(err.Error(), "ignore case") {
		t.Fatalf("case collision error = %v", err)
	}
	if err := manager.Add(AddOptions{Directory: first, Alias: "duplicate"}); err == nil || !strings.Contains(err.Error(), "already configured") {
		t.Fatalf("path collision error = %v", err)
	}
	if err := manager.Add(AddOptions{Directory: filepath.Join(other, "missing")}); err == nil {
		t.Fatal("accepted a missing directory")
	}
}

func TestProjectAddUsesCurrentDirectory(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "from-cwd")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	manager.Getwd = func() (string, error) { return project, nil }
	if err := manager.Add(AddOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Projects["from-cwd"]; !ok {
		t.Fatalf("projects = %#v", cfg.Projects)
	}
}

func TestProjectAddDefaultAndDryRun(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	second := filepath.Join(t.TempDir(), "notes")
	if err := os.MkdirAll(second, 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Add(AddOptions{Directory: second, Alias: "notes", Default: true}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProject != "notes" {
		t.Fatalf("default project = %q, want notes", cfg.DefaultProject)
	}

	third := filepath.Join(t.TempDir(), "dry")
	if err := os.MkdirAll(third, 0755); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := manager.Add(AddOptions{Directory: third, Alias: "dry", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("dry run changed configuration")
	}
	if !strings.Contains(out.String(), "Would add project") {
		t.Fatalf("dry-run output = %q", out.String())
	}
}

func TestProjectAddHookInstallsMergesAndTrusts(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	project := filepath.Join(t.TempDir(), "hooked")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	existing := `{"version":1,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo stop"}]}],"UserPromptSubmit":[{"hooks":[{"type":"command","command":"echo prompt"}]}]}}`
	if err := os.WriteFile(filepath.Join(project, ".cake", "hooks.json"), []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	trust := &fakeDirCommands{status: "not_required"}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, trust)
	if err := manager.Add(AddOptions{Directory: project, Hook: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"interaction_context.py", "telegram.md"} {
		if _, err := os.Stat(filepath.Join(project, ".cake", "hooks", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(project, ".cake", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("hooks.json: %v\n%s", err, data)
	}
	if len(parsed.Hooks["Stop"]) != 1 || parsed.Hooks["Stop"][0].Hooks[0].Command != "echo stop" {
		t.Fatalf("Stop hook was changed: %s", data)
	}
	count := 0
	for _, group := range parsed.Hooks["UserPromptSubmit"] {
		for _, hook := range group.Hooks {
			if hook.Command == interactionHookCommand {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("interaction hook count = %d: %s", count, data)
	}
	info, err := os.Stat(filepath.Join(project, ".cake", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("hooks.json mode = %v, want 0600", info.Mode().Perm())
	}
	if !trust.saw("trust --status --json") || !trust.saw("trust") {
		t.Fatalf("trust calls = %v", trust.calls)
	}
	if !strings.Contains(out.String(), "Interaction channel") {
		t.Fatalf("AGENTS.md guidance missing: %q", out.String())
	}

	out.Reset()
	if err := manager.Add(AddOptions{Directory: project, Hook: true}); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(project, ".cake", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), interactionHookCommand) != 1 {
		t.Fatalf("hook was duplicated: %s", data)
	}
}

func TestProjectAddHookKeepsExistingMarkdown(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "tuned")
	if err := os.MkdirAll(filepath.Join(project, ".cake", "hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	tuned := []byte("my tuned instructions\n")
	if err := os.WriteFile(filepath.Join(project, ".cake", "hooks", "telegram.md"), tuned, 0644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Add(AddOptions{Directory: project, Hook: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(project, ".cake", "hooks", "telegram.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(tuned) {
		t.Fatalf("tuned markdown changed: %q", got)
	}
	if !strings.Contains(out.String(), "Kept existing") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestProjectAddHookTrustGate(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "untrusted")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	trust := &fakeDirCommands{status: "untrusted"}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, trust)
	if err := manager.Add(AddOptions{Directory: project, Hook: true}); err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("trust gate error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, ".cake", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("trust gate wrote hooks.json")
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := manager.Add(AddOptions{Directory: project, Hook: true, Trust: true}); err != nil {
		t.Fatal(err)
	}
	if !trust.saw("trust") {
		t.Fatalf("trust calls = %v", trust.calls)
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) == string(after) {
		t.Fatal("trusted hook add did not update configuration")
	}
}

func TestProjectAddHookTrustGateShowsInvalidReason(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "invalid")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	trust := &fakeDirCommands{status: "invalid", invalidReason: "trust record is a symlink"}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, trust)
	err := manager.Add(AddOptions{Directory: project, Hook: true})
	if err == nil || !strings.Contains(err.Error(), "trust record is a symlink") {
		t.Fatalf("invalid trust error = %v", err)
	}
}

func TestProjectAddHookDryRunWritesNothing(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "dry-hook")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	trust := &fakeDirCommands{status: "untrusted"}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, trust)
	if err := manager.Add(AddOptions{Directory: project, Hook: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, ".cake")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry run created project files")
	}
	if trust.saw("trust") {
		t.Fatalf("dry run wrote trust: %v", trust.calls)
	}
	if !strings.Contains(out.String(), "Would create") {
		t.Fatalf("dry-run output = %q", out.String())
	}
}

func TestProjectRemoveRetiresStateAndRestartsService(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	cfg.DefaultProject = "cake"
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	store.Data.ProjectPaths = map[string]string{"cake": first, "notes": second}
	store.Data.DefaultLane = "cake"
	store.Data.Lanes = map[string]*state.Lane{"cake": {}, "notes": {}}
	store.Data.Sessions = map[string]string{"cake": "session-cake", "notes": "session-notes"}
	store.Data.Topics = map[string]int64{"cake": 101, "notes": 102}
	store.Data.Receipts = map[string]state.BurstReceipt{"cake": {MessageID: 1}}
	store.Data.Outbox = []state.Reply{{Project: "cake", Text: "cake"}, {Project: "notes", Text: "notes"}}
	store.Data.FailedReplies = []state.Reply{{Project: "cake", Text: "failed"}, {Project: "notes", Text: "failed notes"}}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.LaunchAgentDir(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.LaunchAgentPath(), []byte("<plist/>"), 0644); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, commands, &fakeDirCommands{})
	if err := manager.Remove(RemoveOptions{Alias: "cake", Default: "notes"}); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["cake"]; ok {
		t.Fatal("removed project remains in configuration")
	}
	if loaded.DefaultProject != "notes" {
		t.Fatalf("default project = %q, want notes", loaded.DefaultProject)
	}
	if _, err := os.Stat(paths.ConfigPath + ".bak"); err != nil {
		t.Fatalf("configuration backup: %v", err)
	}
	if _, err := os.Stat(paths.StatePath + ".remove.bak"); err != nil {
		t.Fatalf("state backup: %v", err)
	}
	store, err = state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, ok := store.Data.ProjectPaths["cake"]; ok {
		t.Fatal("project path was kept")
	}
	if _, ok := store.Data.Lanes["cake"]; ok {
		t.Fatal("lane was kept")
	}
	if _, ok := store.Data.Sessions["cake"]; ok {
		t.Fatal("session was kept")
	}
	if _, ok := store.Data.Topics["cake"]; ok {
		t.Fatal("topic was kept")
	}
	if _, ok := store.Data.Receipts["cake"]; ok {
		t.Fatal("receipt was kept")
	}
	if store.Data.DefaultLane != "notes" {
		t.Fatalf("default lane = %q, want notes", store.Data.DefaultLane)
	}
	for _, reply := range append(store.Data.Outbox, store.Data.FailedReplies...) {
		if reply.Project == "cake" {
			t.Fatalf("reply for removed project was kept: %#v", reply)
		}
	}
	if !commands.saw("launchctl bootout gui/501/com.travisennis.cake-bot") || !commands.saw("launchctl bootstrap gui/501 "+paths.LaunchAgentPath()) {
		t.Fatalf("service calls = %v", commands.calls)
	}
	if !strings.Contains(out.String(), "Telegram topic 101") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestProjectRemoveRestoresStateWhenConfigWriteFails(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeTestConfig(t, paths.ConfigPath, statePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	store.Data.ProjectPaths = map[string]string{"cake": first, "notes": second}
	store.Data.Lanes = map[string]*state.Lane{"cake": {}, "notes": {}}
	store.Data.Sessions = map[string]string{"cake": "session"}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Dir(paths.ConfigPath)
	if err := os.Chmod(configDir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(configDir, 0700)

	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Remove(RemoveOptions{Alias: "cake", Default: "notes"}); err == nil {
		t.Fatal("expected a configuration write failure")
	}
	store, err = state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, ok := store.Data.Lanes["cake"]; !ok {
		t.Fatal("state was not restored after the configuration write failed")
	}
	if store.Data.Sessions["cake"] != "session" {
		t.Fatal("restored state lost the project session")
	}
	if _, err := os.Stat(paths.ConfigPath + ".remove.bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state backup was not consumed: %v", err)
	}
}

func TestProjectRemoveRefusesBusyLaneBeforeStoppingService(t *testing.T) {
	paths := testPaths(t, "linux")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	store.Data.Lanes = map[string]*state.Lane{"cake": {Pending: []state.Job{{Project: "cake", Prompt: "waiting"}}}, "notes": {}}
	store.Data.ProjectPaths = map[string]string{"cake": first, "notes": second}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.SystemdUserDir(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.SystemdUnitPath(), []byte("[Unit]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, commands, &fakeDirCommands{})
	err = manager.Remove(RemoveOptions{Alias: "cake", Default: "notes"})
	if err == nil || !strings.Contains(err.Error(), "queued message") {
		t.Fatalf("remove error = %v", err)
	}
	if len(commands.calls) != 0 {
		t.Fatalf("refused removal touched the service: %v", commands.calls)
	}
	if _, err := os.Stat(paths.StatePath + ".remove.bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused removal left a state backup: %v", err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["cake"]; !ok {
		t.Fatal("failed removal changed configuration")
	}
	out.Reset()
	err = manager.Remove(RemoveOptions{Alias: "cake", Default: "notes", DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "queued message") {
		t.Fatalf("dry-run busy error = %v", err)
	}
	if strings.Contains(out.String(), "Would remove project") {
		t.Fatalf("dry-run claimed removal was possible: %q", out.String())
	}
	if len(commands.calls) != 0 {
		t.Fatalf("dry-run touched the service: %v", commands.calls)
	}
}

func TestProjectRemoveRefusesLastProjectAndUnknownAlias(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Remove(RemoveOptions{Alias: "cake"}); err == nil || !strings.Contains(err.Error(), "last") {
		t.Fatalf("last-project error = %v", err)
	}
	if err := manager.Remove(RemoveOptions{Alias: "missing"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("unknown-project error = %v", err)
	}
}

func TestProjectRemoveDryRunChangesNothing(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	cfg.DefaultProject = "cake"
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Remove(RemoveOptions{Alias: "cake", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("dry run changed configuration")
	}
	if !strings.Contains(out.String(), "Would remove project") {
		t.Fatalf("dry-run output = %q", out.String())
	}
	if !strings.Contains(out.String(), "Default project: notes") {
		t.Fatalf("automatic default output = %q", out.String())
	}
}

func TestProjectListSortsAndMarksDefault(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["alpha"] = second
	cfg.DefaultProject = "alpha"
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.List(false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "* alpha") || !strings.HasPrefix(lines[2], "  cake") {
		t.Fatalf("list output = %q", out.String())
	}
	out.Reset()
	if err := manager.List(true); err != nil {
		t.Fatal(err)
	}
	var projects []ProjectInfo
	if err := json.Unmarshal([]byte(out.String()), &projects); err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 || projects[0].Alias != "alpha" || !projects[0].Default || projects[1].Alias != "cake" {
		t.Fatalf("JSON projects = %#v", projects)
	}
}

func TestProjectAddAliasValidationReservesAllAndLeadingDash(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := t.TempDir()
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{})
	for _, alias := range []string{"all", "ALL", "-notes"} {
		if err := manager.Add(AddOptions{Directory: project, Alias: alias}); err == nil {
			t.Fatalf("accepted reserved alias %q", alias)
		}
	}
}

func TestProjectAddDefaultOnExistingProjectReportsDefaultChange(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Add(AddOptions{Directory: second, Alias: "notes", Default: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `Set default project "notes"`) || strings.Contains(out.String(), "Added project") {
		t.Fatalf("default-only output = %q", out.String())
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.DefaultProject != "notes" {
		t.Fatalf("default project = %q, want notes", loaded.DefaultProject)
	}

	loaded.DefaultProject = "cake"
	if err := writeConfig(paths.ConfigPath, loaded); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := manager.Add(AddOptions{Directory: second, Alias: "notes", Default: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `Would set default project to "notes"`) || strings.Contains(out.String(), "Would add project") {
		t.Fatalf("dry-run default-only output = %q", out.String())
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("dry-run default change wrote configuration")
	}
}

func TestProjectAddHookRejectsUnsupportedVersion(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "hooked")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(project, ".cake", "hooks.json")
	original := []byte(`{"version":2,"hooks":{}}`)
	if err := os.WriteFile(hooksPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{status: "not_required"})
	err := manager.Add(AddOptions{Directory: project, Alias: "hooked", Hook: true})
	if err == nil || !strings.Contains(err.Error(), "unsupported hooks.json version 2") {
		t.Fatalf("unsupported-version error = %v", err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["hooked"]; ok {
		t.Fatal("failed hook add left the project configured")
	}
	got, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("hooks.json changed on failure: %s", got)
	}
}

func TestProjectAddHookRejectsUnsupportedLocalVersion(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "local-hooked")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".cake", "hooks.local.json"), []byte(`{"version":2,"hooks":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{status: "not_required"})
	err := manager.Add(AddOptions{Directory: project, Alias: "local-hooked", Hook: true})
	if err == nil || !strings.Contains(err.Error(), "unsupported hooks.json version 2") {
		t.Fatalf("local unsupported-version error = %v", err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["local-hooked"]; ok {
		t.Fatal("failed local hook add left the project configured")
	}
}

func TestProjectAddHookRespectsLocalRegistration(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "local-registered")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(project, ".cake", "hooks.local.json")
	registered := []byte(`{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py","fail_closed":true}]}]}}`)
	if err := os.WriteFile(local, registered, 0600); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(project, ".cake", "hooks.json")
	original := []byte(`{"version":1,"hooks":{}}`)
	if err := os.WriteFile(hooksPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	manager := newProjectTestManager(t, paths, &out, &fakeCommands{}, &fakeDirCommands{status: "not_required"})
	if err := manager.Add(AddOptions{Directory: project, Alias: "local-registered", Hook: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("hooks.json changed despite local registration: %s", got)
	}
	for _, name := range []string{"interaction_context.py", "telegram.md"} {
		if _, err := os.Stat(filepath.Join(project, ".cake", "hooks", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if !strings.Contains(out.String(), "already registered in") || !strings.Contains(out.String(), "hooks.local.json") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestProjectAddHookFillsMissingVersionForExistingRegistration(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "registered")
	if err := os.MkdirAll(filepath.Join(project, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(project, ".cake", "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py"}]}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{status: "not_required"})
	if err := manager.Add(AddOptions{Directory: project, Alias: "registered", Hook: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Version != HookFileVersion {
		t.Fatalf("version = %d, want %d: %s", parsed.Version, HookFileVersion, data)
	}
	if strings.Count(string(data), interactionHookCommand) != 1 {
		t.Fatalf("existing hook was duplicated: %s", data)
	}
}

func TestProjectAddHookRequiresPython3(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := t.TempDir()
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{status: "not_required"})
	manager.LookPath = func(name string) (string, error) {
		if name == "python3" {
			return "", errors.New("not found")
		}
		return "/usr/local/bin/cake", nil
	}
	if err := manager.Add(AddOptions{Directory: project, Alias: "python", Hook: true}); err == nil || !strings.Contains(err.Error(), "python3") {
		t.Fatalf("python3 error = %v", err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["python"]; ok {
		t.Fatal("python3 failure left the project configured")
	}
}

func TestProjectAddHookRollsBackWhenTrustFails(t *testing.T) {
	paths := testPaths(t, "darwin")
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, t.TempDir())
	project := filepath.Join(t.TempDir(), "rollback")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	trust := &fakeDirCommands{status: "not_required", trustErr: errors.New("trust failed")}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, trust)
	err := manager.Add(AddOptions{Directory: project, Alias: "rollback", Hook: true})
	if err == nil || !strings.Contains(err.Error(), "trust failed") {
		t.Fatalf("trust failure = %v", err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Projects["rollback"]; ok {
		t.Fatal("failed trust left the project configured")
	}
	for _, name := range []string{"interaction_context.py", "telegram.md"} {
		if _, err := os.Stat(filepath.Join(project, ".cake", "hooks", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed trust left %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(project, ".cake", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed trust left hooks.json: %v", err)
	}
}

func TestProjectRemoveClearsLegacyDefault(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	store.Data.ProjectPaths = map[string]string{"cake": first, "notes": second}
	store.Data.Project = "cake"
	store.Data.Lanes = map[string]*state.Lane{"cake": {}, "notes": {}}
	store.Data.Sessions = map[string]string{"cake": "session"}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{})
	if err := manager.Remove(RemoveOptions{Alias: "cake", Default: "notes"}); err != nil {
		t.Fatal(err)
	}
	store, err = state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if store.Data.Project != "" {
		t.Fatalf("legacy project = %q, want empty", store.Data.Project)
	}
	if store.Data.DefaultLane != "notes" {
		t.Fatalf("default lane = %q, want notes", store.Data.DefaultLane)
	}
}

func TestProjectRemoveRefusesLegacyQueuedWork(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, first)
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Projects["notes"] = second
	if err := writeConfig(paths.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	store.Data.Project = "cake"
	store.Data.ProjectPaths = map[string]string{"cake": first, "notes": second}
	store.Data.Queue = []state.Job{{Project: "cake", Prompt: "waiting"}}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	manager := newProjectTestManager(t, paths, &strings.Builder{}, &fakeCommands{}, &fakeDirCommands{})
	err = manager.Remove(RemoveOptions{Alias: "cake", Default: "notes"})
	if err == nil || !strings.Contains(err.Error(), "queued legacy message") {
		t.Fatalf("legacy queue error = %v", err)
	}
	if _, err := os.Stat(paths.StatePath + ".remove.bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused removal left a state backup: %v", err)
	}
}

func TestEmbeddedInteractionTemplatesMatchExamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  []byte
	}{
		{"interaction_context.py", interactionContextPython},
		{"telegram.md", interactionTelegramMarkdown},
	} {
		want, err := os.ReadFile(filepath.Join("..", "..", "examples", "interaction-context", tc.name))
		if err != nil {
			t.Fatal(err)
		}
		if string(tc.got) != string(want) {
			t.Fatalf("embedded %s differs from examples/interaction-context/%s", tc.name, tc.name)
		}
	}
}

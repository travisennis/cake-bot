package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/setup"
	"github.com/travisennis/cake-bot/internal/telegram"
)

const testToken = "123:fixture-secret"

type fakeCommands struct {
	err   error
	calls []string
}

func (f *fakeCommands) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	return []byte("fixture status"), f.err
}

type fakeDirCommands struct {
	status        string
	invalidReason string
	err           error
	calls         []string
}

func (f *fakeDirCommands) RunDir(dir, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, dir+"|"+name+" "+strings.Join(args, " "))
	if f.err != nil {
		return []byte("fixture trust failure"), f.err
	}
	status := f.status
	if status == "" {
		status = "not_required"
	}
	return []byte(fmt.Sprintf(`{"data":{"state":%q,"invalid_reason":%q,"changes":[{"change":"modified","path":".cake/hooks/telegram.md"}]}}`, status, f.invalidReason)), nil
}

type fixture struct {
	t           *testing.T
	paths       setup.Paths
	projectDir  string
	cfg         config.Config
	commands    *fakeCommands
	dirCommands *fakeDirCommands
	lookErrors  map[string]error
	envToken    string
	network     bool
	runHooks    bool
	getMe       func(context.Context, string) (telegram.BotInfo, error)
	runHook     func(context.Context, string, []string, []byte, string, ...string) ([]byte, error)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	configRoot := filepath.Join(root, "config")
	dir := filepath.Join(configRoot, "cake-bot")
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		t:          t,
		projectDir: projectDir,
		paths: setup.Paths{
			Home:        filepath.Join(root, "home"),
			ConfigRoot:  configRoot,
			ConfigDir:   dir,
			ConfigPath:  filepath.Join(dir, "config.json"),
			TokenPath:   filepath.Join(dir, "bot-token"),
			StatePath:   filepath.Join(dir, "state.json"),
			LogPath:     filepath.Join(dir, "service.log"),
			Label:       "com.travisennis.cake-bot",
			LegacyLabel: "com.travisennis.cake-telegram",
			Goos:        "darwin",
		},
		commands:    &fakeCommands{},
		dirCommands: &fakeDirCommands{},
		lookErrors:  make(map[string]error),
		cfg: config.Config{
			OwnerID:        42,
			Projects:       map[string]string{"cake": projectDir},
			DefaultProject: "cake",
			CakeBinary:     "/fixture/cake",
			StatePath:      filepath.Join(dir, "state.json"),
			Lanes:          config.Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true},
			Routing:        config.Routing{Topics: "off", Reply: true, Prefix: true},
			Telemetry:      config.Telemetry{Footer: true},
			Telegram:       config.Telegram{Format: "html"},
		},
	}
	f.writeConfig()
	if err := os.WriteFile(f.paths.TokenPath, []byte(testToken), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.paths.EnvPath(), []byte("SECRET=value\nMODE=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":4,"offset":3,"sessions":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) writeConfig() {
	f.t.Helper()
	data, err := json.MarshalIndent(f.cfg, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.paths.ConfigPath, append(data, '\n'), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) options() Options {
	return Options{
		Paths: f.paths,
		Getenv: func(key string) string {
			if key == "TELEGRAM_BOT_TOKEN" {
				return f.envToken
			}
			return ""
		},
		LookPath: func(name string) (string, error) {
			if err, ok := f.lookErrors[name]; ok {
				return "", err
			}
			return "/resolved/" + strings.TrimPrefix(name, "/"), nil
		},
		Commands:    f.commands,
		DirCommands: f.dirCommands,
		UID:         501,
		Network:     f.network,
		RunHooks:    f.runHooks,
		GetMe:       f.getMe,
		RunHook:     f.runHook,
	}
}

func (f *fixture) report() Report {
	return Run(f.options())
}

func findCheck(report Report, name string) (Check, bool) {
	for _, check := range report.Checks {
		if check.Name == name {
			return check, true
		}
	}
	return Check{}, false
}

func render(t *testing.T, report Report, jsonOutput bool) string {
	t.Helper()
	var out bytes.Buffer
	var err error
	if jsonOutput {
		err = WriteJSON(&out, report)
	} else {
		err = WriteText(&out, report)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestHealthyInstallation(t *testing.T) {
	f := newFixture(t)
	before, err := os.ReadFile(f.paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	report := f.report()
	if report.Failed() {
		t.Fatalf("healthy report failed: %s", render(t, report, false))
	}
	if report.Summary.OK != 8 || report.Summary.Warnings != 0 || report.Summary.Errors != 0 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	for _, name := range []string{"config", "project:cake", "default project", "cake", "token", "env", "state", "service"} {
		check, ok := findCheck(report, name)
		if !ok || check.Status != StatusOK {
			t.Fatalf("%s check = %+v, found %t", name, check, ok)
		}
	}
	text := render(t, report, false)
	if strings.Contains(text, testToken) || strings.Contains(text, "SECRET=value") {
		t.Fatalf("report leaked a secret:\n%s", text)
	}
	if !strings.Contains(text, "summary: 8 ok, 0 warning(s), 0 error(s)") {
		t.Fatalf("text output = %q", text)
	}
	jsonText := render(t, report, true)
	if strings.Contains(jsonText, testToken) || strings.Contains(jsonText, "SECRET=value") {
		t.Fatalf("JSON report leaked a secret:\n%s", jsonText)
	}
	var decoded Report
	if err := json.Unmarshal([]byte(jsonText), &decoded); err != nil {
		t.Fatalf("JSON report is invalid: %v", err)
	}
	if decoded.Summary != report.Summary || len(decoded.Checks) != len(report.Checks) {
		t.Fatalf("decoded report = %+v", decoded)
	}
	after, err := os.ReadFile(f.paths.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("doctor rewrote state")
	}
}

func TestMissingOrLooseFilesFail(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fixture)
		check  string
		want   string
	}{
		{name: "missing token", mutate: func(f *fixture) { os.Remove(f.paths.TokenPath) }, check: "token", want: "missing"},
		{name: "loose token", mutate: func(f *fixture) { os.Chmod(f.paths.TokenPath, 0644) }, check: "token", want: "0600"},
		{name: "symlink token", mutate: func(f *fixture) {
			target := filepath.Join(f.t.TempDir(), "real-token")
			if err := os.WriteFile(target, []byte(testToken), 0600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Remove(f.paths.TokenPath); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(target, f.paths.TokenPath); err != nil {
				f.t.Skipf("symlinks unavailable: %v", err)
			}
		}, check: "token", want: "symlink"},
		{name: "missing env", mutate: func(f *fixture) { os.Remove(f.paths.EnvPath()) }, check: "env", want: "missing"},
		{name: "loose env", mutate: func(f *fixture) { os.Chmod(f.paths.EnvPath(), 0644) }, check: "env", want: "0600"},
		{name: "symlink env", mutate: func(f *fixture) {
			target := filepath.Join(f.t.TempDir(), "real-env")
			if err := os.WriteFile(target, []byte("SECRET=value\n"), 0600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Remove(f.paths.EnvPath()); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(target, f.paths.EnvPath()); err != nil {
				f.t.Skipf("symlinks unavailable: %v", err)
			}
		}, check: "env", want: "symlink"},
		{name: "missing state", mutate: func(f *fixture) { os.Remove(f.paths.StatePath) }, check: "state", want: "missing"},
		{name: "loose state", mutate: func(f *fixture) { os.Chmod(f.paths.StatePath, 0644) }, check: "state", want: "0600"},
		{name: "future state", mutate: func(f *fixture) { os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":5}`), 0600) }, check: "state", want: "newer than supported"},
		{name: "corrupt state", mutate: func(f *fixture) { os.WriteFile(f.paths.StatePath, []byte("{"), 0600) }, check: "state", want: "read state"},
		{name: "missing cake", mutate: func(f *fixture) { f.lookErrors["/fixture/cake"] = errors.New("not found") }, check: "cake", want: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.mutate(f)
			report := f.report()
			check, ok := findCheck(report, tt.check)
			if !ok {
				t.Fatalf("no %s check: %+v", tt.check, report.Checks)
			}
			if check.Status != StatusError || !strings.Contains(check.Detail, tt.want) {
				t.Fatalf("%s check = %+v, want error containing %q", tt.check, check, tt.want)
			}
			if !report.Failed() {
				t.Fatal("report did not fail")
			}
			if text := render(t, report, false); strings.Contains(text, testToken) || strings.Contains(text, "SECRET=value") {
				t.Fatalf("report leaked a secret:\n%s", text)
			}
		})
	}
}

func TestTokenSources(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(f.paths.TokenPath); err != nil {
		t.Fatal(err)
	}
	f.envToken = testToken
	report := f.report()
	check, ok := findCheck(report, "token")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "TELEGRAM_BOT_TOKEN") {
		t.Fatalf("environment token check = %+v, found %t", check, ok)
	}
	if strings.Contains(check.Detail, testToken) {
		t.Fatal("environment token check leaked the value")
	}

	f = newFixture(t)
	if err := os.Chmod(f.paths.TokenPath, 0644); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(t.TempDir(), "override-token")
	if err := os.WriteFile(override, []byte(testToken), 0600); err != nil {
		t.Fatal(err)
	}
	opts := f.options()
	opts.TokenFile = override
	report = Run(opts)
	check, ok = findCheck(report, "token")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, override) {
		t.Fatalf("explicit token check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatalf("explicit token override failed: %+v", report.Checks)
	}
}

func TestLegacyStateIsWarning(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"offset":1,"sessions":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report := f.report()
	check, ok := findCheck(report, "state")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "schema 0") {
		t.Fatalf("state check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("a supported legacy schema must not fail doctor")
	}
}

func TestLegacyCompactionConfigWarnsWithoutFailing(t *testing.T) {
	f := newFixture(t)
	doc := fmt.Sprintf(`{"owner_id":%d,"projects":{"cake":%q},"default_project":"cake","cake_binary":"/fixture/cake","state_path":%q,"compaction":{"enabled":true,"binary":"cake-compact"}}`, f.cfg.OwnerID, f.cfg.Projects["cake"], f.cfg.StatePath)
	if err := os.WriteFile(f.paths.ConfigPath, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	report := f.report()
	check, ok := findCheck(report, "config")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "cake-compact") || !strings.Contains(check.Detail, "Cake's settings") {
		t.Fatalf("config check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("legacy compaction settings must not fail doctor")
	}
	if _, ok := findCheck(report, "compactor"); ok {
		t.Fatal("doctor still checks for cake-compact")
	}
}

func TestServiceAndPlatformStatus(t *testing.T) {
	f := newFixture(t)
	f.commands.err = errors.New("not loaded")
	report := f.report()
	check, ok := findCheck(report, "service")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "not loaded") {
		t.Fatalf("service check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("a stopped optional service must not fail doctor")
	}

	f = newFixture(t)
	f.paths.Goos = "linux"
	report = f.report()
	check, ok = findCheck(report, "service")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "active") {
		t.Fatalf("service check = %+v, found %t", check, ok)
	}
	if !strings.Contains(strings.Join(f.commands.calls, "\n"), "systemctl --user status --no-pager cake-bot.service") {
		t.Fatalf("service commands = %v", f.commands.calls)
	}

	f = newFixture(t)
	f.paths.Goos = "windows"
	report = f.report()
	check, ok = findCheck(report, "service")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "unsupported") {
		t.Fatalf("service check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("unsupported service status must not fail doctor")
	}
}

func TestProjectTrustChecks(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.projectDir, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "trusted"
	report := f.report()
	check, ok := findCheck(report, "trust:cake")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "trusted") {
		t.Fatalf("trust check = %+v, found %t", check, ok)
	}
	if len(f.dirCommands.calls) != 1 || !strings.Contains(f.dirCommands.calls[0], "trust --status --json") {
		t.Fatalf("trust calls = %v", f.dirCommands.calls)
	}
	if report.Failed() {
		t.Fatalf("trusted project failed doctor: %+v", report.Checks)
	}

	f = newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.projectDir, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "untrusted"
	report = f.report()
	check, ok = findCheck(report, "trust:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "untrusted") || !strings.Contains(check.Detail, "cake trust") {
		t.Fatalf("untrusted check = %+v, found %t", check, ok)
	}
	if !report.Failed() {
		t.Fatal("untrusted project did not fail doctor")
	}

	f = newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.projectDir, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "changed"
	report = f.report()
	check, ok = findCheck(report, "trust:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "modified: .cake/hooks/telegram.md") {
		t.Fatalf("changed check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.projectDir, ".cake"), 0755); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "invalid"
	f.dirCommands.invalidReason = "trust record is a symlink"
	report = f.report()
	check, ok = findCheck(report, "trust:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "trust record is a symlink") {
		t.Fatalf("invalid check = %+v, found %t", check, ok)
	}
	if !report.Failed() {
		t.Fatal("invalid trust record did not fail doctor")
	}
}

func TestInteractionHookChecks(t *testing.T) {
	writeHook := func(t *testing.T, f *fixture, hooksJSON string) {
		t.Helper()
		hookDir := filepath.Join(f.projectDir, ".cake", "hooks")
		if err := os.MkdirAll(hookDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hookDir, "interaction_context.py"), []byte("#!/usr/bin/env python3\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hookDir, "telegram.md"), []byte("telegram\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.projectDir, ".cake", "hooks.json"), []byte(hooksJSON), 0644); err != nil {
			t.Fatal(err)
		}
	}
	registered := `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py","fail_closed":true}]}]}}`

	f := newFixture(t)
	writeHook(t, f, registered)
	f.dirCommands.status = "trusted"
	report := f.report()
	for _, name := range []string{"hook:cake", "trust:cake", "python3"} {
		check, ok := findCheck(report, name)
		if !ok || check.Status != StatusOK {
			t.Fatalf("%s check = %+v, found %t", name, check, ok)
		}
	}
	if report.Failed() {
		t.Fatalf("healthy hook failed doctor: %+v", report.Checks)
	}

	f = newFixture(t)
	writeHook(t, f, registered)
	f.lookErrors["python3"] = errors.New("not found")
	report = f.report()
	check, ok := findCheck(report, "python3")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "not found") {
		t.Fatalf("python3 check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1,"hooks":{}}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "not registered") {
		t.Fatalf("unregistered hook check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("an unregistered optional hook must not fail doctor")
	}

	f = newFixture(t)
	writeHook(t, f, registered)
	if err := os.Remove(filepath.Join(f.projectDir, ".cake", "hooks", "telegram.md")); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "telegram.md is missing") {
		t.Fatalf("missing markdown check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, registered)
	if err := os.Remove(filepath.Join(f.projectDir, ".cake", "hooks", "interaction_context.py")); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "interaction_context.py is missing") {
		t.Fatalf("missing script check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "parse hooks.json") {
		t.Fatalf("malformed hooks check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":2,"hooks":{}}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "unsupported hooks.json version 2") {
		t.Fatalf("unsupported version check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py"}]}]}}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "fail_closed is not set") {
		t.Fatalf("missing fail_closed check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1,"hooks":null}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "hooks must be an object") {
		t.Fatalf("null hooks check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1,"hooks":{"Bogus":[]}}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "not a supported hook event") {
		t.Fatalf("unknown event check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1}`)
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "missing hooks") {
		t.Fatalf("missing hooks check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	writeHook(t, f, registered)
	if err := os.WriteFile(filepath.Join(f.projectDir, ".cake", "hooks", "telegram.md"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "telegram.md is empty") {
		t.Fatalf("empty markdown check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	hookDir := filepath.Join(f.projectDir, ".cake", "hooks")
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "interaction_context.py"), []byte("#!/usr/bin/env python3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "telegram.md is missing") {
		t.Fatalf("partial unregistered check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("partial unregistered hook must not fail doctor")
	}

	f = newFixture(t)
	writeHook(t, f, `{"version":1,"hooks":{}}`)
	local := filepath.Join(f.projectDir, ".cake", "hooks.local.json")
	if err := os.WriteFile(local, []byte(registered), 0644); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "trusted"
	report = f.report()
	check, ok = findCheck(report, "hook:cake")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "hooks.local.json") {
		t.Fatalf("local hook check = %+v, found %t", check, ok)
	}
}

func TestRunHooksOptIn(t *testing.T) {
	const registered = `{"version":1,"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"python3 .cake/hooks/interaction_context.py","fail_closed":true}]}]}}`
	f := newFixture(t)
	hookDir := filepath.Join(f.projectDir, ".cake", "hooks")
	if err := os.MkdirAll(hookDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "interaction_context.py"), []byte("#!/usr/bin/env python3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "telegram.md"), []byte("telegram\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.projectDir, ".cake", "hooks.json"), []byte(registered), 0644); err != nil {
		t.Fatal(err)
	}
	f.dirCommands.status = "trusted"
	f.runHooks = true
	resolvedProject, err := filepath.EvalSymlinks(f.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	f.runHook = func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) ([]byte, error) {
		calls++
		if dir != resolvedProject || name != "/resolved/python3" || len(args) != 1 || args[0] != ".cake/hooks/interaction_context.py" {
			t.Fatalf("hook command = %s %q in %s", name, args, dir)
		}
		if !strings.Contains(strings.Join(env, "\n"), "CAKE_INTERACTION_CHANNEL=telegram") {
			t.Fatalf("hook env = %v", env)
		}
		if !strings.Contains(string(stdin), "UserPromptSubmit") {
			t.Fatalf("hook stdin = %s", stdin)
		}
		return []byte(`{"additional_context":"remote"}`), nil
	}
	report := f.report()
	check, ok := findCheck(report, "hook run:cake")
	if !ok || check.Status != StatusOK || calls != 1 {
		t.Fatalf("hook run check = %+v, found %t, calls %d", check, ok, calls)
	}
	if report.Failed() {
		t.Fatalf("successful hook run failed doctor: %+v", report.Checks)
	}

	f2 := newFixture(t)
	f2.runHooks = true
	f2.runHook = func(context.Context, string, []string, []byte, string, ...string) ([]byte, error) {
		return []byte("not json"), nil
	}
	if err := os.MkdirAll(filepath.Join(f2.projectDir, ".cake", "hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f2.projectDir, ".cake", "hooks", "interaction_context.py"), []byte("#!/usr/bin/env python3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f2.projectDir, ".cake", "hooks", "telegram.md"), []byte("telegram\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f2.projectDir, ".cake", "hooks.json"), []byte(registered), 0644); err != nil {
		t.Fatal(err)
	}
	report = f2.report()
	check, ok = findCheck(report, "hook run:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "not JSON") {
		t.Fatalf("invalid hook output check = %+v, found %t", check, ok)
	}
	if !report.Failed() {
		t.Fatal("invalid hook output did not fail doctor")
	}
}

func TestStateProjectChecks(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":2,"sessions":{},"project_paths":{"gone":"/saved/gone"},"lanes":{"gone":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report := f.report()
	check, ok := findCheck(report, "state project:gone")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "retire") {
		t.Fatalf("idle saved project check = %+v, found %t", check, ok)
	}
	if report.Failed() {
		t.Fatal("an idle retired project must not fail doctor")
	}

	f = newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":2,"sessions":{},"project_paths":{"gone":"/saved/gone"},"lanes":{"gone":{"pending":[{"chat_id":1,"project":"gone","prompt":"waiting"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "state project:gone")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "1 queued message") {
		t.Fatalf("busy saved project check = %+v, found %t", check, ok)
	}
	if !report.Failed() {
		t.Fatal("a busy retired project must fail doctor")
	}

	f = newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":2,"sessions":{},"outbox":[{"chat_id":42,"project":"gone","text":"stale"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "state project:gone")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "retire") {
		t.Fatalf("delivery-only saved project check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":2,"sessions":{},"project_paths":{"cake":"/different"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "state project:cake")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "differs from configured") {
		t.Fatalf("moved saved project check = %+v, found %t", check, ok)
	}

	f = newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":2,"sessions":{},"default_lane":"gone"}`), 0600); err != nil {
		t.Fatal(err)
	}
	report = f.report()
	check, ok = findCheck(report, "state default")
	if !ok || check.Status != StatusWarning || !strings.Contains(check.Detail, "no longer configured") {
		t.Fatalf("saved default check = %+v, found %t", check, ok)
	}
}

func TestStateOwnerMismatchFailsDoctor(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.paths.StatePath, []byte(`{"schema_version":4,"owner_id":99,"sessions":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	report := f.report()
	check, ok := findCheck(report, "state owner")
	if !ok || check.Status != StatusError {
		t.Fatalf("state owner check = %+v, found %t", check, ok)
	}
	for _, want := range []string{"99", "42", "startup will refuse", "state_path", "owner_id"} {
		if !strings.Contains(check.Detail, want) {
			t.Fatalf("state owner detail = %q, want %q", check.Detail, want)
		}
	}
	if !report.Failed() {
		t.Fatal("owner mismatch did not fail doctor")
	}

	for _, owner := range []int64{0, 42} {
		f := newFixture(t)
		stateData := fmt.Sprintf(`{"schema_version":4,"owner_id":%d,"sessions":{}}`, owner)
		if err := os.WriteFile(f.paths.StatePath, []byte(stateData), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := findCheck(f.report(), "state owner"); ok {
			t.Fatalf("owner %d should not report an owner mismatch", owner)
		}
	}
}

func TestNetworkCheckIsOptIn(t *testing.T) {
	f := newFixture(t)
	calls := 0
	f.getMe = func(context.Context, string) (telegram.BotInfo, error) {
		calls++
		return telegram.BotInfo{Username: "fixture_bot", HasTopicsEnabled: true}, nil
	}
	report := f.report()
	if calls != 0 {
		t.Fatalf("offline doctor called getMe %d times", calls)
	}
	if _, ok := findCheck(report, "telegram"); ok {
		t.Fatal("offline doctor reported a network check")
	}

	f.network = true
	report = f.report()
	if calls != 1 {
		t.Fatalf("network doctor called getMe %d times", calls)
	}
	check, ok := findCheck(report, "telegram")
	if !ok || check.Status != StatusOK || !strings.Contains(check.Detail, "@fixture_bot") {
		t.Fatalf("telegram check = %+v, found %t", check, ok)
	}
	if strings.Contains(check.Detail, testToken) {
		t.Fatal("telegram check leaked the token")
	}

	f.getMe = func(context.Context, string) (telegram.BotInfo, error) {
		return telegram.BotInfo{}, errors.New("getMe failed")
	}
	report = f.report()
	check, ok = findCheck(report, "telegram")
	if !ok || check.Status != StatusError || !strings.Contains(check.Detail, "getMe failed") {
		t.Fatalf("telegram check = %+v, found %t", check, ok)
	}
	if !report.Failed() {
		t.Fatal("a failed opt-in network check must fail doctor")
	}
}

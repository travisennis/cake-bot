package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/telegram"
)

type fakeCommands struct {
	calls        []string
	err          error
	failPrefix   string
	failPrefixes []string
}

func (f *fakeCommands) Run(name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	for _, prefix := range f.failPrefixes {
		if strings.HasPrefix(call, prefix) {
			return []byte("fixture failure"), fmt.Errorf("fixture failure: %s", call)
		}
	}
	if f.failPrefix != "" && strings.HasPrefix(call, f.failPrefix) {
		return []byte("fixture failure"), errors.New("fixture failure")
	}
	if f.err != nil {
		return []byte("fixture failure"), f.err
	}
	return nil, nil
}

func (f *fakeCommands) saw(prefix string) bool {
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}

type fakeTelegram struct {
	info        telegram.BotInfo
	owner       int64
	err         error
	verifyCalls int
	ownerCalls  int
}

func (f *fakeTelegram) VerifyToken(string) (telegram.BotInfo, error) {
	f.verifyCalls++
	return f.info, f.err
}

func (f *fakeTelegram) DiscoverOwner(string) (int64, error) {
	f.ownerCalls++
	return f.owner, f.err
}

func testSetupDeps(out io.Writer, tg *fakeTelegram, token string) Deps {
	return Deps{
		Out:        out,
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getenv:     func(string) string { return "" },
		Getwd:      os.Getwd,
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		ReadSecret: func(string) (string, error) { return token, nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	}
}

func testPaths(t *testing.T, goos string) Paths {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configRoot := filepath.Join(home, "config-root")
	dir := filepath.Join(configRoot, "cake-bot")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	return Paths{
		Home:        home,
		ConfigRoot:  configRoot,
		ConfigDir:   dir,
		ConfigPath:  filepath.Join(dir, "config.json"),
		TokenPath:   filepath.Join(dir, "bot-token"),
		StatePath:   filepath.Join(dir, "state.json"),
		LogPath:     filepath.Join(dir, "service.log"),
		LegacyDir:   filepath.Join(configRoot, "cake-telegram"),
		Label:       "com.travisennis.cake-bot",
		LegacyLabel: "com.travisennis.cake-telegram",
		Goos:        goos,
	}
}

func writeTestConfig(t *testing.T, path, statePath, projectDir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	cakePath := filepath.Join(t.TempDir(), "cake")
	if err := os.WriteFile(cakePath, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		OwnerID:        42,
		Projects:       map[string]string{"cake": projectDir},
		DefaultProject: "cake",
		CakeBinary:     cakePath,
		StatePath:      statePath,
		Lanes:          config.Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true},
		Routing:        config.Routing{Topics: "off", Reply: true, Prefix: true},
		Telemetry:      config.Telemetry{Footer: true},
		Telegram:       config.Telegram{Format: "html"},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}

func createLegacyInstall(t *testing.T, paths Paths, projectDir string) {
	t.Helper()
	if err := os.MkdirAll(paths.LegacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestConfig(t, filepath.Join(paths.LegacyDir, "config.json"), filepath.Join(paths.LegacyDir, "state.json"), projectDir)
	if err := os.WriteFile(filepath.Join(paths.LegacyDir, "state.json"), []byte(`{"offset":7,"sessions":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.LegacyDir, "bot-token"), []byte("123:legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.LaunchAgentDir(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.LegacyLaunchAgentPath(), []byte("<plist/>"), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestPathsForConfigDerivesCompanionPaths(t *testing.T) {
	defaults := testPaths(t, "darwin")
	customPath := filepath.Join(t.TempDir(), "nested", "config.json")
	paths, err := defaults.ForConfig(customPath)
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(customPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(abs)
	if paths.ConfigDir != dir || paths.ConfigPath != abs {
		t.Fatalf("config paths = %q, %q; want %q, %q", paths.ConfigDir, paths.ConfigPath, dir, abs)
	}
	for name, got := range map[string]string{
		"token": paths.TokenPath,
		"state": paths.StatePath,
		"log":   paths.LogPath,
		"env":   paths.EnvPath(),
	} {
		want := filepath.Join(dir, map[string]string{"token": "bot-token", "state": "state.json", "log": "service.log", "env": "env"}[name])
		if got != want {
			t.Fatalf("%s path = %q, want %q", name, got, want)
		}
	}
	if paths.Home != defaults.Home || paths.ConfigRoot != defaults.ConfigRoot || paths.LegacyDir != defaults.LegacyDir ||
		paths.Label != defaults.Label || paths.LegacyLabel != defaults.LegacyLabel || paths.Goos != defaults.Goos {
		t.Fatalf("ForConfig did not preserve installation fields: %+v", paths)
	}
	if !defaults.UsesDefaultConfigLocation() {
		t.Fatal("default paths should use the default config location")
	}
	if paths.UsesDefaultConfigLocation() {
		t.Fatal("custom config path should not use the default config location")
	}
	if _, err := defaults.ForConfig("  "); err == nil {
		t.Fatal("expected an empty config path error")
	}
}

func TestSetupCustomConfigDoesNotCreateDefaultDirOrMigrateLegacy(t *testing.T) {
	defaults := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, defaults, projectDir)
	customConfig := filepath.Join(t.TempDir(), "custom", "config.json")
	paths, err := defaults.ForConfig(customConfig)
	if err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot"}, owner: 123}
	var out strings.Builder
	err = Run(Options{Paths: paths, Service: false}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		ReadSecret: func(string) (string, error) { return "123:custom-token", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defaultDir := filepath.Join(defaults.ConfigRoot, "cake-bot")
	if _, err := os.Stat(defaultDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default config directory was touched: %v", err)
	}
	if _, err := os.Stat(defaults.LegacyDir); err != nil {
		t.Fatalf("legacy directory was moved: %v", err)
	}
	if strings.Contains(out.String(), "Migrated") {
		t.Fatalf("output = %q, want no migration", out.String())
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatePath != paths.StatePath {
		t.Fatalf("state_path = %q, want %q", cfg.StatePath, paths.StatePath)
	}
	for _, path := range []string{paths.ConfigPath, paths.TokenPath, paths.EnvPath()} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("custom file %s: %v", path, err)
		}
	}
}

func TestSetupExistingCustomConfigPreservesExplicitStatePath(t *testing.T) {
	defaults := testPaths(t, "darwin")
	projectDir := t.TempDir()
	customConfig := filepath.Join(t.TempDir(), "custom", "config.json")
	paths, err := defaults.ForConfig(customConfig)
	if err != nil {
		t.Fatal(err)
	}
	explicitState := filepath.Join(t.TempDir(), "explicit-state.json")
	writeTestConfig(t, paths.ConfigPath, explicitState, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	err = Run(Options{Paths: paths, Service: false}, Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   &fakeTelegram{err: errors.New("must not call Telegram")},
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("existing custom configuration was rewritten")
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatePath != explicitState {
		t.Fatalf("state_path = %q, want explicit %q", cfg.StatePath, explicitState)
	}
}

func TestMigrateMovesDataAndRewritesStatePath(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	commands := &fakeCommands{}
	var out strings.Builder

	migrated, err := Migrate(MigrateOptions{Paths: paths, Commands: commands, Out: &out})
	if err != nil {
		t.Fatal(err)
	}
	if !migrated {
		t.Fatal("expected a migration")
	}
	if _, err := os.Stat(paths.LegacyDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy directory still exists: %v", err)
	}
	for _, name := range []string{"config.json", "state.json", "bot-token"} {
		if _, err := os.Stat(filepath.Join(paths.ConfigDir, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if info, err := os.Stat(paths.ConfigDir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("config dir mode = %v, %v", info.Mode().Perm(), err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatePath != paths.StatePath {
		t.Fatalf("state_path = %q, want %q", cfg.StatePath, paths.StatePath)
	}
	if _, err := os.Stat(paths.LegacyLaunchAgentPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old plist still exists")
	}
	if !commands.saw("launchctl bootout gui/") {
		t.Fatalf("old service was not stopped: %v", commands.calls)
	}
	if !strings.Contains(out.String(), "Migrated") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestMigrateRefusesNonEmptyDestination(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	if err := os.MkdirAll(paths.ConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.ConfigDir, "keep"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(MigrateOptions{Paths: paths, Commands: &fakeCommands{}, Out: io.Discard}); err == nil {
		t.Fatal("expected a refusal")
	}
	if _, err := os.Stat(paths.LegacyDir); err != nil {
		t.Fatal("legacy data was touched")
	}
}

func TestMigrateDryRunChangesNothing(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	migrated, err := Migrate(MigrateOptions{Paths: paths, Commands: &fakeCommands{}, Out: io.Discard, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !migrated {
		t.Fatal("expected a detected migration")
	}
	if _, err := os.Stat(paths.LegacyDir); err != nil {
		t.Fatal("dry run moved data")
	}
	if _, err := os.Stat(paths.ConfigDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry run created the destination")
	}
}

func TestRemoveLegacyBinaries(t *testing.T) {
	paths := testPaths(t, "darwin")
	old := filepath.Join(paths.Home, "bin", "cake-telegram")
	if err := os.MkdirAll(filepath.Dir(old), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := RemoveLegacyBinaries(paths, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old binary still exists")
	}
	if !strings.Contains(out.String(), old) {
		t.Fatalf("output = %q", out.String())
	}
}

func TestServiceLaunchAgentInstallAndUninstall(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	service := Service{Paths: paths, Commands: commands, Out: io.Discard, PATH: `/opt/homebrew/bin:/usr/bin&test`, UID: 501}
	if err := service.Install(binary, paths.ConfigPath, paths.TokenPath); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.LaunchAgentPath())
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, want := range []string{
		"<string>" + paths.Label + "</string>",
		"<string>/usr/bin/caffeinate</string>",
		"<string>-s</string>",
		"<string>" + binary + "</string>",
		"<string>" + paths.ConfigPath + "</string>",
		"<string>" + paths.TokenPath + "</string>",
		"/opt/homebrew/bin:/usr/bin&amp;test",
		"<string>" + paths.LogPath + "</string>",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("plist missing %q:\n%s", want, content)
		}
	}
	caffeinate := strings.Index(content, "<string>/usr/bin/caffeinate</string>")
	keepAwake := strings.Index(content, "<string>-s</string>")
	bridge := strings.Index(content, "<string>"+binary+"</string>")
	if caffeinate < 0 || keepAwake < caffeinate || bridge < keepAwake {
		t.Fatalf("launch agent must run the bridge through caffeinate -s:\n%s", content)
	}
	if !commands.saw("launchctl bootstrap gui/501") {
		t.Fatalf("bootstrap not run: %v", commands.calls)
	}
	if err := service.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.LaunchAgentPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("plist not removed")
	}
}

func TestServiceSystemdInstall(t *testing.T) {
	paths := testPaths(t, "linux")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	service := Service{Paths: paths, Commands: commands, Out: io.Discard, PATH: "/usr/local/bin:/usr/bin", UID: 1000}
	if err := service.Install(binary, paths.ConfigPath, paths.TokenPath); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.SystemdUnitPath())
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, want := range []string{
		"ExecStart=\"" + binary + "\" -config \"" + paths.ConfigPath + "\" -token-file \"" + paths.TokenPath + "\"",
		`Environment="PATH=/usr/local/bin:/usr/bin"`,
		"Restart=on-failure",
		"WantedBy=default.target",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("unit missing %q:\n%s", want, content)
		}
	}
	if !commands.saw("systemctl --user daemon-reload") ||
		!commands.saw("systemctl --user enable cake-bot.service") ||
		!commands.saw("systemctl --user restart cake-bot.service") {
		t.Fatalf("commands = %v", commands.calls)
	}
}

func TestServiceStopStartAndInstalled(t *testing.T) {
	t.Run("darwin", func(t *testing.T) {
		paths := testPaths(t, "darwin")
		commands := &fakeCommands{}
		service := Service{Paths: paths, Commands: commands, Out: io.Discard, UID: 501}
		if service.Installed() {
			t.Fatal("service reported installed before its plist existed")
		}
		if err := os.MkdirAll(paths.LaunchAgentDir(), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.LaunchAgentPath(), []byte("<plist/>"), 0644); err != nil {
			t.Fatal(err)
		}
		if !service.Installed() {
			t.Fatal("service did not report its plist")
		}
		if err := service.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := service.Start(); err != nil {
			t.Fatal(err)
		}
		if !commands.saw("launchctl bootout gui/501/com.travisennis.cake-bot") {
			t.Fatalf("stop was not requested: %v", commands.calls)
		}
		if !commands.saw("launchctl bootstrap gui/501 " + paths.LaunchAgentPath()) {
			t.Fatalf("start was not requested: %v", commands.calls)
		}
	})

	t.Run("linux", func(t *testing.T) {
		paths := testPaths(t, "linux")
		commands := &fakeCommands{}
		service := Service{Paths: paths, Commands: commands, Out: io.Discard, UID: 1000}
		if err := os.MkdirAll(paths.SystemdUserDir(), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.SystemdUnitPath(), []byte("[Unit]\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if !service.Installed() {
			t.Fatal("service did not report its unit")
		}
		if err := service.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := service.Start(); err != nil {
			t.Fatal(err)
		}
		if !commands.saw("systemctl --user stop cake-bot.service") {
			t.Fatalf("stop was not requested: %v", commands.calls)
		}
		if !commands.saw("systemctl --user start cake-bot.service") {
			t.Fatalf("start was not requested: %v", commands.calls)
		}
	})
}

func TestServiceStopTreatsUnloadedLaunchdJobAsStopped(t *testing.T) {
	paths := testPaths(t, "darwin")
	commands := &fakeCommands{failPrefixes: []string{
		"launchctl bootout gui/501/com.travisennis.cake-bot",
		"launchctl print gui/501/com.travisennis.cake-bot",
	}}
	service := Service{Paths: paths, Commands: commands, Out: io.Discard, UID: 501}
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRefusesLooseToken(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	service := Service{Paths: paths, Commands: &fakeCommands{}, Out: io.Discard, UID: 501}
	if err := service.Install(binary, paths.ConfigPath, paths.TokenPath); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("error = %v", err)
	}
}

func TestSetupWritesPrivateConfig(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot"}, owner: 987654321}
	var out strings.Builder
	err := Run(Options{Paths: paths, Service: false, RemoveOldBinary: true}, Deps{
		Out:        &out,
		In:         strings.NewReader(""),
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return binary, nil },
		ReadSecret: func(string) (string, error) { return "123:secret-token", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "123:secret-token") {
		t.Fatal("output leaked the token")
	}
	if !strings.Contains(out.String(), "@fixture_bot") || !strings.Contains(out.String(), "Open your bot") {
		t.Fatalf("output = %q", out.String())
	}
	if tg.verifyCalls != 1 || tg.ownerCalls != 1 {
		t.Fatalf("telegram calls = %d/%d", tg.verifyCalls, tg.ownerCalls)
	}
	for _, path := range []string{paths.ConfigPath, paths.TokenPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode = %v", path, info.Mode().Perm())
		}
	}
	if info, err := os.Stat(paths.ConfigDir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("config dir mode = %v, %v", info.Mode().Perm(), err)
	}
	token, err := os.ReadFile(paths.TokenPath)
	if err != nil || string(token) != "123:secret-token" {
		t.Fatalf("token = %q, %v", token, err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	alias := sanitizeAlias(filepath.Base(projectDir))
	resolvedProject, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OwnerID != 987654321 || cfg.Projects[alias] != resolvedProject || cfg.DefaultProject != alias {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.CakeBinary != "/usr/bin/cake" || cfg.StatePath != paths.StatePath {
		t.Fatalf("config paths = %+v", cfg)
	}
	if !cfg.Lanes.Coalesce || cfg.Lanes.MaxConcurrent != 1 || cfg.Routing.Topics != "off" {
		t.Fatalf("defaults = %+v %+v", cfg.Lanes, cfg.Routing)
	}
	if !cfg.Telemetry.Footer {
		t.Fatal("telemetry footer must default to true")
	}
	if cfg.Telegram.Format != "html" {
		t.Fatalf("telegram format = %q, want html", cfg.Telegram.Format)
	}
}

func TestResolveProjectsRejectsExactDuplicateAliases(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	_, _, err := resolveProjects(Options{
		Projects: []Project{{Alias: "one", Path: first}, {Alias: "one", Path: second}},
	}, Deps{})
	if err == nil || !strings.Contains(err.Error(), `duplicate project alias "one"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveProjectsRejectsCaseOnlyAliases(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	_, _, err := resolveProjects(Options{
		Projects: []Project{{Alias: "one", Path: first}, {Alias: "One", Path: second}},
	}, Deps{})
	if err == nil {
		t.Fatal("expected a case-only alias collision")
	}
	for _, want := range []string{`"one"`, `"One"`, "differ only by case"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

func TestResolveProjectsRejectsDuplicateResolvedPaths(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked-project")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, _, err := resolveProjects(Options{
		Projects: []Project{{Alias: "one", Path: target}, {Alias: "two", Path: link}},
	}, Deps{})
	if err == nil {
		t.Fatal("expected duplicate resolved project paths")
	}
	for _, want := range []string{`"one"`, `"two"`, "resolve to the same directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

func TestResolveProjectsAllowsDistinctAliasesAndPaths(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	projects, defaultProject, err := resolveProjects(Options{
		Projects:       []Project{{Alias: "one", Path: first}, {Alias: "Two", Path: second}},
		DefaultProject: "Two",
	}, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 || defaultProject != "Two" {
		t.Fatalf("projects = %v default = %q", projects, defaultProject)
	}
}

func TestSetupUsesProjectFlagsAndOwner(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot"}}
	var out strings.Builder
	err := Run(Options{
		Paths:          paths,
		OwnerID:        123,
		Projects:       []Project{{Alias: "one", Path: first}, {Alias: "two", Path: second}},
		DefaultProject: "two",
		CakeBinary:     "/usr/bin/cake",
		Service:        false,
	}, Deps{
		Out:        &out,
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getenv:     func(string) string { return "" },
		Getwd:      os.Getwd,
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		ReadSecret: func(string) (string, error) { return "123:secret-token", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tg.ownerCalls != 0 {
		t.Fatal("owner discovery ran with -owner-id")
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultProject != "two" || len(cfg.Projects) != 2 || cfg.OwnerID != 123 {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.Routing.Topics != "off" {
		t.Fatalf("topics without Telegram capability = %q, want off", cfg.Routing.Topics)
	}
}

func TestSetupEnablesTopicsForMultipleProjectsWhenSupported(t *testing.T) {
	paths := testPaths(t, "darwin")
	first := t.TempDir()
	second := t.TempDir()
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot", HasTopicsEnabled: true}}
	var out strings.Builder
	err := Run(Options{
		Paths:          paths,
		OwnerID:        123,
		Projects:       []Project{{Alias: "one", Path: first}, {Alias: "two", Path: second}},
		DefaultProject: "one",
		CakeBinary:     "/usr/bin/cake",
		Service:        false,
	}, testSetupDeps(&out, tg, "123:secret-token"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.Topics != "auto" {
		t.Fatalf("topics = %q, want auto", cfg.Routing.Topics)
	}
	if tg.verifyCalls != 1 || tg.ownerCalls != 0 {
		t.Fatalf("telegram calls = %d/%d, want 1/0", tg.verifyCalls, tg.ownerCalls)
	}
}

func TestSetupLeavesTopicsOffForSingleProjectEvenWhenSupported(t *testing.T) {
	paths := testPaths(t, "darwin")
	project := t.TempDir()
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot", HasTopicsEnabled: true}}
	var out strings.Builder
	err := Run(Options{
		Paths:      paths,
		OwnerID:    123,
		Projects:   []Project{{Alias: "one", Path: project}},
		CakeBinary: "/usr/bin/cake",
		Service:    false,
	}, testSetupDeps(&out, tg, "123:secret-token"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.Topics != "off" {
		t.Fatalf("single-project topics = %q, want off", cfg.Routing.Topics)
	}
}

func TestSetupForceRecomputesTopicsForMultipleProjects(t *testing.T) {
	paths := testPaths(t, "darwin")
	project := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, project)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	first := t.TempDir()
	second := t.TempDir()
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot", HasTopicsEnabled: true}}
	var out strings.Builder
	err := Run(Options{
		Paths:          paths,
		OwnerID:        123,
		Projects:       []Project{{Alias: "one", Path: first}, {Alias: "two", Path: second}},
		DefaultProject: "one",
		CakeBinary:     "/usr/bin/cake",
		Service:        false,
		Force:          true,
	}, testSetupDeps(&out, tg, "unused"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.Topics != "auto" {
		t.Fatalf("forced topics = %q, want auto", cfg.Routing.Topics)
	}
	if len(cfg.Projects) != 2 {
		t.Fatalf("forced projects = %v", cfg.Projects)
	}
	if tg.verifyCalls != 1 {
		t.Fatalf("verify calls = %d, want 1", tg.verifyCalls)
	}
}

func TestSetupInstallsService(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	tg := &fakeTelegram{info: telegram.BotInfo{Username: "fixture_bot"}, owner: 123}
	var out strings.Builder
	err := Run(Options{Paths: paths, Service: true}, Deps{
		Out:        &out,
		LookPath:   func(string) (string, error) { return "/usr/bin/cake", nil },
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return binary, nil },
		ReadSecret: func(string) (string, error) { return "123:secret-token", nil },
		Telegram:   tg,
		Commands:   commands,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.LaunchAgentPath()); err != nil {
		t.Fatal(err)
	}
	if !commands.saw("launchctl bootstrap gui/") {
		t.Fatalf("commands = %v", commands.calls)
	}
	if !strings.Contains(out.String(), "Installed launchd service") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestSetupMigratesAndInstallsService(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	oldBinary := filepath.Join(paths.Home, "bin", "cake-telegram")
	if err := os.MkdirAll(filepath.Dir(oldBinary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBinary, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.WriteFile(binary, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{}
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	var out strings.Builder
	err := Run(Options{Paths: paths, Service: true, RemoveOldBinary: true}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return binary, nil },
		Telegram:   tg,
		Commands:   commands,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
		t.Fatal("migrated setup contacted Telegram")
	}
	if _, err := os.Stat(paths.LaunchAgentPath()); err != nil {
		t.Fatal("new service was not installed")
	}
	if _, err := os.Stat(paths.LegacyLaunchAgentPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old service file still exists")
	}
	if _, err := os.Stat(oldBinary); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old binary still exists")
	}
	if !commands.saw("launchctl bootout gui/") || !commands.saw("launchctl bootstrap gui/") {
		t.Fatalf("commands = %v", commands.calls)
	}
	token, err := os.ReadFile(paths.TokenPath)
	if err != nil || string(token) != "123:legacy" {
		t.Fatalf("token = %q, %v", token, err)
	}
}

func TestSetupRejectsUnsafeTokenFile(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, Paths)
		want  string
	}{
		{name: "loose mode", setup: func(t *testing.T, paths Paths) {
			if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0644); err != nil {
				t.Fatal(err)
			}
		}, want: "0600"},
		{name: "symlink", setup: func(t *testing.T, paths Paths) {
			target := filepath.Join(t.TempDir(), "real-token")
			if err := os.WriteFile(target, []byte("123:token"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, paths.TokenPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}, want: "symlink"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := testPaths(t, "darwin")
			if err := os.MkdirAll(paths.ConfigDir, 0700); err != nil {
				t.Fatal(err)
			}
			tt.setup(t, paths)
			tg := &fakeTelegram{err: errors.New("must not call Telegram")}
			err := Run(Options{Paths: paths, Service: false}, Deps{
				Out:        io.Discard,
				Getenv:     func(string) string { return "" },
				Getwd:      func() (string, error) { return t.TempDir(), nil },
				Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
				Telegram:   tg,
				Commands:   &fakeCommands{},
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
			if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
				t.Fatal("unsafe token file reached Telegram verification")
			}
			if _, statErr := os.Stat(paths.ConfigPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("configuration written after token validation failed")
			}
		})
	}
}

func TestSetupExistingConfigRequiresTokenWithoutService(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	err := Run(Options{Paths: paths, Service: false}, Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err == nil || !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), "-token-file") {
		t.Fatalf("error = %v, want missing token with -token-file hint", err)
	}
	if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
		t.Fatal("existing configuration contacted Telegram")
	}
}

func TestSetupExistingConfigWritesEnvTokenWithoutService(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	var out strings.Builder
	err := Run(Options{Paths: paths, Service: false}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "  123:env-token\n" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
		t.Fatal("existing configuration contacted Telegram")
	}
	data, err := os.ReadFile(paths.TokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "123:env-token" {
		t.Fatalf("token = %q", data)
	}
	info, err := os.Stat(paths.TokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("token mode = %v, want 0600", info.Mode().Perm())
	}
	if !strings.Contains(out.String(), "Wrote bot token") || strings.Contains(out.String(), "123:env-token") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestSetupExistingConfigRejectsUnsafeTokenWithoutService(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0644); err != nil {
		t.Fatal(err)
	}
	err := Run(Options{Paths: paths, Service: false}, Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "123:other" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   &fakeTelegram{err: errors.New("must not call Telegram")},
		Commands:   &fakeCommands{},
	})
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("error = %v, want mode 0600 refusal", err)
	}
	data, err := os.ReadFile(paths.TokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "123:existing" {
		t.Fatalf("unsafe token was overwritten: %q", data)
	}
}

func TestSetupRejectsSymlinkEnvFile(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "real-env")
	if err := os.WriteFile(target, []byte("SECRET=value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, paths.EnvPath()); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	err := Run(Options{Paths: paths, Service: false}, Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   &fakeTelegram{err: errors.New("must not call Telegram")},
		Commands:   &fakeCommands{},
	})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error = %v, want symlink refusal", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0644 {
		t.Fatalf("symlink target mode = %v, want unchanged 0644", info.Mode().Perm())
	}
}

func TestSetupPreservesExistingConfiguration(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	var out strings.Builder
	err = Run(Options{Paths: paths, Service: false}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
		t.Fatal("existing configuration contacted Telegram")
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("existing configuration was rewritten")
	}
	if !strings.Contains(out.String(), "Configuration already exists") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestSetupWarnsOnLegacyCompactionConfig(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["compaction"] = map[string]any{"enabled": true, "binary": "cake-compact"}
	modified, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigPath, append(modified, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = Run(Options{Paths: paths, Service: false}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   &fakeTelegram{err: errors.New("must not call Telegram")},
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cake-bot: warning:", "cake-compact", "Cake's settings"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output = %q, want %q", out.String(), want)
		}
	}
}

func TestSetupMigratesLegacyInstallWithoutReprompting(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	oldBinary := filepath.Join(paths.Home, "bin", "cake-telegram")
	if err := os.MkdirAll(filepath.Dir(oldBinary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBinary, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	var out strings.Builder
	err := Run(Options{Paths: paths, Service: false, RemoveOldBinary: true}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tg.verifyCalls != 0 || tg.ownerCalls != 0 {
		t.Fatal("migrated install contacted Telegram")
	}
	if _, err := os.Stat(paths.LegacyDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy directory still exists")
	}
	if _, err := os.Stat(oldBinary); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old binary still exists")
	}
	token, err := os.ReadFile(paths.TokenPath)
	if err != nil || string(token) != "123:legacy" {
		t.Fatalf("token = %q, %v", token, err)
	}
	if !strings.Contains(out.String(), "Migrated") || !strings.Contains(out.String(), "Configuration already exists") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestSetupLeavesLegacyWhenNewConfigExists(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	createLegacyInstall(t, paths, projectDir)
	before, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{err: errors.New("must not call Telegram")}
	var out strings.Builder
	err = Run(Options{Paths: paths, Service: false}, Deps{
		Out:        &out,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.LegacyDir); err != nil {
		t.Fatal("legacy data was removed despite an existing configuration")
	}
	after, err := os.ReadFile(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("existing configuration was rewritten")
	}
	if !strings.Contains(out.String(), "leaving the old data untouched") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestSetupRejectsFailedVerificationWithoutWriting(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	tg := &fakeTelegram{err: errors.New("invalid token")}
	err := Run(Options{Paths: paths, Service: false}, Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		ReadSecret: func(string) (string, error) { return "bad", nil },
		Telegram:   tg,
		Commands:   &fakeCommands{},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, statErr := os.Stat(paths.ConfigPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("configuration written after failed verification")
	}
	if _, statErr := os.Stat(paths.TokenPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("token written after failed verification")
	}
}

func TestSetupRejectsStaleCakeBinaryAndRepairsWithFlag(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.CakeBinary = filepath.Join(t.TempDir(), "missing-cake")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigPath, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Commands:   &fakeCommands{},
	}
	err = Run(Options{Paths: paths, Service: false}, deps)
	if err == nil || !strings.Contains(err.Error(), "not runnable") || !strings.Contains(err.Error(), "-cake") {
		t.Fatalf("error = %v", err)
	}

	replacement := filepath.Join(t.TempDir(), "cake")
	if err := os.WriteFile(replacement, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := Run(Options{Paths: paths, Service: false, CakeBinary: replacement}, deps); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(paths.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.CakeBinary != replacement {
		t.Fatalf("cake_binary = %q, want %q", loaded.CakeBinary, replacement)
	}
	if info, err := os.Stat(paths.EnvPath()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("environment file mode = %v, %v", info, err)
	}
}

func TestSetupCreatesAndSecuresEnvironmentFile(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:existing"), 0600); err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		Out:        io.Discard,
		Getenv:     func(string) string { return "" },
		Getwd:      func() (string, error) { return projectDir, nil },
		Executable: func() (string, error) { return "/usr/bin/cake-bot", nil },
		Commands:   &fakeCommands{},
	}
	var out strings.Builder
	deps.Out = &out
	if err := Run(Options{Paths: paths, Service: false}, deps); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(paths.EnvPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("environment file mode = %v", info.Mode().Perm())
	}
	if !strings.Contains(out.String(), "Created environment file") || !strings.Contains(out.String(), paths.EnvPath()) {
		t.Fatalf("output = %q", out.String())
	}

	if err := os.WriteFile(paths.EnvPath(), []byte("SECRET=value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(paths.EnvPath(), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Run(Options{Paths: paths, Service: false}, deps); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(paths.EnvPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("environment file mode after repair = %v", info.Mode().Perm())
	}
	if !strings.Contains(out.String(), "Secured environment file") || !strings.Contains(out.String(), "1 variable(s)") {
		t.Fatalf("output = %q", out.String())
	}
	body, err := os.ReadFile(paths.EnvPath())
	if err != nil || string(body) != "SECRET=value\n" {
		t.Fatalf("environment file = %q, %v", body, err)
	}
}

func TestMigratePreservesLaunchAgentEnvironment(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	createLegacyInstall(t, paths, projectDir)
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>com.travisennis.cake-telegram</string>
<key>EnvironmentVariables</key><dict>
<key>OPENCODE_ZEN_API_TOKEN</key><string>secret-value</string>
<key>PATH</key><string>/usr/bin</string>
</dict>
</dict></plist>
`
	if err := os.WriteFile(paths.LegacyLaunchAgentPath(), []byte(plist), 0644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := Migrate(MigrateOptions{Paths: paths, Commands: &fakeCommands{}, Out: &out}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(paths.EnvPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("environment file mode = %v", info.Mode().Perm())
	}
	body, err := os.ReadFile(paths.EnvPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "OPENCODE_ZEN_API_TOKEN=secret-value") || strings.Contains(string(body), "PATH=") {
		t.Fatalf("environment file = %q", body)
	}
	if !strings.Contains(out.String(), "Preserved 1 service environment variable") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestServiceInstallFailsWhenStatusFails(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	service := Service{Paths: paths, Commands: &fakeCommands{failPrefix: "launchctl print"}, Out: io.Discard, UID: 501}
	err := service.Install(binary, paths.ConfigPath, paths.TokenPath)
	if err == nil || !strings.Contains(err.Error(), "did not stay loaded") {
		t.Fatalf("error = %v", err)
	}
}

func TestServiceSecuresLooseEnvironmentFile(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.EnvPath(), []byte("SECRET=value\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(paths.EnvPath(), 0644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	service := Service{Paths: paths, Commands: &fakeCommands{}, Out: &out, UID: 501}
	if err := service.Install(binary, paths.ConfigPath, paths.TokenPath); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(paths.EnvPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("environment file mode = %v", info.Mode().Perm())
	}
	if !strings.Contains(out.String(), "Secured environment file") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestServiceRefusesMalformedEnvironmentFile(t *testing.T) {
	paths := testPaths(t, "darwin")
	projectDir := t.TempDir()
	writeTestConfig(t, paths.ConfigPath, paths.StatePath, projectDir)
	if err := os.WriteFile(paths.TokenPath, []byte("123:token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.EnvPath(), []byte("NOT_AN_ASSIGNMENT\n"), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(paths.Home, "bin", "cake-bot")
	if err := os.MkdirAll(filepath.Dir(binary), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	service := Service{Paths: paths, Commands: &fakeCommands{}, Out: io.Discard, UID: 501}
	err := service.Install(binary, paths.ConfigPath, paths.TokenPath)
	if err == nil || !strings.Contains(err.Error(), "expected KEY=VALUE") {
		t.Fatalf("error = %v", err)
	}
}

func TestResolveProjectsRejectsReservedAliases(t *testing.T) {
	for _, alias := range []string{"all", "ALL", "-notes"} {
		_, _, err := resolveProjects(Options{Projects: []Project{{Alias: alias, Path: t.TempDir()}}}, Deps{})
		if err == nil {
			t.Fatalf("resolveProjects accepted %q", alias)
		}
	}
}

func TestSanitizeAlias(t *testing.T) {
	for input, want := range map[string]string{
		"cake-repl":  "cake-repl",
		"my project": "my-project",
		"!!!":        "project",
		"a/b":        "a-b",
	} {
		if got := sanitizeAlias(input); got != want {
			t.Fatalf("sanitizeAlias(%q) = %q, want %q", input, got, want)
		}
	}
}

package main

import (
	"bytes"
	"errors"
	"flag"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestPrintBotInfoOnlyPrintsCapabilityFields(t *testing.T) {
	var out bytes.Buffer
	printBotInfo(&out, telegram.BotInfo{
		ID:                        12345,
		Username:                  "cake_bot",
		HasTopicsEnabled:          true,
		AllowsUsersToCreateTopics: false,
	})
	want := "username: cake_bot\nhas_topics_enabled: true\nallows_users_to_create_topics: false\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "12345") {
		t.Fatal("output includes bot id")
	}
}

func TestPrintConfigOmitsSecretsAndSortsProjects(t *testing.T) {
	var out bytes.Buffer
	printConfig(&out, "/tmp/config.json", config.Config{
		OwnerID:        987654321,
		Projects:       map[string]string{"zeta": "/tmp/zeta", "alpha": "/tmp/alpha"},
		DefaultProject: "alpha",
		CakeBinary:     "/opt/cake",
		StatePath:      "/tmp/state.json",
		Lanes:          config.Lanes{MaxConcurrent: 3, MaxPendingPerProject: 7, MaxResidentOwners: 5, Coalesce: false},
		Routing:        config.Routing{Topics: "off", Reply: false, Prefix: true},
		Telemetry:      config.Telemetry{Footer: true},
		Telegram:       config.Telegram{Format: "html"},
	})
	want := "config: /tmp/config.json\n" +
		"projects:\n" +
		"  alpha: /tmp/alpha\n" +
		"  zeta: /tmp/zeta\n" +
		"default_project: alpha (initial selection)\n" +
		"cake_binary: /opt/cake\n" +
		"environment_file: /tmp/env\n" +
		"state_path: /tmp/state.json\n" +
		"lanes:\n" +
		"  max_concurrent: 3\n" +
		"  max_pending_per_project: 7\n" +
		"  max_resident_owners: 5\n" +
		"  coalesce: false\n" +
		"routing:\n  topics: off\n" +
		"  reply: false\n" +
		"  prefix: true\n" +
		"telegram:\n  format: html\n" +
		"telemetry:\n  footer: true\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "987654321") || strings.Contains(out.String(), "owner_id") {
		t.Fatal("output includes owner id")
	}
}

func TestValidateModes(t *testing.T) {
	tests := []struct {
		name       string
		check      bool
		checkBot   bool
		discover   bool
		showConfig bool
		version    bool
		wantErr    bool
	}{
		{name: "no mode"},
		{name: "version only", version: true},
		{name: "check only", check: true},
		{name: "show config only", showConfig: true},
		{name: "check and version", check: true, version: true, wantErr: true},
		{name: "show config and check", showConfig: true, check: true, wantErr: true},
		{name: "all modes", check: true, checkBot: true, discover: true, showConfig: true, version: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateModes(tt.check, tt.checkBot, tt.discover, tt.showConfig, tt.version)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateModes() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestBuildVersionFrom(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		want buildVersion
	}{
		{
			name: "vcs metadata",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "v1.2.3"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abc123"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: buildVersion{Version: "v1.2.3", Revision: "abc123", Modified: "true"},
		},
		{
			name: "no vcs metadata",
			info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}},
			want: buildVersion{Version: "(devel)", Revision: "unknown", Modified: "unknown"},
		},
		{
			name: "no build info",
			want: buildVersion{Version: "unknown", Revision: "unknown", Modified: "unknown"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildVersionFrom(tt.info); got != tt.want {
				t.Fatalf("buildVersionFrom() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPrintVersion(t *testing.T) {
	var out bytes.Buffer
	printVersion(&out, buildVersion{Version: "v1.2.3", Revision: "abc123", Modified: "false"})
	want := "version: v1.2.3\nrevision: abc123\nmodified: false\n"
	if got := out.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestPrintUsageListsHelp(t *testing.T) {
	var out bytes.Buffer
	printUsage(&out)
	for _, want := range []string{"cake-bot help", "cake-bot logs", "cake-bot doctor"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("usage = %q, want %q", out.String(), want)
		}
	}
}

func TestInjectedBinaryVersionWins(t *testing.T) {
	old := binaryVersion
	binaryVersion = "0.1.0"
	defer func() { binaryVersion = old }()
	if got := currentBuildVersion().Version; got != "0.1.0" {
		t.Fatalf("version = %q, want 0.1.0", got)
	}
}

func TestUnknownCommandSuggestsLogs(t *testing.T) {
	err := unknownCommand("log", []string{"-15"})
	var usage usageError
	if !errors.As(err, &usage) {
		t.Fatalf("error type = %T, want usageError", err)
	}
	for _, want := range []string{
		`unknown command "log"`,
		`did you mean "logs"`,
		"cake-bot logs -n 15",
		`cake-bot help`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	}
}

func TestUnknownCommandWithoutLineCount(t *testing.T) {
	err := unknownCommand("log", nil)
	if !strings.Contains(err.Error(), "cake-bot logs\n") {
		t.Fatalf("error = %q, want the plain logs command", err)
	}
}

func TestSuggest(t *testing.T) {
	tests := map[string]string{
		"log":      "logs",
		"logss":    "logs",
		"serv":     "service",
		"proj":     "project",
		"doctr":    "doctor",
		"versoin":  "version",
		"nonsense": "",
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			if got := suggest(name, commandNames); got != want {
				t.Fatalf("suggest(%q) = %q, want %q", name, got, want)
			}
		})
	}
}

func TestSuggestServiceAction(t *testing.T) {
	actions := []string{"install", "restart", "start", "status", "stop", "uninstall"}
	for name, want := range map[string]string{"restat": "restart", "stp": "stop", "strat": "start"} {
		t.Run(name, func(t *testing.T) {
			if got := suggest(name, actions); got != want {
				t.Fatalf("suggest(%q) = %q, want %q", name, got, want)
			}
		})
	}
}

func TestReorderFlags(t *testing.T) {
	fs := flag.NewFlagSet("project add", flag.ContinueOnError)
	fs.SetOutput(&bytes.Buffer{})
	alias := fs.String("alias", "", "alias")
	hook := fs.Bool("hook", false, "hook")
	fs.String("config", "", "config")
	args := reorderFlags(fs, []string{"/tmp/project", "-alias", "notes", "-hook", "-config", "/tmp/config.json"})
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) != "/tmp/project" || *alias != "notes" || !*hook {
		t.Fatalf("args = %q, alias=%q hook=%t", fs.Args(), *alias, *hook)
	}
}

func TestGroupHelp(t *testing.T) {
	for _, args := range [][]string{{"-help"}, {"--help"}, {"-h"}} {
		if err := runProject(args); err != nil {
			t.Fatalf("runProject(%q) = %v", args, err)
		}
		if err := runService(args); err != nil {
			t.Fatalf("runService(%q) = %v", args, err)
		}
	}
}

func TestProjectCommandUsage(t *testing.T) {
	err := runProject(nil)
	var usage usageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "add, remove, or list") {
		t.Fatalf("no-action error = %v", err)
	}
	err = runProject([]string{"nope"})
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "unknown project action") {
		t.Fatalf("unknown-action error = %v", err)
	}
}

func TestRequestedLogLines(t *testing.T) {
	tests := []struct {
		args []string
		want int
		ok   bool
	}{
		{args: []string{"-15"}, want: 15, ok: true},
		{args: []string{"-f", "-42"}, want: 42, ok: true},
		{args: []string{"-n", "7"}, want: 7, ok: true},
		{args: []string{"-n=9"}, want: 9, ok: true},
		{args: []string{"-n", "nope"}, ok: false},
		{args: []string{"--15"}, ok: false},
		{args: nil, ok: false},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			got, ok := requestedLogLines(tt.args)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("requestedLogLines(%q) = %d, %t; want %d, %t", tt.args, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestExpandTailStyle(t *testing.T) {
	tests := []struct {
		args []string
		want []string
	}{
		{args: []string{"-15"}, want: []string{"-n", "15"}},
		{args: []string{"-f", "-15"}, want: []string{"-f", "-n", "15"}},
		{args: []string{"-n", "15"}, want: []string{"-n", "15"}},
		{args: []string{"-n", "-5"}, want: []string{"-n", "-5"}},
		{args: []string{"--15"}, want: []string{"--15"}},
		{args: []string{"file"}, want: []string{"file"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			if got := expandTailStyle(tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expandTailStyle(%q) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestUnexpectedArgsNamesTheArguments(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(&bytes.Buffer{})
	fs.Int("n", 0, "number of lines")
	if err := fs.Parse([]string{"-n", "5", "log", "-15"}); err != nil {
		t.Fatal(err)
	}
	err := unexpectedArgs(fs, "run test -help")
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{`"log"`, `"-15"`, "run test -help"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	}
}

func TestProjectFlags(t *testing.T) {
	var projects projectFlags
	for _, value := range []string{"cake=/tmp/cake", "/tmp/other"} {
		if err := projects.Set(value); err != nil {
			t.Fatal(err)
		}
	}
	if len(projects) != 2 || projects[0].Alias != "cake" || projects[0].Path != "/tmp/cake" || projects[1].Alias != "" {
		t.Fatalf("projects = %+v", projects)
	}
	if projects.String() != "cake=/tmp/cake,=/tmp/other" {
		t.Fatalf("string = %q", projects.String())
	}
	if err := projects.Set("cake="); err == nil {
		t.Fatal("expected an empty path error")
	}
}

func TestResolveTokenPathDefaultsBesideConfig(t *testing.T) {
	if got, want := resolveTokenPath("/tmp/custom/config.json", ""), filepath.Join("/tmp/custom", "bot-token"); got != want {
		t.Fatalf("default token path = %q, want %q", got, want)
	}
	if got := resolveTokenPath("/tmp/custom/config.json", "/secret/bot-token"); got != "/secret/bot-token" {
		t.Fatalf("explicit token path = %q", got)
	}
}

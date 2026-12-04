package main

import (
	"bytes"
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
		Lanes:          config.Lanes{MaxConcurrent: 3, MaxPendingPerProject: 7, Coalesce: false},
		Routing:        config.Routing{Topics: "off", Reply: false, Prefix: true},
		Telemetry:      config.Telemetry{Footer: true},
		Telegram:       config.Telegram{Format: "html"},
		Compaction:     config.Compaction{Enabled: true, Binary: "/opt/cake-compact", ThresholdPercent: 75, KeepTokens: 20000},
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
		"  coalesce: false\n" +
		"routing:\n  topics: off\n" +
		"  reply: false\n" +
		"  prefix: true\n" +
		"telegram:\n  format: html\n" +
		"telemetry:\n  footer: true\n" +
		"compaction:\n" +
		"  enabled: true\n" +
		"  binary: /opt/cake-compact\n" +
		"  threshold_percent: 75\n" +
		"  keep_tokens: 20000\n"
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

func TestInjectedBinaryVersionWins(t *testing.T) {
	old := binaryVersion
	binaryVersion = "0.1.0"
	defer func() { binaryVersion = old }()
	if got := currentBuildVersion().Version; got != "0.1.0" {
		t.Fatalf("version = %q, want 0.1.0", got)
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

package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := Config{OwnerID: 123, Projects: map[string]string{"test": dir}, DefaultProject: "test", StatePath: filepath.Join(dir, "state.json"), Lanes: Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true}}
	for _, tc := range []struct {
		name   string
		change func(*Config)
		bad    bool
	}{
		{"valid", func(c *Config) {}, false},
		{"owner required", func(c *Config) { c.OwnerID = 0 }, true},
		{"absolute directory", func(c *Config) { c.Projects = map[string]string{"test": "relative"} }, true},
		{"known default", func(c *Config) { c.DefaultProject = "missing" }, true},
		{"absolute state", func(c *Config) { c.StatePath = "relative" }, true},
		{"lane concurrency positive", func(c *Config) { c.Lanes.MaxConcurrent = 0 }, true},
		{"lane pending positive", func(c *Config) { c.Lanes.MaxPendingPerProject = 0 }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.change(&c)
			data, _ := json.Marshal(c)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestLoadRejectsCaseOnlyProjectAliases(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	path := writeConfigForTest(t, Config{
		OwnerID:        123,
		Projects:       map[string]string{"cake": first, "Cake": second},
		DefaultProject: "cake",
	})
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected a case-only alias collision")
	}
	for _, want := range []string{`"Cake"`, `"cake"`, "differ only by case"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

func TestLoadRejectsDuplicateResolvedProjectPaths(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked-project")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := writeConfigForTest(t, Config{
		OwnerID:        123,
		Projects:       map[string]string{"one": target, "two": link},
		DefaultProject: "one",
	})
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected duplicate resolved project paths")
	}
	for _, want := range []string{`"one"`, `"two"`, "resolve to the same directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
}

func TestLoadAllowsDistinctAliasesAndPaths(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	path := writeConfigForTest(t, Config{
		OwnerID:        123,
		Projects:       map[string]string{"cake": first, "Cake-Repl": second},
		DefaultProject: "cake",
	})
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Projects) != 2 {
		t.Fatalf("projects = %v, want 2", loaded.Projects)
	}
}

func TestLoadLaneDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q`, dir, filepath.Join(dir, "state.json"))
	for _, tc := range []struct {
		name     string
		extra    string
		max      int
		pending  int
		resident int
		coalesce bool
	}{
		{"omitted", "}", 1, 20, 4, true},
		{"empty object", `,"lanes":{}}`, 1, 20, 4, true},
		{"explicit", `,"lanes":{"max_concurrent":3,"max_pending_per_project":5,"coalesce":false}}`, 3, 5, 4, false},
		{"resident follows concurrency above four", `,"lanes":{"max_concurrent":6}}`, 6, 20, 6, true},
		{"explicit resident", `,"lanes":{"max_concurrent":3,"max_resident_owners":5,"max_pending_per_project":5}}`, 3, 5, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.Lanes.MaxConcurrent != tc.max || c.Lanes.MaxPendingPerProject != tc.pending || c.Lanes.MaxResidentOwners != tc.resident || c.Lanes.Coalesce != tc.coalesce {
				t.Fatalf("lanes = %+v, want max=%d pending=%d resident=%d coalesce=%t", c.Lanes, tc.max, tc.pending, tc.resident, tc.coalesce)
			}
		})
	}
}

func TestLoadRejectsResidentOwnersBelowConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	doc := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q,"lanes":{"max_concurrent":3,"max_resident_owners":2}}`, dir, filepath.Join(dir, "state.json"))
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "max_resident_owners") {
		t.Fatalf("error = %v, want max_resident_owners rejection", err)
	}
}

func TestLoadRoutingDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q`, dir, filepath.Join(dir, "state.json"))
	for _, tc := range []struct {
		name   string
		extra  string
		reply  bool
		prefix bool
	}{
		{"omitted", "}", true, true},
		{"empty object", `,"routing":{}}`, true, true},
		{"explicit", `,"routing":{"reply":false,"prefix":false}}`, false, false},
		{"reply only", `,"routing":{"reply":false}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.Routing.Reply != tc.reply || c.Routing.Prefix != tc.prefix {
				t.Fatalf("routing = %+v, want reply=%t prefix=%t", c.Routing, tc.reply, tc.prefix)
			}
		})
	}
}

func TestLoadTelegramFormatDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q`, dir, filepath.Join(dir, "state.json"))
	for _, tc := range []struct {
		name   string
		extra  string
		format string
		bad    bool
	}{
		{"omitted", "}", "html", false},
		{"empty object", `,"telegram":{}}`, "html", false},
		{"html", `,"telegram":{"format":"html"}}`, "html", false},
		{"plain", `,"telegram":{"format":"plain"}}`, "plain", false},
		{"invalid", `,"telegram":{"format":"markdown"}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v", err)
			}
			if err == nil && c.Telegram.Format != tc.format {
				t.Fatalf("format = %q, want %q", c.Telegram.Format, tc.format)
			}
		})
	}
}

func TestLoadTelemetryDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q`, dir, filepath.Join(dir, "state.json"))
	for _, tc := range []struct {
		name   string
		extra  string
		footer bool
	}{
		{"omitted", "}", true},
		{"empty object", `,"telemetry":{}}`, true},
		{"explicit true", `,"telemetry":{"footer":true}}`, true},
		{"explicit false", `,"telemetry":{"footer":false}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.Telemetry.Footer != tc.footer {
				t.Fatalf("telemetry = %+v, want footer=%t", c.Telemetry, tc.footer)
			}
		})
	}
}

func TestExampleConfigLoadsWithDocumentedLaneAndRoutingDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var lanes Lanes
	if err := json.Unmarshal(raw["lanes"], &lanes); err != nil {
		t.Fatalf("example lanes: %v", err)
	}
	wantLanes := Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, MaxResidentOwners: 4, Coalesce: true}
	if lanes != wantLanes {
		t.Fatalf("example lanes = %+v, want %+v", lanes, wantLanes)
	}
	var routing Routing
	if err := json.Unmarshal(raw["routing"], &routing); err != nil {
		t.Fatalf("example routing: %v", err)
	}
	if routing.Topics != "off" || !routing.Reply || !routing.Prefix {
		t.Fatalf("example routing = %+v, want reply and prefix only", routing)
	}

	// The checked-in example uses illustrative machine paths. Load a copy with a
	// temporary project and state path to validate the rest of the document.
	var example Config
	if err := json.Unmarshal(data, &example); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	example.Projects = map[string]string{"cake": dir}
	example.StatePath = filepath.Join(dir, "state.json")
	modified, err := json.Marshal(example)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, modified, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Lanes != wantLanes || loaded.Routing != (Routing{Topics: "off", Reply: true, Prefix: true}) {
		t.Fatalf("loaded example lanes/routing = %+v %+v", loaded.Lanes, loaded.Routing)
	}
	if !loaded.Telemetry.Footer {
		t.Fatal("example telemetry footer must default to true")
	}
	if loaded.Telegram.Format != "html" {
		t.Fatalf("example telegram format = %q, want html", loaded.Telegram.Format)
	}
}

func writeConfigForTest(t *testing.T, cfg Config) string {
	t.Helper()
	dir := t.TempDir()
	if cfg.StatePath == "" {
		cfg.StatePath = filepath.Join(dir, "state.json")
	}
	if cfg.Lanes.MaxConcurrent == 0 {
		cfg.Lanes.MaxConcurrent = 1
	}
	if cfg.Lanes.MaxPendingPerProject == 0 {
		cfg.Lanes.MaxPendingPerProject = 20
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadIgnoresLegacyCompactionWithWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	for _, key := range []string{"compaction", "Compaction"} {
		t.Run(key, func(t *testing.T) {
			doc := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q,%q:{"enabled":true,"binary":"cake-compact","threshold_percent":75,"keep_tokens":20000}}`, dir, filepath.Join(dir, "state.json"), key)
			if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
				t.Fatal(err)
			}
			c, warnings, err := LoadWithWarnings(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(warnings) != 1 {
				t.Fatalf("warnings = %q, want 1", warnings)
			}
			for _, want := range []string{path, "cake-compact", "Cake's settings", "[compaction] enabled = false"} {
				if !strings.Contains(warnings[0], want) {
					t.Fatalf("warning = %q, want %q", warnings[0], want)
				}
			}
			if _, err := Load(path); err != nil {
				t.Fatalf("Load rejected legacy compaction: %v", err)
			}
			if c.OwnerID != 123 || c.DefaultProject != "test" {
				t.Fatalf("loaded config = %+v", c)
			}
		})
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	doc := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q,"unexpected":true}`, dir, filepath.Join(dir, "state.json"))
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadWithWarnings(path); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("error = %v, want unknown field rejection", err)
	}
}

func TestLoadRejectsReservedAliases(t *testing.T) {
	for _, alias := range []string{"all", "ALL", "-notes"} {
		t.Run(alias, func(t *testing.T) {
			path := writeConfigForTest(t, Config{
				OwnerID:        123,
				Projects:       map[string]string{alias: t.TempDir()},
				DefaultProject: alias,
			})
			if _, err := Load(path); err == nil {
				t.Fatalf("accepted reserved alias %q", alias)
			}
		})
	}
}

package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
		{"compaction threshold range", func(c *Config) { c.Compaction.ThresholdPercent = 101 }, true},
		{"compaction keep nonnegative", func(c *Config) { c.Compaction.KeepTokens = -1 }, true},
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

func TestLoadLaneDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := fmt.Sprintf(`{"owner_id":123,"projects":{"test":%q},"default_project":"test","state_path":%q`, dir, filepath.Join(dir, "state.json"))
	for _, tc := range []struct {
		name     string
		extra    string
		max      int
		pending  int
		coalesce bool
	}{
		{"omitted", "}", 1, 20, true},
		{"empty object", `,"lanes":{}}`, 1, 20, true},
		{"explicit", `,"lanes":{"max_concurrent":3,"max_pending_per_project":5,"coalesce":false}}`, 3, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.Lanes.MaxConcurrent != tc.max || c.Lanes.MaxPendingPerProject != tc.pending || c.Lanes.Coalesce != tc.coalesce {
				t.Fatalf("lanes = %+v, want max=%d pending=%d coalesce=%t", c.Lanes, tc.max, tc.pending, tc.coalesce)
			}
		})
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

func TestLoadCompactionDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data, _ := json.Marshal(Config{
		OwnerID:        123,
		Projects:       map[string]string{"test": dir},
		DefaultProject: "test",
		StatePath:      filepath.Join(dir, "state.json"),
		Lanes:          Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true},
	})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Compaction.Enabled {
		t.Fatal("compaction must be disabled by default")
	}
	if c.Compaction.Binary != "cake-compact" || c.Compaction.ThresholdPercent != 80 || c.Compaction.KeepTokens != 0 {
		t.Fatalf("compaction defaults = %+v", c.Compaction)
	}
}

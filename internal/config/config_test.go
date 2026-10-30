package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	base := Config{OwnerID: 123, Projects: map[string]string{"test": dir}, DefaultProject: "test", StatePath: filepath.Join(dir, "state.json")}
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

func TestLoadCompactionDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data, _ := json.Marshal(Config{
		OwnerID:        123,
		Projects:       map[string]string{"test": dir},
		DefaultProject: "test",
		StatePath:      filepath.Join(dir, "state.json"),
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

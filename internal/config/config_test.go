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

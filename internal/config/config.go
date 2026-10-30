package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

type Config struct {
	OwnerID        int64             `json:"owner_id"`
	Projects       map[string]string `json:"projects"`
	DefaultProject string            `json:"default_project"`
	CakeBinary     string            `json:"cake_binary"`
	StatePath      string            `json:"state_path"`
	Compaction     Compaction        `json:"compaction"`
}

// Compaction configures the optional post-turn cake-compact invocation.
type Compaction struct {
	Enabled          bool   `json:"enabled"`
	Binary           string `json:"binary"`
	ThresholdPercent int    `json:"threshold_percent"`
	KeepTokens       int    `json:"keep_tokens"`
}

func Load(path string) (Config, error) {
	var c Config
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, fmt.Errorf("configuration: %w", err)
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return c, errors.New("configuration must contain exactly one JSON object")
	}
	if c.OwnerID <= 0 {
		return c, errors.New("owner_id must be your positive numeric Telegram user ID")
	}
	if len(c.Projects) == 0 {
		return c, errors.New("configure at least one project")
	}
	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	for name, path := range c.Projects {
		if !valid.MatchString(name) {
			return c, fmt.Errorf("invalid project alias %q", name)
		}
		if !filepath.IsAbs(path) {
			return c, fmt.Errorf("project %s requires an absolute directory", name)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return c, fmt.Errorf("project %s: %w", name, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return c, err
		}
		if !info.IsDir() {
			return c, fmt.Errorf("project %s is not a directory", name)
		}
		c.Projects[name] = resolved
	}
	if _, ok := c.Projects[c.DefaultProject]; !ok {
		return c, errors.New("default_project must name a configured project")
	}
	if c.CakeBinary == "" {
		c.CakeBinary = "cake"
	}
	if c.StatePath == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return c, err
		}
		c.StatePath = filepath.Join(dir, "cake-telegram", "state.json")
	}
	if !filepath.IsAbs(c.StatePath) {
		return c, errors.New("state_path must be absolute")
	}
	if c.Compaction.Binary == "" {
		c.Compaction.Binary = "cake-compact"
	}
	if c.Compaction.ThresholdPercent == 0 {
		c.Compaction.ThresholdPercent = 80
	}
	if c.Compaction.ThresholdPercent < 1 || c.Compaction.ThresholdPercent > 100 {
		return c, errors.New("compaction.threshold_percent must be between 1 and 100")
	}
	if c.Compaction.KeepTokens < 0 {
		return c, errors.New("compaction.keep_tokens must not be negative")
	}
	return c, nil
}

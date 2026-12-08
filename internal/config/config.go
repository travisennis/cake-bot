package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type Config struct {
	OwnerID        int64             `json:"owner_id"`
	Projects       map[string]string `json:"projects"`
	DefaultProject string            `json:"default_project"`
	CakeBinary     string            `json:"cake_binary"`
	StatePath      string            `json:"state_path"`
	Compaction     Compaction        `json:"compaction"`
	Lanes          Lanes             `json:"lanes"`
	Routing        Routing           `json:"routing"`
	Telemetry      Telemetry         `json:"telemetry"`
	Telegram       Telegram          `json:"telegram"`
}

// Telemetry controls the compact turn summary appended to replies.
type Telemetry struct {
	Footer bool `json:"footer"`
}

// Telegram controls outbound message rendering.
type Telegram struct {
	Format string `json:"format"`
}

// Routing configures deterministic project selection for ordinary messages.
type Routing struct {
	Topics string `json:"topics,omitempty"`
	Reply  bool   `json:"reply"`
	Prefix bool   `json:"prefix"`
}

// Lanes configures per-project scheduling and message coalescing.
type Lanes struct {
	MaxConcurrent        int  `json:"max_concurrent"`
	MaxPendingPerProject int  `json:"max_pending_per_project"`
	Coalesce             bool `json:"coalesce"`
}

// Compaction configures the optional post-turn cake-compact invocation.
type Compaction struct {
	Enabled          bool   `json:"enabled"`
	Binary           string `json:"binary"`
	ThresholdPercent int    `json:"threshold_percent"`
	KeepTokens       int    `json:"keep_tokens"`
}

func Load(path string) (Config, error) {
	c := Config{
		Lanes:     Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true},
		Routing:   Routing{Reply: true, Prefix: true},
		Telemetry: Telemetry{Footer: true},
		Telegram:  Telegram{Format: "html"},
	}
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
	if err = c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// Validate applies defaults in place and rejects configurations the bridge
// cannot run. Project paths are resolved to canonical directories, so callers
// that mutate a loaded Config should call Validate again before writing it.
func (c *Config) Validate() error {
	if c.Routing.Topics == "" {
		c.Routing.Topics = "off"
	}
	if c.Routing.Topics != "off" && c.Routing.Topics != "auto" {
		return errors.New("routing.topics must be off or auto")
	}
	if c.Telegram.Format == "" {
		c.Telegram.Format = "html"
	}
	if c.Telegram.Format != "html" && c.Telegram.Format != "plain" {
		return errors.New("telegram.format must be html or plain")
	}
	if c.OwnerID <= 0 {
		return errors.New("owner_id must be your positive numeric Telegram user ID")
	}
	if len(c.Projects) == 0 {
		return errors.New("configure at least one project")
	}
	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	aliases := make([]string, 0, len(c.Projects))
	for name := range c.Projects {
		aliases = append(aliases, name)
	}
	sort.Strings(aliases)
	resolvedPaths := make(map[string]string, len(aliases))
	for i, name := range aliases {
		if !valid.MatchString(name) {
			return fmt.Errorf("invalid project alias %q", name)
		}
		for _, other := range aliases[:i] {
			if strings.EqualFold(other, name) {
				return fmt.Errorf("project aliases %q and %q differ only by case", other, name)
			}
		}
		path := c.Projects[name]
		if !filepath.IsAbs(path) {
			return fmt.Errorf("project %s requires an absolute directory", name)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("project %s: %w", name, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("project %s is not a directory", name)
		}
		if other, ok := resolvedPaths[resolved]; ok {
			return fmt.Errorf("project aliases %q and %q resolve to the same directory %s", other, name, resolved)
		}
		resolvedPaths[resolved] = name
		c.Projects[name] = resolved
	}
	if _, ok := c.Projects[c.DefaultProject]; !ok {
		return errors.New("default_project must name a configured project")
	}
	if c.CakeBinary == "" {
		c.CakeBinary = "cake"
	}
	if c.StatePath == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		c.StatePath = filepath.Join(dir, "cake-bot", "state.json")
	}
	if !filepath.IsAbs(c.StatePath) {
		return errors.New("state_path must be absolute")
	}
	if c.Compaction.Binary == "" {
		c.Compaction.Binary = "cake-compact"
	}
	if c.Compaction.ThresholdPercent == 0 {
		c.Compaction.ThresholdPercent = 80
	}
	if c.Compaction.ThresholdPercent < 1 || c.Compaction.ThresholdPercent > 100 {
		return errors.New("compaction.threshold_percent must be between 1 and 100")
	}
	if c.Compaction.KeepTokens < 0 {
		return errors.New("compaction.keep_tokens must not be negative")
	}
	if c.Lanes.MaxConcurrent < 1 {
		return errors.New("lanes.max_concurrent must be at least 1")
	}
	if c.Lanes.MaxPendingPerProject < 1 {
		return errors.New("lanes.max_pending_per_project must be at least 1")
	}
	return nil
}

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

var projectAliasPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// ValidateProjectAlias rejects aliases that collide with command syntax or
// cannot be passed as a plain argument.
func ValidateProjectAlias(alias string) error {
	if !projectAliasPattern.MatchString(alias) {
		return fmt.Errorf("invalid project alias %q; use letters, digits, _ or -", alias)
	}
	if strings.EqualFold(alias, "all") {
		return fmt.Errorf("project alias %q is reserved; /stop all and /resume all use it", alias)
	}
	if strings.HasPrefix(alias, "-") {
		return fmt.Errorf("project alias %q must not start with -", alias)
	}
	return nil
}

type Config struct {
	OwnerID        int64             `json:"owner_id"`
	Projects       map[string]string `json:"projects"`
	DefaultProject string            `json:"default_project"`
	CakeBinary     string            `json:"cake_binary"`
	StatePath      string            `json:"state_path"`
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
	MaxResidentOwners    int  `json:"max_resident_owners"`
	Coalesce             bool `json:"coalesce"`
}

// Load reads and validates a configuration, discarding legacy-key warnings.
// Callers that present diagnostics should use LoadWithWarnings.
func Load(path string) (Config, error) {
	c, _, err := LoadWithWarnings(path)
	return c, err
}

// LoadWithWarnings reads and validates a configuration and returns warnings
// for ignored legacy keys. It accepts and ignores a top-level "compaction"
// object from releases that ran cake-compact.
func LoadWithWarnings(path string) (Config, []string, error) {
	c := Config{
		Lanes:     Lanes{MaxConcurrent: 1, MaxPendingPerProject: 20, Coalesce: true},
		Routing:   Routing{Reply: true, Prefix: true},
		Telemetry: Telemetry{Footer: true},
		Telegram:  Telegram{Format: "html"},
	}
	f, err := os.Open(path)
	if err != nil {
		return c, nil, err
	}
	defer f.Close()
	var legacy struct {
		Config
		Compaction json.RawMessage `json:"compaction"`
	}
	legacy.Config = c
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&legacy); err != nil {
		return c, nil, fmt.Errorf("configuration: %w", err)
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return c, nil, errors.New("configuration must contain exactly one JSON object")
	}
	c = legacy.Config
	var warnings []string
	if len(legacy.Compaction) > 0 {
		warnings = append(warnings, legacyCompactionWarning(path))
	}
	if err = c.Validate(); err != nil {
		return c, warnings, err
	}
	return c, warnings, nil
}

// WriteWarnings writes configuration warnings to w, one per line.
func WriteWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "cake-bot: warning: %s\n", warning)
	}
}

func legacyCompactionWarning(path string) string {
	return fmt.Sprintf("ignoring \"compaction\" settings in config %q; cake-bot no longer runs cake-compact. Configure native compaction in Cake's settings, and set [compaction] enabled = false there to disable it.", path)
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
	aliases := make([]string, 0, len(c.Projects))
	for name := range c.Projects {
		aliases = append(aliases, name)
	}
	sort.Strings(aliases)
	resolvedPaths := make(map[string]string, len(aliases))
	for i, name := range aliases {
		if err := ValidateProjectAlias(name); err != nil {
			return err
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
	if c.Lanes.MaxConcurrent < 1 {
		return errors.New("lanes.max_concurrent must be at least 1")
	}
	if c.Lanes.MaxPendingPerProject < 1 {
		return errors.New("lanes.max_pending_per_project must be at least 1")
	}
	if c.Lanes.MaxResidentOwners == 0 {
		c.Lanes.MaxResidentOwners = c.Lanes.MaxConcurrent
		if c.Lanes.MaxResidentOwners < 4 {
			c.Lanes.MaxResidentOwners = 4
		}
	}
	if c.Lanes.MaxResidentOwners < c.Lanes.MaxConcurrent {
		return errors.New("lanes.max_resident_owners must be at least lanes.max_concurrent")
	}
	return nil
}

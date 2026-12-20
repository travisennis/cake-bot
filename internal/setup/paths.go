// Package setup writes cake-bot's private configuration, installs its
// background service, and migrates an older cake-telegram installation.
package setup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Paths are the files cake-bot owns for one user. ConfigRoot is the platform
// configuration root (Application Support on macOS, XDG_CONFIG_HOME or
// ~/.config on Linux).
type Paths struct {
	Home        string
	ConfigRoot  string
	ConfigDir   string
	ConfigPath  string
	TokenPath   string
	StatePath   string
	LogPath     string
	LegacyDir   string
	Label       string
	LegacyLabel string
	Goos        string
}

// DefaultPaths resolves the standard locations without creating anything.
func DefaultPaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return Paths{}, err
	}
	dir := filepath.Join(root, "cake-bot")
	return Paths{
		Home:        home,
		ConfigRoot:  root,
		ConfigDir:   dir,
		ConfigPath:  filepath.Join(dir, "config.json"),
		TokenPath:   filepath.Join(dir, "bot-token"),
		StatePath:   filepath.Join(dir, "state.json"),
		LogPath:     filepath.Join(dir, "service.log"),
		LegacyDir:   filepath.Join(root, "cake-telegram"),
		Label:       "com.travisennis.cake-bot",
		LegacyLabel: "com.travisennis.cake-telegram",
		Goos:        runtime.GOOS,
	}, nil
}

// ForConfig returns a copy of p with the configuration and its companion
// files placed beside configPath. Installation labels, the home directory,
// the platform config root, and legacy locations are retained.
func (p Paths) ForConfig(configPath string) (Paths, error) {
	if strings.TrimSpace(configPath) == "" {
		return Paths{}, errors.New("configuration path is empty")
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return Paths{}, err
	}
	dir := filepath.Dir(abs)
	p.ConfigDir = dir
	p.ConfigPath = abs
	p.TokenPath = filepath.Join(dir, "bot-token")
	p.StatePath = filepath.Join(dir, "state.json")
	p.LogPath = filepath.Join(dir, "service.log")
	return p, nil
}

// UsesDefaultConfigLocation reports whether p points at the standard
// configuration file under ConfigRoot.
func (p Paths) UsesDefaultConfigLocation() bool {
	defaultDir := filepath.Join(p.ConfigRoot, "cake-bot")
	return filepath.Clean(p.ConfigDir) == filepath.Clean(defaultDir) &&
		filepath.Clean(p.ConfigPath) == filepath.Join(filepath.Clean(defaultDir), "config.json")
}

// EnvPath is the private service environment file next to the configuration.
func (p Paths) EnvPath() string {
	return filepath.Join(filepath.Dir(p.ConfigPath), "env")
}

// LaunchAgentDir is the per-user launchd agent directory.
func (p Paths) LaunchAgentDir() string {
	return filepath.Join(p.Home, "Library", "LaunchAgents")
}

// LaunchAgentPath is the generated LaunchAgent plist.
func (p Paths) LaunchAgentPath() string {
	return filepath.Join(p.LaunchAgentDir(), p.Label+".plist")
}

// LegacyLaunchAgentPath is the plist left by cake-telegram.
func (p Paths) LegacyLaunchAgentPath() string {
	return filepath.Join(p.LaunchAgentDir(), p.LegacyLabel+".plist")
}

// SystemdUserDir is where the generated user unit lives on Linux.
func (p Paths) SystemdUserDir() string {
	return filepath.Join(p.ConfigRoot, "systemd", "user")
}

// SystemdUnitPath is the generated systemd user unit.
func (p Paths) SystemdUnitPath() string {
	return filepath.Join(p.SystemdUserDir(), "cake-bot.service")
}

// LegacySystemdUnitPath is the unit a renamed installation may have used.
func (p Paths) LegacySystemdUnitPath() string {
	return filepath.Join(p.SystemdUserDir(), "cake-telegram.service")
}

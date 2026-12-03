package setup

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/travisennis/cake-bot/internal/envfile"
)

// MigrateOptions controls migration from the previous cake-telegram name.
type MigrateOptions struct {
	Paths    Paths
	Commands Commands
	Out      io.Writer
	DryRun   bool
}

// Migrate stops the old service, moves the private data directory, rewrites a
// legacy state_path, and removes the old service file. It reports whether a
// legacy installation was found.
func Migrate(opts MigrateOptions) (bool, error) {
	if opts.Commands == nil {
		opts.Commands = ExecCommands{}
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	info, err := os.Stat(opts.Paths.LegacyDir)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "No cake-telegram data directory at %s\n", opts.Paths.LegacyDir)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("legacy path is not a directory: %s", opts.Paths.LegacyDir)
	}
	if newInfo, err := os.Stat(opts.Paths.ConfigDir); err == nil {
		if !newInfo.IsDir() {
			return false, fmt.Errorf("destination is not a directory: %s", opts.Paths.ConfigDir)
		}
		empty, err := dirIsEmpty(opts.Paths.ConfigDir)
		if err != nil {
			return false, err
		}
		if !empty {
			return false, fmt.Errorf("destination %s already exists and is not empty; refusing to overwrite it", opts.Paths.ConfigDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	if opts.DryRun {
		fmt.Fprintf(out, "Would stop the cake-telegram service and move %s to %s\n", opts.Paths.LegacyDir, opts.Paths.ConfigDir)
		fmt.Fprintf(out, "Would rewrite a legacy state_path and remove the old service file\n")
		if legacyEnv := legacyLaunchAgentEnv(opts.Paths, out); len(legacyEnv) > 0 {
			fmt.Fprintf(out, "Would preserve %d service environment variable(s) in %s\n", len(legacyEnv), opts.Paths.EnvPath())
		}
		return true, nil
	}

	legacyEnv := legacyLaunchAgentEnv(opts.Paths, out)
	stopLegacyService(opts.Paths, opts.Commands, out)
	if err := os.Remove(opts.Paths.ConfigDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := moveDir(opts.Paths.LegacyDir, opts.Paths.ConfigDir); err != nil {
		return false, err
	}
	if err := os.Chmod(opts.Paths.ConfigDir, 0700); err != nil {
		return false, err
	}
	for _, name := range []string{"config.json", "bot-token", "state.json"} {
		path := filepath.Join(opts.Paths.ConfigDir, name)
		if _, err := os.Lstat(path); err == nil {
			if err := os.Chmod(path, 0600); err != nil {
				return false, err
			}
		}
	}
	if err := rewriteLegacyStatePath(filepath.Join(opts.Paths.ConfigDir, "config.json"), opts.Paths.LegacyDir, opts.Paths.ConfigDir); err != nil {
		return false, err
	}
	if len(legacyEnv) > 0 {
		if err := writeLegacyEnvironment(opts.Paths.EnvPath(), legacyEnv); err != nil {
			fmt.Fprintf(out, "Could not preserve old service environment: %v\n", err)
		} else {
			fmt.Fprintf(out, "Preserved %d service environment variable(s) in %s\n", len(legacyEnv), opts.Paths.EnvPath())
		}
	}
	fmt.Fprintf(out, "Migrated %s to %s\n", opts.Paths.LegacyDir, opts.Paths.ConfigDir)
	return true, nil
}

// RemoveLegacyBinaries removes the old executable from the standard
// user-install locations. It leaves anything it cannot prove it owns.
func RemoveLegacyBinaries(paths Paths, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	candidates := []string{
		filepath.Join(paths.Home, "bin", "cake-telegram"),
		filepath.Join(paths.Home, ".local", "bin", "cake-telegram"),
		filepath.Join(paths.Home, "go", "bin", "cake-telegram"),
	}
	for _, path := range candidates {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("old binary path is a directory: %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed old binary %s\n", path)
	}
	return nil
}

func stopLegacyService(paths Paths, commands Commands, out io.Writer) {
	switch paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_, _ = commands.Run("launchctl", "bootout", domain+"/"+paths.LegacyLabel)
		if _, err := os.Stat(paths.LegacyLaunchAgentPath()); err == nil {
			if err := removeIfExists(paths.LegacyLaunchAgentPath()); err != nil {
				fmt.Fprintf(out, "Could not remove old LaunchAgent: %v\n", err)
			} else {
				fmt.Fprintf(out, "Removed old LaunchAgent %s\n", paths.LegacyLaunchAgentPath())
			}
		}
	case "linux":
		if _, err := os.Stat(paths.LegacySystemdUnitPath()); err == nil {
			_, _ = commands.Run("systemctl", "--user", "disable", "--now", "cake-telegram.service")
			if err := removeIfExists(paths.LegacySystemdUnitPath()); err != nil {
				fmt.Fprintf(out, "Could not remove old systemd unit: %v\n", err)
			} else {
				fmt.Fprintf(out, "Removed old systemd unit %s\n", paths.LegacySystemdUnitPath())
			}
			_, _ = commands.Run("systemctl", "--user", "daemon-reload")
		}
	}
}

func moveDir(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return fmt.Errorf("move data directory: %w", err)
	}
	if err := copyTree(src, dst); err != nil {
		return errors.Join(fmt.Errorf("copy data directory"), err)
	}
	if err := os.RemoveAll(src); err != nil {
		return fmt.Errorf("remove old data directory after copy: %w", err)
	}
	return nil
}

func rewriteLegacyStatePath(configPath, legacyDir, newDir string) error {
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("read moved configuration: %w", err)
	}
	raw, ok := fields["state_path"]
	if !ok {
		return nil
	}
	var statePath string
	if err := json.Unmarshal(raw, &statePath); err != nil || statePath == "" {
		return nil
	}
	if !underDir(statePath, legacyDir) {
		return nil
	}
	rel, err := filepath.Rel(legacyDir, statePath)
	if err != nil {
		return err
	}
	fields["state_path"], err = json.Marshal(filepath.Join(newDir, rel))
	if err != nil {
		return err
	}
	updated, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	updated = append(updated, '\n')
	return writeFileAtomic(configPath, updated, 0600)
}

func underDir(path, dir string) bool {
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

var legacyEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func legacyLaunchAgentEnv(paths Paths, out io.Writer) []string {
	if paths.Goos != "darwin" {
		return nil
	}
	entries, err := readLegacyLaunchAgentEnv(paths.LegacyLaunchAgentPath())
	if err != nil {
		fmt.Fprintf(out, "Could not read old LaunchAgent environment: %v\n", err)
		return nil
	}
	entries = envfile.Remove(entries, "PATH", "TELEGRAM_BOT_TOKEN", "CAKE_INTERACTION_CHANNEL")
	kept := entries[:0]
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !legacyEnvKey.MatchString(key) || strings.ContainsAny(value, "\x00\r\n") {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

func readLegacyLaunchAgentEnv(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "key" {
			continue
		}
		var key string
		if err := dec.DecodeElement(&key, &start); err != nil {
			return nil, err
		}
		if key != "EnvironmentVariables" {
			continue
		}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local != "dict" {
					return nil, fmt.Errorf("EnvironmentVariables is not a dictionary")
				}
				return decodeLegacyEnvironmentDict(dec)
			case xml.EndElement:
				return nil, fmt.Errorf("EnvironmentVariables has no dictionary")
			}
		}
	}
}

func decodeLegacyEnvironmentDict(dec *xml.Decoder) ([]string, error) {
	var entries []string
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return entries, nil
			}
		case xml.StartElement:
			if t.Name.Local != "key" {
				return nil, fmt.Errorf("unexpected %s in EnvironmentVariables", t.Name.Local)
			}
			var key string
			if err := dec.DecodeElement(&key, &t); err != nil {
				return nil, err
			}
			value, err := decodeLegacyEnvironmentValue(dec)
			if err != nil {
				return nil, fmt.Errorf("environment variable %s: %w", key, err)
			}
			entries = append(entries, key+"="+value)
		}
	}
}

func decodeLegacyEnvironmentValue(dec *xml.Decoder) (string, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "string" {
				return "", fmt.Errorf("value is not a string")
			}
			var value string
			if err := dec.DecodeElement(&value, &t); err != nil {
				return "", err
			}
			return value, nil
		case xml.EndElement:
			return "", fmt.Errorf("no value")
		}
	}
}

func writeLegacyEnvironment(path string, entries []string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists; not overwriting", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var b strings.Builder
	b.WriteString("# Imported from the cake-telegram service environment\n")
	b.WriteString("# Loaded into cake and cake-compact. Keep this file at mode 0600.\n")
	for _, entry := range entries {
		b.WriteString(entry)
		b.WriteByte('\n')
	}
	return writeFileAtomic(path, []byte(b.String()), 0600)
}

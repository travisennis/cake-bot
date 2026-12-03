package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		return true, nil
	}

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

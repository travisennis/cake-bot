package setup

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/envfile"
)

// Service installs and controls the per-user background service. It delegates
// to launchd on macOS and systemd --user on Linux.
type Service struct {
	Paths    Paths
	Commands Commands
	Out      io.Writer
	PATH     string
	UID      int
}

// Install validates the installed files, writes the platform service file,
// and starts the service.
func (s Service) Install(binary, configPath, tokenPath string) error {
	if !filepath.IsAbs(binary) {
		return fmt.Errorf("service binary must be absolute: %s", binary)
	}
	info, err := os.Stat(binary)
	if err != nil {
		return fmt.Errorf("service binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("service binary is not a regular file: %s", binary)
	}
	if _, warnings, err := config.LoadWithWarnings(configPath); err != nil {
		return fmt.Errorf("configuration is not ready: %w; run cake-bot setup first", err)
	} else {
		config.WriteWarnings(s.out(), warnings)
	}
	if err := checkTokenFile(tokenPath); err != nil {
		return fmt.Errorf("bot token is not ready: %w; run cake-bot setup first", err)
	}
	if err := ensureEnvFile(s.Paths.EnvPath(), s.out()); err != nil {
		return fmt.Errorf("environment file: %w", err)
	}
	if _, _, err := envfile.Load(s.Paths.EnvPath()); err != nil {
		return fmt.Errorf("environment file is not ready: %w", err)
	}
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		return s.installLaunchd(binary, configPath, tokenPath)
	case "linux":
		return s.installSystemd(binary, configPath, tokenPath)
	default:
		return fmt.Errorf("background service is not supported on %s; run cake-bot in the foreground", s.Paths.Goos)
	}
}

func (s Service) installLaunchd(binary, configPath, tokenPath string) error {
	if err := os.MkdirAll(s.Paths.LaunchAgentDir(), 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Paths.LogPath), 0700); err != nil {
		return err
	}
	plist := renderLaunchAgent(s.Paths, binary, configPath, tokenPath, s.pathEnv())
	if err := writeFileAtomic(s.Paths.LaunchAgentPath(), plist, 0644); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", s.UID)
	// bootout fails when the job is not loaded; that is the normal first install.
	_, _ = s.Commands.Run("launchctl", "bootout", domain+"/"+s.Paths.Label)
	if out, err := s.Commands.Run("launchctl", "bootstrap", domain, s.Paths.LaunchAgentPath()); err != nil {
		if len(out) > 0 {
			return fmt.Errorf("start launchd service: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("start launchd service: %w", err)
	}
	if _, err := s.Status(); err != nil {
		return fmt.Errorf("launchd service did not stay loaded: %w; see %s", err, s.Paths.LogPath)
	}
	fmt.Fprintf(s.out(), "Installed launchd service %s\n", s.Paths.Label)
	return nil
}

func (s Service) installSystemd(binary, configPath, tokenPath string) error {
	if err := os.MkdirAll(s.Paths.SystemdUserDir(), 0755); err != nil {
		return err
	}
	unit := renderSystemdUnit(s.Paths, binary, configPath, tokenPath, s.pathEnv())
	if err := writeFileAtomic(s.Paths.SystemdUnitPath(), unit, 0644); err != nil {
		return err
	}
	if out, err := s.Commands.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return commandFailure("reload systemd", out, err)
	}
	if out, err := s.Commands.Run("systemctl", "--user", "enable", "--now", "cake-bot.service"); err != nil {
		return commandFailure("start systemd service", out, err)
	}
	if _, err := s.Status(); err != nil {
		return fmt.Errorf("systemd service did not stay active: %w; check journalctl --user -u cake-bot", err)
	}
	fmt.Fprintf(s.out(), "Installed systemd user unit cake-bot.service\n")
	return nil
}

// Uninstall stops and removes the generated service file. It does not touch
// configuration, tokens, state, or logs.
func (s Service) Uninstall() error {
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", s.UID)
		_, _ = s.Commands.Run("launchctl", "bootout", domain+"/"+s.Paths.Label)
		if err := removeIfExists(s.Paths.LaunchAgentPath()); err != nil {
			return err
		}
		fmt.Fprintf(s.out(), "Removed launchd service %s\n", s.Paths.Label)
	case "linux":
		_, _ = s.Commands.Run("systemctl", "--user", "disable", "--now", "cake-bot.service")
		if err := removeIfExists(s.Paths.SystemdUnitPath()); err != nil {
			return err
		}
		_, _ = s.Commands.Run("systemctl", "--user", "daemon-reload")
		fmt.Fprintf(s.out(), "Removed systemd user unit cake-bot.service\n")
	default:
		return fmt.Errorf("background service is not supported on %s", s.Paths.Goos)
	}
	return nil
}

// Installed reports whether the generated service file exists. It does not ask
// the platform service manager whether the job is currently loaded.
func (s Service) Installed() bool {
	path := ""
	switch s.Paths.Goos {
	case "darwin":
		path = s.Paths.LaunchAgentPath()
	case "linux":
		path = s.Paths.SystemdUnitPath()
	default:
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Stop unloads the installed service without removing its service file.
func (s Service) Stop() error {
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", s.UID)
		out, err := s.Commands.Run("launchctl", "bootout", domain+"/"+s.Paths.Label)
		if err != nil {
			if _, probeErr := s.Commands.Run("launchctl", "print", domain+"/"+s.Paths.Label); probeErr != nil {
				fmt.Fprintf(s.out(), "Service %s is already stopped\n", s.Paths.Label)
				return nil
			}
			return commandFailure("stop launchd service", out, err)
		}
		fmt.Fprintf(s.out(), "Stopped launchd service %s\n", s.Paths.Label)
	case "linux":
		out, err := s.Commands.Run("systemctl", "--user", "stop", "cake-bot.service")
		if err != nil {
			return commandFailure("stop systemd service", out, err)
		}
		fmt.Fprintln(s.out(), "Stopped systemd user unit cake-bot.service")
	default:
		return fmt.Errorf("background service is not supported on %s", s.Paths.Goos)
	}
	return nil
}

// Start loads the installed service and starts it.
func (s Service) Start() error {
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", s.UID)
		_, _ = s.Commands.Run("launchctl", "bootout", domain+"/"+s.Paths.Label)
		out, err := s.Commands.Run("launchctl", "bootstrap", domain, s.Paths.LaunchAgentPath())
		if err != nil {
			return commandFailure("start launchd service", out, err)
		}
		fmt.Fprintf(s.out(), "Started launchd service %s\n", s.Paths.Label)
	case "linux":
		out, err := s.Commands.Run("systemctl", "--user", "start", "cake-bot.service")
		if err != nil {
			return commandFailure("start systemd service", out, err)
		}
		fmt.Fprintln(s.out(), "Started systemd user unit cake-bot.service")
	default:
		return fmt.Errorf("background service is not supported on %s", s.Paths.Goos)
	}
	return nil
}

// Restart asks the platform service manager to restart the installed service.
func (s Service) Restart() error {
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", s.UID)
		out, err := s.Commands.Run("launchctl", "kickstart", "-k", domain+"/"+s.Paths.Label)
		if err != nil {
			return commandFailure("restart launchd service", out, err)
		}
		fmt.Fprintf(s.out(), "Restarted launchd service %s\n", s.Paths.Label)
	case "linux":
		out, err := s.Commands.Run("systemctl", "--user", "restart", "cake-bot.service")
		if err != nil {
			return commandFailure("restart systemd service", out, err)
		}
		fmt.Fprintf(s.out(), "Restarted systemd user unit cake-bot.service\n")
	default:
		return fmt.Errorf("background service is not supported on %s", s.Paths.Goos)
	}
	return nil
}

// Status returns the platform service manager's status output.
func (s Service) Status() ([]byte, error) {
	if s.Commands == nil {
		s.Commands = ExecCommands{}
	}
	switch s.Paths.Goos {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", s.UID)
		return s.Commands.Run("launchctl", "print", domain+"/"+s.Paths.Label)
	case "linux":
		return s.Commands.Run("systemctl", "--user", "status", "--no-pager", "cake-bot.service")
	default:
		return nil, fmt.Errorf("background service is not supported on %s", s.Paths.Goos)
	}
}

func (s Service) pathEnv() string {
	if strings.TrimSpace(s.PATH) != "" {
		return s.PATH
	}
	return "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
}

func (s Service) out() io.Writer {
	if s.Out == nil {
		return io.Discard
	}
	return s.Out
}

func checkTokenFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must have mode 0600 or stricter", path)
	}
	if info.Size() == 0 || info.Size() > 4096 {
		return fmt.Errorf("%s is empty or too large", path)
	}
	return nil
}

func commandFailure(action string, out []byte, err error) error {
	if detail := strings.TrimSpace(string(out)); detail != "" {
		return fmt.Errorf("%s: %w: %s", action, err, detail)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func renderLaunchAgent(p Paths, binary, configPath, tokenPath, pathEnv string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key><string>%s</string>\n", xmlEscape(p.Label))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	// Run through caffeinate so launchd keeps the host from idle-sleeping
	// while the bridge is loaded. The -s assertion only applies on AC power;
	// battery power and an explicit sleep still stop Telegram polling.
	for _, arg := range []string{"/usr/bin/caffeinate", "-s", binary, "-config", configPath, "-token-file", tokenPath} {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(arg))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	fmt.Fprintf(&b, "    <key>PATH</key><string>%s</string>\n", xmlEscape(pathEnv))
	b.WriteString("  </dict>\n")
	b.WriteString("  <key>RunAtLoad</key><true/>\n")
	b.WriteString("  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n")
	b.WriteString("  <key>ThrottleInterval</key><integer>10</integer>\n")
	b.WriteString("  <key>ExitTimeOut</key><integer>15</integer>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key><string>%s</string>\n", xmlEscape(p.LogPath))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key><string>%s</string>\n", xmlEscape(p.LogPath))
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func renderSystemdUnit(p Paths, binary, configPath, tokenPath, pathEnv string) []byte {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=cake-bot Telegram bridge for cake\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	fmt.Fprintf(&b, "ExecStart=%s -config %s -token-file %s\n",
		systemdQuote(binary), systemdQuote(configPath), systemdQuote(tokenPath))
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", systemdQuote(p.Home))
	fmt.Fprintf(&b, "Environment=\"PATH=%s\"\n", systemdEnvValue(pathEnv))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=10\n")
	b.WriteString("SyslogIdentifier=cake-bot\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return []byte(b.String())
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func systemdQuote(s string) string {
	return `"` + systemdEnvValue(s) + `"`
}

func systemdEnvValue(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

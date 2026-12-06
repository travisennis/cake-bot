package logs

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/setup"
)

type fakeRunner struct {
	calls int
	name  string
	args  []string
	err   error
}

func (f *fakeRunner) Run(_ context.Context, stdout, _ io.Writer, name string, args ...string) error {
	f.calls++
	f.name = name
	f.args = append([]string(nil), args...)
	if f.err != nil {
		return f.err
	}
	_, _ = io.WriteString(stdout, "log line\n")
	return nil
}

func testPaths(t *testing.T, goos string) setup.Paths {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configRoot := filepath.Join(home, "config-root")
	dir := filepath.Join(configRoot, "cake-bot")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	return setup.Paths{
		Home:        home,
		ConfigRoot:  configRoot,
		ConfigDir:   dir,
		ConfigPath:  filepath.Join(dir, "config.json"),
		TokenPath:   filepath.Join(dir, "bot-token"),
		StatePath:   filepath.Join(dir, "state.json"),
		LogPath:     filepath.Join(dir, "service.log"),
		Label:       "com.travisennis.cake-bot",
		LegacyLabel: "com.travisennis.cake-telegram",
		Goos:        goos,
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRunDarwinTailsLaunchdLog(t *testing.T) {
	paths := testPaths(t, "darwin")
	touch(t, paths.LaunchAgentPath())
	touch(t, paths.LogPath)
	runner := &fakeRunner{}
	var out bytes.Buffer
	if err := Run(context.Background(), Options{Paths: paths, Stdout: &out, Lines: 100}, runner); err != nil {
		t.Fatal(err)
	}
	if runner.name != "tail" {
		t.Fatalf("command = %q, want tail", runner.name)
	}
	if want := []string{"-n", "100", paths.LogPath}; !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %q, want %q", runner.args, want)
	}
	if out.String() != "log line\n" {
		t.Fatalf("output = %q", out.String())
	}
}

func TestRunDarwinFollowsAndUsesRequestedLineCount(t *testing.T) {
	paths := testPaths(t, "darwin")
	touch(t, paths.LaunchAgentPath())
	touch(t, paths.LogPath)
	runner := &fakeRunner{}
	if err := Run(context.Background(), Options{Paths: paths, Lines: 42, Follow: true}, runner); err != nil {
		t.Fatal(err)
	}
	if want := []string{"-n", "42", "-f", paths.LogPath}; !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %q, want %q", runner.args, want)
	}
}

func TestRunDarwinRequiresInstalledService(t *testing.T) {
	paths := testPaths(t, "darwin")
	runner := &fakeRunner{}
	err := Run(context.Background(), Options{Paths: paths, Lines: 100}, runner)
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("error = %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("ran %d command(s), want none", runner.calls)
	}
}

func TestRunDarwinRequiresExistingLog(t *testing.T) {
	paths := testPaths(t, "darwin")
	touch(t, paths.LaunchAgentPath())
	runner := &fakeRunner{}
	err := Run(context.Background(), Options{Paths: paths, Lines: 100}, runner)
	if err == nil || !strings.Contains(err.Error(), "does not exist yet") {
		t.Fatalf("error = %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("ran %d command(s), want none", runner.calls)
	}
}

func TestRunLinuxUsesJournal(t *testing.T) {
	paths := testPaths(t, "linux")
	touch(t, paths.SystemdUnitPath())
	runner := &fakeRunner{}
	if err := Run(context.Background(), Options{Paths: paths, Lines: 25, Follow: true}, runner); err != nil {
		t.Fatal(err)
	}
	if runner.name != "journalctl" {
		t.Fatalf("command = %q, want journalctl", runner.name)
	}
	want := []string{"--user", "-u", "cake-bot.service", "-n", "25", "--no-pager", "--follow"}
	if !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("args = %q, want %q", runner.args, want)
	}
}

func TestRunLinuxPrefersConfiguredLogFile(t *testing.T) {
	paths := testPaths(t, "linux")
	touch(t, paths.SystemdUnitPath())
	touch(t, paths.LogPath)
	runner := &fakeRunner{}
	if err := Run(context.Background(), Options{Paths: paths, Lines: 10}, runner); err != nil {
		t.Fatal(err)
	}
	if want := []string{"-n", "10", paths.LogPath}; runner.name != "tail" || !reflect.DeepEqual(runner.args, want) {
		t.Fatalf("command = %s %q, want tail %q", runner.name, runner.args, want)
	}
}

func TestRunLinuxRequiresInstalledService(t *testing.T) {
	paths := testPaths(t, "linux")
	runner := &fakeRunner{}
	err := Run(context.Background(), Options{Paths: paths, Lines: 100}, runner)
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("error = %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("ran %d command(s), want none", runner.calls)
	}
}

func TestRunTreatsInterruptAsCleanExit(t *testing.T) {
	paths := testPaths(t, "darwin")
	touch(t, paths.LaunchAgentPath())
	touch(t, paths.LogPath)
	for name, setup := range map[string]struct {
		ctx context.Context
		err error
	}{
		"canceled context": {ctx: canceledContext(), err: context.Canceled},
		"signed command":   {ctx: context.Background(), err: ErrInterrupted},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Run(setup.ctx, Options{Paths: paths, Lines: 5}, &fakeRunner{err: setup.err}); err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestRunRejectsNegativeLines(t *testing.T) {
	paths := testPaths(t, "darwin")
	runner := &fakeRunner{}
	err := Run(context.Background(), Options{Paths: paths, Lines: -1}, runner)
	if err == nil || !strings.Contains(err.Error(), "-n") {
		t.Fatalf("error = %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("ran %d command(s), want none", runner.calls)
	}
}

func TestRunRejectsUnsupportedPlatform(t *testing.T) {
	paths := testPaths(t, "windows")
	err := Run(context.Background(), Options{Paths: paths, Lines: 100}, &fakeRunner{})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("error = %v", err)
	}
}

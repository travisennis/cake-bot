package envfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadParsesPrivateFile(t *testing.T) {
	path := writeFile(t, `# service environment
export OPENCODE_ZEN_API_TOKEN=secret-value
CAKE_DATA_DIR="/tmp/cake data"
LITERAL=$HOME
EMPTY=
`, 0600)
	got, exists, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("expected the file to exist")
	}
	want := []string{
		"OPENCODE_ZEN_API_TOKEN=secret-value",
		"CAKE_DATA_DIR=/tmp/cake data",
		"LITERAL=$HOME",
		"EMPTY=",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %#v, want %#v", got, want)
	}
}

func TestLoadMissingFileIsOptional(t *testing.T) {
	got, exists, err := Load(filepath.Join(t.TempDir(), "missing"))
	if err != nil || exists || got != nil {
		t.Fatalf("got %#v, %t, %v", got, exists, err)
	}
}

func TestLoadRejectsLooseMode(t *testing.T) {
	path := writeFile(t, "SECRET=value\n", 0644)
	_, _, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadRejectsNonRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	_, _, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real-env")
	if err := os.WriteFile(target, []byte("SECRET=value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "env")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, _, err := Load(link)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error = %v", err)
	}
}

func TestParseRejectsMalformedEntriesWithoutEchoingValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"no equals", "SECRET\n", "expected KEY=VALUE"},
		{"invalid key", "1SECRET=value\n", "invalid variable name"},
		{"duplicate", "SECRET=one\nSECRET=two\n", "duplicate variable SECRET"},
		{"nul", "SECRET=one\x00two\n", "NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.data)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "one") || strings.Contains(err.Error(), "two") {
				t.Fatalf("error leaked a value: %v", err)
			}
		})
	}
}

func TestParseRejectsOversizedLine(t *testing.T) {
	_, err := Parse("SECRET=" + strings.Repeat("x", maxLineSize) + "\n")
	if err == nil || !strings.Contains(err.Error(), "longer") {
		t.Fatalf("error = %v", err)
	}
}

func TestMergeReplacesInPlaceAndAppends(t *testing.T) {
	base := []string{"PATH=/usr/bin", "OPENCODE_ZEN_API_TOKEN=old", "HOME=/home/test"}
	overlay := []string{"OPENCODE_ZEN_API_TOKEN=new", "CAKE_DATA_DIR=/tmp/cake"}
	got := Merge(base, overlay)
	want := []string{"PATH=/usr/bin", "OPENCODE_ZEN_API_TOKEN=new", "HOME=/home/test", "CAKE_DATA_DIR=/tmp/cake"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Merge() = %#v, want %#v", got, want)
	}
	if base[1] != "OPENCODE_ZEN_API_TOKEN=old" {
		t.Fatal("Merge mutated its input")
	}
}

func TestRemove(t *testing.T) {
	env := []string{"PATH=/usr/bin", "TELEGRAM_BOT_TOKEN=secret", "CAKE_INTERACTION_CHANNEL=telegram"}
	got := Remove(env, "TELEGRAM_BOT_TOKEN", "CAKE_INTERACTION_CHANNEL")
	want := []string{"PATH=/usr/bin"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Remove() = %#v, want %#v", got, want)
	}
}

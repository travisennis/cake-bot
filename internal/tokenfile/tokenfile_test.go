package tokenfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeToken(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot-token")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadTrimsAndReturnsInfo(t *testing.T) {
	path := writeToken(t, "  123:secret\n", 0600)
	token, info, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if token != "123:secret" {
		t.Fatalf("token = %q", token)
	}
	if info.Mode.Perm() != 0600 || info.Size != int64(len("  123:secret\n")) {
		t.Fatalf("info = %+v", info)
	}
}

func TestReadMissingReturnsNotExist(t *testing.T) {
	_, _, err := Read(filepath.Join(t.TempDir(), "missing"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want os.ErrNotExist", err)
	}
}

func TestReadRejectsUnsafeFiles(t *testing.T) {
	t.Run("loose mode", func(t *testing.T) {
		path := writeToken(t, "123:secret", 0644)
		_, _, err := Read(path)
		if err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bot-token")
		if err := os.Mkdir(path, 0600); err != nil {
			t.Fatal(err)
		}
		_, _, err := Read(path)
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		target := writeToken(t, "123:secret", 0600)
		link := filepath.Join(t.TempDir(), "bot-token-link")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, _, err := Read(link)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		path := writeToken(t, " \n\t", 0600)
		_, _, err := Read(path)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("too large", func(t *testing.T) {
		secret := strings.Repeat("x", MaxSize+1)
		path := writeToken(t, secret, 0600)
		_, _, err := Read(path)
		if err == nil || !strings.Contains(err.Error(), "4096") {
			t.Fatalf("error = %v", err)
		}
		if strings.Contains(err.Error(), "xxxx") {
			t.Fatal("error leaked the token")
		}
	})
}

func TestNormalize(t *testing.T) {
	token, err := Normalize(" 123:secret\n")
	if err != nil || token != "123:secret" {
		t.Fatalf("Normalize() = %q, %v", token, err)
	}
	if _, err := Normalize(" \n"); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty error = %v", err)
	}
	if _, err := Normalize(strings.Repeat("x", MaxSize+1)); err == nil || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("large error = %v", err)
	}
}

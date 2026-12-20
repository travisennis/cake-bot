// Package tokenfile reads the private Telegram bot token file used by setup,
// the bridge, and doctor. It rejects symlinks, non-regular files, loose modes,
// empty tokens, and oversized tokens.
package tokenfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// MaxSize is the largest accepted token file or environment value.
const MaxSize = 4096

// Info describes the validated token file's permissions and size.
type Info struct {
	Mode os.FileMode
	Size int64
}

// Read validates and returns the trimmed token stored at path.
func Read(path string) (string, Info, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", Info{}, fmt.Errorf("%s is a symlink; the token file must be a regular file", path)
		}
		return "", Info{}, err
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return "", Info{}, err
	}
	info := Info{Mode: stat.Mode(), Size: stat.Size()}
	if !stat.Mode().IsRegular() {
		return "", info, fmt.Errorf("%s is not a regular file", path)
	}
	if stat.Mode().Perm()&0077 != 0 {
		return "", info, fmt.Errorf("%s has mode %04o; the token file must be 0600 or stricter", path, stat.Mode().Perm())
	}
	if stat.Size() == 0 || stat.Size() > MaxSize {
		return "", info, fmt.Errorf("%s is empty or larger than %d bytes", path, MaxSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return "", info, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > MaxSize {
		return "", info, fmt.Errorf("%s is larger than %d bytes", path, MaxSize)
	}
	token, err := Normalize(string(data))
	if err != nil {
		return "", info, fmt.Errorf("%s: %w", path, err)
	}
	return token, info, nil
}

// Validate checks path without returning the token.
func Validate(path string) error {
	_, _, err := Read(path)
	return err
}

// Normalize trims a token from a file, environment variable, or prompt and
// enforces the shared size and non-empty rules.
func Normalize(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", errors.New("bot token is empty")
	}
	if len(token) > MaxSize {
		return "", fmt.Errorf("bot token is larger than %d bytes", MaxSize)
	}
	return token, nil
}

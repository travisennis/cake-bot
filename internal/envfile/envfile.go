// Package envfile loads the private KEY=VALUE file that cake-bot passes to
// cake. It deliberately does not mutate the bridge's own
// environment or read the bot token.
package envfile

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
)

const (
	maxFileSize = 64 << 10
	maxLineSize = 16 << 10
)

var keyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Load reads a private environment file. A missing file is not an error: it
// returns exists=false so old installations remain valid. A file that exists
// must be a regular file, not a symlink, with no group or other permissions.
func Load(path string) (entries []string, exists bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, fmt.Errorf("%s is a symlink; the environment file must be a regular file", path)
		}
		return nil, false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, false, fmt.Errorf("%s must have mode 0600 or stricter", path)
	}
	if info.Size() > maxFileSize {
		return nil, false, fmt.Errorf("%s is larger than %d bytes", path, maxFileSize)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxFileSize {
		return nil, false, fmt.Errorf("%s is larger than %d bytes", path, maxFileSize)
	}
	entries, err = Parse(string(data))
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	return entries, true, nil
}

// Parse decodes simple dotenv-style entries. Blank lines and lines beginning
// with # are ignored; an optional leading "export " is accepted. Values may be
// wrapped in matching single or double quotes. Inline comments and variable
// expansion are not supported, so a value containing # or $ is kept literally.
func Parse(data string) ([]string, error) {
	var entries []string
	seen := make(map[string]int)
	scanner := bufio.NewScanner(strings.NewReader(data))
	scanner.Buffer(make([]byte, 1024), maxLineSize)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		key := strings.TrimSpace(line[:eq])
		value := strings.TrimSpace(line[eq+1:])
		if !keyPattern.MatchString(key) {
			return nil, fmt.Errorf("line %d: invalid variable name", lineNo)
		}
		if len(value) >= 2 {
			first, last := value[0], value[len(value)-1]
			if (first == '\'' && last == '\'') || (first == '"' && last == '"') {
				value = value[1 : len(value)-1]
			}
		}
		if strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("line %d: value contains a NUL byte", lineNo)
		}
		if previous, ok := seen[key]; ok {
			return nil, fmt.Errorf("line %d: duplicate variable %s (first defined on line %d)", lineNo, key, previous)
		}
		seen[key] = lineNo
		entries = append(entries, key+"="+value)
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("line %d is longer than %d bytes", lineNo+1, maxLineSize)
		}
		return nil, err
	}
	return entries, nil
}

// Merge applies overlay entries to base, replacing an existing key in place and
// appending new keys. The returned slice does not alias base.
func Merge(base, overlay []string) []string {
	out := append([]string(nil), base...)
	index := make(map[string]int, len(out))
	for i, entry := range out {
		if key := entryKey(entry); key != "" {
			index[key] = i
		}
	}
	for _, entry := range overlay {
		key := entryKey(entry)
		if key == "" {
			continue
		}
		if i, ok := index[key]; ok {
			out[i] = entry
			continue
		}
		index[key] = len(out)
		out = append(out, entry)
	}
	return out
}

// Remove returns a copy of env without the named variables.
func Remove(env []string, names ...string) []string {
	drop := make(map[string]bool, len(names))
	for _, name := range names {
		drop[name] = true
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !drop[entryKey(entry)] {
			out = append(out, entry)
		}
	}
	return out
}

func entryKey(entry string) string {
	if i := strings.IndexByte(entry, '='); i >= 0 {
		return entry[:i]
	}
	return entry
}

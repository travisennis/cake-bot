package state

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const maxInspectSize = 64 << 20

// Inspection is the read-only result of parsing a state file.
type Inspection struct {
	Path          string
	Exists        bool
	Size          int64
	Mode          os.FileMode
	SchemaVersion int
}

// Inspect parses a state file without taking the bridge's exclusive lock and
// without migrating, pruning, chmodding, backing up, or rewriting it. A
// missing file is reported as Exists=false rather than an error.
func Inspect(path string) (Inspection, error) {
	inspection, _, err := readState(path)
	return inspection, err
}

// Peek decodes a state file without taking the bridge's exclusive lock and
// without migrating, pruning, chmodding, backing up, or rewriting it. A missing
// file is reported as Exists=false rather than an error.
func Peek(path string) (Data, bool, error) {
	inspection, contents, err := readState(path)
	if err != nil {
		return Data{}, false, err
	}
	if !inspection.Exists {
		return Data{}, false, nil
	}
	_, data, err := decodeState(contents)
	if err != nil {
		return Data{}, true, fmt.Errorf("read state: %w", err)
	}
	return data, true, nil
}

func readState(path string) (Inspection, []byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Inspection{}, nil, err
	}
	inspection := Inspection{Path: abs}
	fd, err := syscall.Open(abs, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return inspection, nil, nil
	}
	if err != nil {
		return inspection, nil, fmt.Errorf("open state: %w", err)
	}
	f := os.NewFile(uintptr(fd), abs)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return inspection, nil, fmt.Errorf("stat state: %w", err)
	}
	inspection.Exists = true
	inspection.Size = info.Size()
	inspection.Mode = info.Mode().Perm()
	if !info.Mode().IsRegular() {
		return inspection, nil, errors.New("state path is not a regular file")
	}
	if info.Size() > maxInspectSize {
		return inspection, nil, fmt.Errorf("state file is larger than %d bytes", maxInspectSize)
	}
	contents, err := io.ReadAll(io.LimitReader(f, maxInspectSize+1))
	if err != nil {
		return inspection, nil, fmt.Errorf("read state: %w", err)
	}
	if len(contents) > maxInspectSize {
		return inspection, nil, fmt.Errorf("state file is larger than %d bytes", maxInspectSize)
	}
	version, _, err := decodeState(contents)
	if err != nil {
		return inspection, nil, fmt.Errorf("read state: %w", err)
	}
	inspection.SchemaVersion = version
	return inspection, contents, nil
}

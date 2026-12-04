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
	abs, err := filepath.Abs(path)
	if err != nil {
		return Inspection{}, err
	}
	inspection := Inspection{Path: abs}
	fd, err := syscall.Open(abs, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return inspection, nil
	}
	if err != nil {
		return inspection, fmt.Errorf("open state: %w", err)
	}
	f := os.NewFile(uintptr(fd), abs)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return inspection, fmt.Errorf("stat state: %w", err)
	}
	inspection.Exists = true
	inspection.Size = info.Size()
	inspection.Mode = info.Mode().Perm()
	if !info.Mode().IsRegular() {
		return inspection, errors.New("state path is not a regular file")
	}
	if info.Size() > maxInspectSize {
		return inspection, fmt.Errorf("state file is larger than %d bytes", maxInspectSize)
	}
	contents, err := io.ReadAll(io.LimitReader(f, maxInspectSize+1))
	if err != nil {
		return inspection, fmt.Errorf("read state: %w", err)
	}
	if len(contents) > maxInspectSize {
		return inspection, fmt.Errorf("state file is larger than %d bytes", maxInspectSize)
	}
	version, _, err := decodeState(contents)
	if err != nil {
		return inspection, fmt.Errorf("read state: %w", err)
	}
	inspection.SchemaVersion = version
	return inspection, nil
}

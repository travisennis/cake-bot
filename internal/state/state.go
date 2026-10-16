// Package state stores the bridge's durable work and session state.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

type Job struct {
	UpdateID int64  `json:"update_id"`
	ChatID   int64  `json:"chat_id"`
	Project  string `json:"project"`
	Prompt   string `json:"prompt"`
}

type Reply struct {
	ChatID int64  `json:"chat_id"`
	Text   string `json:"text"`
}

type Data struct {
	OwnerID         int64             `json:"owner_id,omitempty"`
	ProjectPaths    map[string]string `json:"project_paths,omitempty"`
	PendingDelivery *Reply            `json:"pending_delivery,omitempty"`
	FailedReplies   []Reply           `json:"failed_replies,omitempty"`
	Offset          int64             `json:"offset"`
	Project         string            `json:"project"`
	Sessions        map[string]string `json:"sessions"`
	Queue           []Job             `json:"queue"`
	Active          *Job              `json:"active"`
	Outbox          []Reply           `json:"outbox"`
}

// Store is used by a single event loop. Close releases its exclusive process lock.
type Store struct {
	Data Data
	path string
	lock *os.File
}

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := openRegular(path+".lock", syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock state (another bridge may be running): %w", err)
	}
	s := &Store{path: path, lock: lock, Data: Data{Sessions: make(map[string]string)}}
	f, err := openRegular(path, syscall.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open state: %w", err)
	}
	contents, err := io.ReadAll(f)
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		if bytes.Equal(bytes.TrimSpace(contents), []byte("null")) {
			err = errors.New("state must be a JSON object")
		} else {
			d := json.NewDecoder(bytes.NewReader(contents))
			d.DisallowUnknownFields()
			err = d.Decode(&s.Data)
			if err == nil {
				var extra any
				if e := d.Decode(&extra); e != io.EOF {
					err = errors.New("unexpected data after state object")
				}
			}
		}
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("read state: %w", err)
	}
	if s.Data.Sessions == nil {
		s.Data.Sessions = make(map[string]string)
	}
	return s, nil
}

func openRegular(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("state path is not a regular file")
	}
	if err == nil {
		err = f.Chmod(0600)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Save atomically replaces the state and syncs both its contents and directory.
// A sync failure is returned even if the rename has already taken effect.
func (s *Store) Save() error {
	if s.lock == nil {
		return errors.New("state store is closed")
	}
	if info, err := os.Lstat(s.path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("state path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	contents, err := json.MarshalIndent(s.Data, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(contents, '\n')); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	closeErr = d.Close()
	if err == nil {
		err = closeErr
	}
	return err
}

func (s *Store) Close() error {
	if s.lock == nil {
		return nil
	}
	err := s.lock.Close()
	s.lock = nil
	return err
}

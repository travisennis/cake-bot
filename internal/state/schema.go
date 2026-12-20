package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// CurrentSchemaVersion is the state schema written by this release. Version 2
// added optional attachment references to jobs and destination choices.
// Version 3 added optional image references for Telegram photos.
// Version 4 added the edited-message prefix-routing flag to jobs.
const CurrentSchemaVersion = 4

const backupSuffix = ".bak"

type schemaHeader struct {
	Version *int `json:"schema_version"`
}

func readSchemaVersion(contents []byte) (int, error) {
	var header schemaHeader
	if err := json.Unmarshal(contents, &header); err != nil {
		return 0, fmt.Errorf("parse state schema version: %w", err)
	}
	if header.Version == nil {
		return 0, nil
	}
	return *header.Version, nil
}

// decodeState parses a state file exactly as the bridge does, without
// locking, pruning, backing up, or writing it.
func decodeState(contents []byte) (int, Data, error) {
	var data Data
	if bytes.Equal(bytes.TrimSpace(contents), []byte("null")) {
		return 0, data, errors.New("state must be a JSON object")
	}
	version, err := readSchemaVersion(contents)
	if err != nil {
		return 0, data, err
	}
	if err := validateSchemaVersion(version); err != nil {
		return 0, data, err
	}
	d := json.NewDecoder(bytes.NewReader(contents))
	d.DisallowUnknownFields()
	if err := d.Decode(&data); err != nil {
		return 0, data, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return 0, data, errors.New("unexpected data after state object")
	}
	return version, data, nil
}

func validateSchemaVersion(version int) error {
	if version < 0 {
		return fmt.Errorf("state schema version %d is invalid", version)
	}
	if version > CurrentSchemaVersion {
		return fmt.Errorf("state schema version %d is newer than supported version %d; upgrade cake-bot or use a separate state_path", version, CurrentSchemaVersion)
	}
	return nil
}

// backupState writes the pre-migration file once per schema version. It never
// overwrites an existing backup.
func backupState(path string, contents []byte, version int) error {
	backup := fmt.Sprintf("%s.v%d%s", path, version, backupSuffix)
	if err := ensureBackup(backup); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		return nil
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".state-backup-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(contents)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Link(tmp, backup); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ensureBackup(backup)
		}
		return err
	}
	return syncDir(dir)
}

// ensureBackup validates an existing backup and keeps it private.
func ensureBackup(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("state backup %s is not a regular file", path)
	}
	if info.Mode().Perm() == 0600 {
		return nil
	}
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("secure state backup %s: %w", path, err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	closeErr := d.Close()
	if err == nil {
		err = closeErr
	}
	return err
}

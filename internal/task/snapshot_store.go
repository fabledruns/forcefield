package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotsDir returns the dedicated directory for task snapshots (.forcefield/tasks/<taskID>/snapshots).
func (s *Store) SnapshotsDir(taskID string) (string, error) {
	if !validID(taskID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	td, err := s.TaskDir(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(td, "snapshots"), nil
}

// SnapshotPath returns the file path for a specific snapshot record.
func (s *Store) SnapshotPath(taskID, snapshotID string) (string, error) {
	if !validID(taskID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if !validSnapshotID(snapshotID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snapshotID)
	}
	dir, err := s.SnapshotsDir(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, snapshotID+".json"), nil
}

// SaveSnapshot validates and atomically persists a WorkspaceSnapshot record.
func (s *Store) SaveSnapshot(snap *WorkspaceSnapshot) error {
	if snap == nil {
		return fmt.Errorf("%w: nil snapshot", ErrSnapshotValidation)
	}
	if err := snap.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrSnapshotValidation, err)
	}

	dir, err := s.SnapshotsDir(snap.TaskID)
	if err != nil {
		return err
	}
	if err := ensureDir(dir); err != nil {
		return fmt.Errorf("ensure snapshots directory %s: %w", dir, err)
	}

	targetPath, err := s.SnapshotPath(snap.TaskID, snap.ID)
	if err != nil {
		return err
	}

	// Fail closed if destination file already exists and is corrupted or newer version
	if existingData, readErr := os.ReadFile(targetPath); readErr == nil {
		var existing WorkspaceSnapshot
		if jsonErr := json.Unmarshal(existingData, &existing); jsonErr != nil {
			return fmt.Errorf("%w: %s is corrupt (%v); refusing to overwrite",
				ErrCorruptSnapshot, targetPath, jsonErr)
		}
		if existing.Version > CurrentSnapshotSchemaVersion {
			return fmt.Errorf("%w: existing snapshot %s has version %d (supported up to %d); refusing to overwrite",
				ErrUnsupportedSnapshotVersion, targetPath, existing.Version, CurrentSnapshotSchemaVersion)
		}
	}

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot %s: %w", snap.ID, err)
	}
	data = append(data, '\n')

	// Create temporary file in the same directory to ensure atomic same-device rename
	tmpFile, err := os.CreateTemp(dir, ".tmp-snap-"+snap.ID+"-*")
	if err != nil {
		return fmt.Errorf("create temp snapshot file in %s: %w", dir, err)
	}
	tmpName := tmpFile.Name()

	var committed bool
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("write temp snapshot file %s: %w", tmpName, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp snapshot file %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp snapshot file %s: %w", tmpName, err)
	}
	_ = os.Chmod(tmpName, 0o600)

	if err := replaceFile(tmpName, targetPath); err != nil {
		return fmt.Errorf("commit snapshot file %s: %w", targetPath, err)
	}
	committed = true
	return nil
}

// LoadSnapshot reads and validates a WorkspaceSnapshot by task ID and snapshot ID.
// Corrupted files are never automatically repaired or deleted.
func (s *Store) LoadSnapshot(taskID, snapshotID string) (*WorkspaceSnapshot, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if !validSnapshotID(snapshotID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snapshotID)
	}

	path, err := s.SnapshotPath(taskID, snapshotID)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s for task %s", ErrSnapshotNotFound, snapshotID, taskID)
		}
		return nil, fmt.Errorf("read snapshot file %s: %w", path, err)
	}

	var snap WorkspaceSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("%w: %s (%v); file left unchanged", ErrCorruptSnapshot, path, err)
	}

	if snap.Version > CurrentSnapshotSchemaVersion {
		return nil, fmt.Errorf("%w: snapshot file %s has version %d (supported up to %d)",
			ErrUnsupportedSnapshotVersion, path, snap.Version, CurrentSnapshotSchemaVersion)
	}

	if err := snap.Validate(); err != nil {
		return nil, fmt.Errorf("%w: snapshot %s is invalid: %v", ErrCorruptSnapshot, path, err)
	}

	return &snap, nil
}

// ListSnapshots returns all valid snapshots for a task, skipping temporary or corrupt files.
func (s *Store) ListSnapshots(taskID string) ([]WorkspaceSnapshot, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	dir, err := s.SnapshotsDir(taskID)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []WorkspaceSnapshot{}, nil
		}
		return nil, fmt.Errorf("read snapshots dir %s: %w", dir, err)
	}

	var snapshots []WorkspaceSnapshot
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}

		snapID := strings.TrimSuffix(entry.Name(), ".json")
		if !validSnapshotID(snapID) {
			continue
		}

		snap, err := s.LoadSnapshot(taskID, snapID)
		if err != nil {
			// Skip corrupt or unsupported snapshots in listing without crashing
			continue
		}
		snapshots = append(snapshots, *snap)
	}
	return snapshots, nil
}

// DeleteSnapshot removes a single snapshot file by ID.
func (s *Store) DeleteSnapshot(taskID, snapshotID string) error {
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if !validSnapshotID(snapshotID) {
		return fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snapshotID)
	}

	path, err := s.SnapshotPath(taskID, snapshotID)
	if err != nil {
		return err
	}

	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s for task %s", ErrSnapshotNotFound, snapshotID, taskID)
		}
		return fmt.Errorf("delete snapshot file %s: %w", path, err)
	}
	return nil
}

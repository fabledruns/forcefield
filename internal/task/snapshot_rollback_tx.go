package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// TransactionAction classifies the intended effect of a transaction.
type TransactionAction string

const (
	TxActionWrite  TransactionAction = "write"
	TxActionCreate TransactionAction = "create"
	TxActionModify TransactionAction = "modify"
	TxActionDelete TransactionAction = "delete"
)

// Sentinel error for transaction lookup.
var (
	ErrTxNotFound = errors.New("transaction not found")
)

// TxPath returns the file path for a specific transaction record (.forcefield/tasks/<taskID>/tx/<txID>.json).
func (s *Store) TxPath(taskID, txID string) (string, error) {
	if !validID(taskID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if !validID(txID) {
		return "", fmt.Errorf("invalid transaction ID %q", txID)
	}
	txDir, err := s.TxDir(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(txDir, txID+".json"), nil
}

// RollbackDir returns the path to the task's rollback directory (.forcefield/tasks/<taskID>/rollback).
func (s *Store) RollbackDir(taskID string) (string, error) {
	if !validID(taskID) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	td, err := s.TaskDir(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(td, "rollback"), nil
}

// JournalPath returns the file path for a task rollback journal (.forcefield/tasks/<taskID>/rollback/journal.json).
func (s *Store) JournalPath(taskID string) (string, error) {
	rbDir, err := s.RollbackDir(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(rbDir, "journal.json"), nil
}

// SaveTransaction validates and atomically persists a WriteTransaction record.
func (s *Store) SaveTransaction(taskID string, tx *WriteTransaction) error {
	if tx == nil {
		return errors.New("cannot save nil transaction")
	}
	if !validID(taskID) {
		return fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}
	if !validID(tx.TxID) {
		return fmt.Errorf("invalid transaction ID %q", tx.TxID)
	}
	if !validSnapshotRelPath(tx.Path) {
		return fmt.Errorf("invalid relative path %q", tx.Path)
	}

	txDir, err := s.TxDir(taskID)
	if err != nil {
		return err
	}
	if err := ensureDir(txDir); err != nil {
		return fmt.Errorf("ensure tx directory %s: %w", txDir, err)
	}

	targetPath, err := s.TxPath(taskID, tx.TxID)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(tx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal transaction %s: %w", tx.TxID, err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(txDir, ".tmp-tx-"+tx.TxID+"-*")
	if err != nil {
		return fmt.Errorf("create temp tx file in %s: %w", txDir, err)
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
		return fmt.Errorf("write temp tx file %s: %w", tmpName, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp tx file %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp tx file %s: %w", tmpName, err)
	}
	_ = os.Chmod(tmpName, 0600)

	if err := replaceFile(tmpName, targetPath); err != nil {
		return fmt.Errorf("commit tx file %s: %w", targetPath, err)
	}
	committed = true
	return nil
}

// LoadTransaction reads and parses a WriteTransaction record by task ID and transaction ID.
func (s *Store) LoadTransaction(taskID, txID string) (*WriteTransaction, error) {
	targetPath, err := s.TxPath(taskID, txID)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s for task %s", ErrTxNotFound, txID, taskID)
		}
		return nil, fmt.Errorf("read tx file %s: %w", targetPath, err)
	}

	var tx WriteTransaction
	if err := json.Unmarshal(data, &tx); err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrRollbackCorruptProvenance, targetPath, err)
	}

	return &tx, nil
}

// ListTransactions returns all valid transactions for a task in alphabetical order of TxID.
func (s *Store) ListTransactions(taskID string) ([]WriteTransaction, error) {
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	txDir, err := s.TxDir(taskID)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(txDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []WriteTransaction{}, nil
		}
		return nil, fmt.Errorf("read tx dir %s: %w", txDir, err)
	}

	var txs []WriteTransaction
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}

		txID := strings.TrimSuffix(entry.Name(), ".json")
		if !validID(txID) {
			continue
		}

		tx, err := s.LoadTransaction(taskID, txID)
		if err != nil {
			continue
		}
		txs = append(txs, *tx)
	}

	sort.Slice(txs, func(i, j int) bool {
		return txs[i].TxID < txs[j].TxID
	})

	return txs, nil
}

// SaveJournal persists a RollbackJournal record atomically.
func (s *Store) SaveJournal(journal *RollbackJournal) error {
	if journal == nil {
		return fmt.Errorf("%w: nil journal", ErrRollbackJournalValidation)
	}
	if err := journal.Validate(); err != nil {
		return err
	}

	rbDir, err := s.RollbackDir(journal.TaskID)
	if err != nil {
		return err
	}
	if err := ensureDir(rbDir); err != nil {
		return fmt.Errorf("ensure rollback directory %s: %w", rbDir, err)
	}

	targetPath, err := s.JournalPath(journal.TaskID)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal journal: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(rbDir, ".tmp-journal-*")
	if err != nil {
		return fmt.Errorf("create temp journal file: %w", err)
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
		return fmt.Errorf("write temp journal %s: %w", tmpName, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp journal %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp journal %s: %w", tmpName, err)
	}
	_ = os.Chmod(tmpName, 0600)

	if err := replaceFile(tmpName, targetPath); err != nil {
		return fmt.Errorf("commit journal %s: %w", targetPath, err)
	}
	committed = true
	return nil
}

// LoadJournal loads and validates the RollbackJournal for a task.
func (s *Store) LoadJournal(taskID string) (*RollbackJournal, error) {
	targetPath, err := s.JournalPath(taskID)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: no journal for task %s", os.ErrNotExist, taskID)
		}
		return nil, fmt.Errorf("read journal file %s: %w", targetPath, err)
	}

	var journal RollbackJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrRollbackCorruptJournal, targetPath, err)
	}

	if err := journal.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s (%v)", ErrRollbackCorruptJournal, targetPath, err)
	}

	return &journal, nil
}

// TransactionProvenance aggregates, indexes, and validates transaction records for a task.
type TransactionProvenance struct {
	TaskID         string
	Transactions   []WriteTransaction
	ByPath         map[string][]WriteTransaction
	CreatedPaths   map[string]WriteTransaction
	DeletedPaths   map[string]WriteTransaction
	ModifiedPaths  map[string][]WriteTransaction

	// Anomaly diagnostics
	CorruptFiles    []string
	MalformedErrors []string
	DuplicateTxIDs  map[string]int
	Contradictions  map[string]string // path -> reason
}

// LoadTransactionProvenance scans the task's transaction directory, validates all records,
// detects duplicates, corruptions, and contradictions, and organizes committed records by path.
func LoadTransactionProvenance(store *Store, taskID string) (*TransactionProvenance, error) {
	if store == nil {
		return nil, errors.New("cannot load provenance from nil store")
	}
	if !validID(taskID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTaskID, taskID)
	}

	prov := &TransactionProvenance{
		TaskID:          taskID,
		Transactions:    make([]WriteTransaction, 0),
		ByPath:          make(map[string][]WriteTransaction),
		CreatedPaths:    make(map[string]WriteTransaction),
		DeletedPaths:    make(map[string]WriteTransaction),
		ModifiedPaths:   make(map[string][]WriteTransaction),
		CorruptFiles:    make([]string, 0),
		MalformedErrors: make([]string, 0),
		DuplicateTxIDs:  make(map[string]int),
		Contradictions:  make(map[string]string),
	}

	txDir, err := store.TxDir(taskID)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(txDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return prov, nil
		}
		return nil, fmt.Errorf("read tx directory %s: %w", txDir, err)
	}

	seenTxIDs := make(map[string]string) // txID -> filename

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}

		filePath := filepath.Join(txDir, entry.Name())
		data, readErr := os.ReadFile(filePath)
		if readErr != nil {
			prov.CorruptFiles = append(prov.CorruptFiles, entry.Name())
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("cannot read %s: %v", entry.Name(), readErr))
			continue
		}

		var tx WriteTransaction
		if jsonErr := json.Unmarshal(data, &tx); jsonErr != nil {
			prov.CorruptFiles = append(prov.CorruptFiles, entry.Name())
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("corrupt JSON in %s: %v", entry.Name(), jsonErr))
			continue
		}

		// Field validation
		var isMalformed bool
		if tx.TxID == "" || !validID(tx.TxID) {
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("%s has invalid tx_id %q", entry.Name(), tx.TxID))
			isMalformed = true
		}
		if !validSnapshotRelPath(tx.Path) {
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("%s has invalid path %q", entry.Name(), tx.Path))
			isMalformed = true
		}
		switch tx.State {
		case TxPending, TxStaged, TxCommitted, TxAborted:
		default:
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("%s has unknown state %q", entry.Name(), tx.State))
			isMalformed = true
		}

		// SHA format validation
		if tx.PreSHA256 != "" && !isValidSHA256(tx.PreSHA256) {
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("%s has invalid pre_sha256 %q", entry.Name(), tx.PreSHA256))
			isMalformed = true
		}
		if tx.TargetSHA256 != "" && !isValidSHA256(tx.TargetSHA256) {
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("%s has invalid target_sha256 %q", entry.Name(), tx.TargetSHA256))
			isMalformed = true
		}

		// Duplicate TxID detection
		if priorFile, seen := seenTxIDs[tx.TxID]; seen {
			prov.DuplicateTxIDs[tx.TxID]++
			prov.MalformedErrors = append(prov.MalformedErrors, fmt.Sprintf("duplicate tx_id %q in %s (already in %s)", tx.TxID, entry.Name(), priorFile))
			isMalformed = true
		} else {
			seenTxIDs[tx.TxID] = entry.Name()
		}

		if isMalformed {
			continue
		}

		prov.Transactions = append(prov.Transactions, tx)
		prov.ByPath[tx.Path] = append(prov.ByPath[tx.Path], tx)
	}

	// Analyze per-path committed transactions for contradictions
	for path, list := range prov.ByPath {
		var committedList []WriteTransaction
		for _, tx := range list {
			if tx.State == TxCommitted {
				committedList = append(committedList, tx)
			}
		}

		if len(committedList) == 0 {
			continue
		}

		// Sort chronologically by CreatedAt
		sort.Slice(committedList, func(i, j int) bool {
			return committedList[i].CreatedAt.Before(committedList[j].CreatedAt)
		})

		// Check for contradictions
		var hasDelete bool
		var createCount int
		for _, tx := range committedList {
			isDelete := tx.Action == string(TxActionDelete) || (tx.ExistedBefore && tx.TargetSHA256 == "")
			isCreate := tx.Action == string(TxActionCreate) || (!tx.ExistedBefore && tx.TargetSHA256 != "")

			if isCreate {
				createCount++
				if tx.PreSHA256 != "" {
					prov.Contradictions[path] = fmt.Sprintf("creation transaction %s claims non-empty pre_sha256", tx.TxID)
				}
			}
			if isDelete {
				hasDelete = true
				if !tx.ExistedBefore {
					prov.Contradictions[path] = fmt.Sprintf("deletion transaction %s claims existed_before=false", tx.TxID)
				}
			}
		}

		if createCount > 1 && !hasDelete {
			prov.Contradictions[path] = fmt.Sprintf("path %s has multiple creation transactions without intervening deletion", path)
		}

		// Index the latest committed state if not contradictory
		if prov.Contradictions[path] == "" {
			latest := committedList[len(committedList)-1]
			isDelete := latest.Action == string(TxActionDelete) || (latest.ExistedBefore && latest.TargetSHA256 == "")
			isCreate := latest.Action == string(TxActionCreate) || (!latest.ExistedBefore && latest.TargetSHA256 != "")
			isModify := latest.Action == string(TxActionModify) || (latest.ExistedBefore && latest.TargetSHA256 != "")

			if isDelete {
				prov.DeletedPaths[path] = latest
			} else if isCreate {
				prov.CreatedPaths[path] = latest
			} else if isModify {
				prov.ModifiedPaths[path] = committedList
			}
		}
	}

	return prov, nil
}

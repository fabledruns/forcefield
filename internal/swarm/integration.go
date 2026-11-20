package swarm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"forcefield/internal/task"
)

// ConflictDetector prevents concurrent workers from writing to overlapping files.
type ConflictDetector struct{}

// NewConflictDetector returns an initialized ConflictDetector.
func NewConflictDetector() *ConflictDetector {
	return &ConflictDetector{}
}

// normalizePath normalizes a workspace-relative path for collision checks.
func normalizePath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	clean = strings.ReplaceAll(clean, "\\", "/")
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimSuffix(clean, "/")
	return strings.ToLower(clean)
}

// pathsCollide reports whether two workspace-relative normalized paths overlap,
// taking into account exact matches, root targets, and hierarchical directory containment.
func pathsCollide(pA, pB string) bool {
	if pA == "" || pB == "" || pA == "." || pB == "." {
		return true
	}
	if pA == pB {
		return true
	}
	if strings.HasPrefix(pB, pA+"/") || strings.HasPrefix(pA, pB+"/") {
		return true
	}
	return false
}

// HasTargetConflict reports whether two plan steps have overlapping target scopes.
// Rules:
// 1. Research steps without targets do not modify files and do not conflict.
// 2. Unknown target scope (non-research step without declared targets) requires exclusive write access.
// 3. Hierarchical directory containment (e.g. dir and dir/file.go) is a conflict.
// 4. Exact path match or root directory target is a conflict.
func (cd *ConflictDetector) HasTargetConflict(stepA, stepB task.PlanStep) bool {
	// Research steps without targets don't modify files
	if stepA.Intent == task.IntentResearch && len(stepA.TargetFiles) == 0 {
		return false
	}
	if stepB.Intent == task.IntentResearch && len(stepB.TargetFiles) == 0 {
		return false
	}

	// Unknown target scope in non-research steps requires exclusive write access
	if (stepA.Intent != task.IntentResearch && len(stepA.TargetFiles) == 0) ||
		(stepB.Intent != task.IntentResearch && len(stepB.TargetFiles) == 0) {
		return true
	}

	for _, pA := range stepA.TargetFiles {
		normA := normalizePath(pA)
		for _, pB := range stepB.TargetFiles {
			normB := normalizePath(pB)
			if pathsCollide(normA, normB) {
				return true
			}
		}
	}

	return false
}

// ConflictsWithActive reports whether candidate step conflicts with any currently active target files.
func (cd *ConflictDetector) ConflictsWithActive(step task.PlanStep, activeTargets map[string]struct{}) bool {
	if step.Intent == task.IntentResearch && len(step.TargetFiles) == 0 {
		return false
	}
	if step.Intent != task.IntentResearch && len(step.TargetFiles) == 0 {
		return len(activeTargets) > 0
	}
	for _, p := range step.TargetFiles {
		norm := normalizePath(p)
		for active := range activeTargets {
			if pathsCollide(norm, active) {
				return true
			}
		}
	}
	return false
}

// FilterNonConflicting returns candidate ready steps that are disjoint from active targets
// and disjoint from each other.
func (cd *ConflictDetector) FilterNonConflicting(
	readySteps []task.PlanStep,
	activeTargets map[string]struct{},
	maxCount int,
) []task.PlanStep {
	if len(readySteps) == 0 || maxCount <= 0 {
		return nil
	}

	selected := make([]task.PlanStep, 0, maxCount)
	claimedTargets := make(map[string]struct{})
	for k, v := range activeTargets {
		claimedTargets[k] = v
	}

	for _, step := range readySteps {
		if len(selected) >= maxCount {
			break
		}

		if cd.ConflictsWithActive(step, claimedTargets) {
			continue
		}

		// Check conflict with already selected steps in this batch
		hasBatchConflict := false
		for _, s := range selected {
			if cd.HasTargetConflict(step, s) {
				hasBatchConflict = true
				break
			}
		}
		if hasBatchConflict {
			continue
		}

		selected = append(selected, step)
		for _, p := range step.TargetFiles {
			norm := normalizePath(p)
			if norm != "" && norm != "." {
				claimedTargets[norm] = struct{}{}
			}
		}
	}

	return selected
}

// IntegrationValidator validates prerequisites and executes integration checkpoints.
type IntegrationValidator struct {
	workspaceDir string
}

// NewIntegrationValidator returns an initialized IntegrationValidator.
func NewIntegrationValidator(workspaceDir string) *IntegrationValidator {
	return &IntegrationValidator{workspaceDir: workspaceDir}
}

// ValidatePrerequisiteHashes verifies that target files of completed dependencies have not been corrupted on disk.
func (iv *IntegrationValidator) ValidatePrerequisiteHashes(pt *task.PersistentTask, step task.PlanStep) error {
	if pt == nil || len(step.Dependencies) == 0 {
		return nil
	}

	for _, depID := range step.Dependencies {
		dep := pt.FindStep(depID)
		if dep == nil {
			return fmt.Errorf("dependency step %s not found", depID)
		}
		if dep.Status != task.StepComplete && dep.Status != task.StepSkipped {
			return fmt.Errorf("prerequisite step %s is not complete (status=%s)", depID, dep.Status)
		}

		for tPath, expectedHash := range dep.Evidence.FileHashes {
			if expectedHash == "" {
				continue
			}
			actualHash, err := task.HashTargetFile(iv.workspaceDir, tPath)
			if err != nil {
				return fmt.Errorf("prerequisite file %q check failed: %w", tPath, err)
			}
			if actualHash != expectedHash {
				return fmt.Errorf("prerequisite file %q was modified concurrently (expected hash %s, got %s)", tPath, expectedHash, actualHash)
			}
		}
	}
	return nil
}

// RunIntegrationCheck runs the verification suite command in workspaceDir with timeout and output capture.
func (iv *IntegrationValidator) RunIntegrationCheck(ctx context.Context, stepID string, cmd []string) (IntegrationCheckRecord, error) {
	if len(cmd) == 0 {
		return IntegrationCheckRecord{}, errors.New("empty integration check command")
	}

	var flatArgs []string
	for _, part := range cmd {
		flatArgs = append(flatArgs, strings.Fields(part)...)
	}
	if len(flatArgs) == 0 {
		return IntegrationCheckRecord{}, errors.New("empty integration command arguments")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	proc := exec.CommandContext(timeoutCtx, flatArgs[0], flatArgs[1:]...)
	proc.Dir = iv.workspaceDir

	var outBuf bytes.Buffer
	proc.Stdout = &outBuf
	proc.Stderr = &outBuf

	err := proc.Run()
	now := time.Now()

	exitCode := 0
	passed := true
	if err != nil {
		passed = false
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	record := IntegrationCheckRecord{
		StepID:     stepID,
		Command:    cmd,
		ExitCode:   exitCode,
		Output:     outBuf.String(),
		Passed:     passed,
		VerifiedAt: now,
	}

	return record, nil
}

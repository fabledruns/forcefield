package task

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// ValidateDAG validates the structural integrity of a plan step DAG.
//
// Rules:
// 1. Each step ID must be non-empty and unique.
// 2. Each dependency ID must reference an existing step within the plan.
// 3. A step cannot depend on itself (ErrDAGSelfDependency).
// 4. The dependency graph must be strictly acyclic (ErrDAGCycle).
func ValidateDAG(steps []PlanStep) error {
	if len(steps) == 0 {
		return nil
	}

	stepMap := make(map[string]PlanStep, len(steps))
	for _, s := range steps {
		id := strings.TrimSpace(s.ID)
		if id == "" {
			return fmt.Errorf("%w: step id cannot be empty", ErrDAGInvalidStep)
		}
		if _, exists := stepMap[id]; exists {
			return fmt.Errorf("%w: duplicate step id %q", ErrDAGInvalidStep, id)
		}
		stepMap[id] = s
	}

	// Validate dependencies exist and are not self-referential
	inDegree := make(map[string]int, len(steps))
	dependents := make(map[string][]string, len(steps)) // depID -> list of steps that depend on depID

	for _, s := range steps {
		inDegree[s.ID] = 0
	}

	for _, s := range steps {
		seenDep := make(map[string]struct{}, len(s.Dependencies))
		for _, dep := range s.Dependencies {
			depClean := strings.TrimSpace(dep)
			if depClean == "" {
				return fmt.Errorf("%w: step %q has empty dependency id", ErrDAGInvalidStep, s.ID)
			}
			if depClean == s.ID {
				return fmt.Errorf("%w: step %q depends on itself", ErrDAGSelfDependency, s.ID)
			}
			if _, exists := stepMap[depClean]; !exists {
				return fmt.Errorf("%w: step %q depends on non-existent step %q", ErrDAGMissingDependency, s.ID, depClean)
			}
			// Deduplicate dependencies per step
			if _, seen := seenDep[depClean]; !seen {
				seenDep[depClean] = struct{}{}
				inDegree[s.ID]++
				dependents[depClean] = append(dependents[depClean], s.ID)
			}
		}
	}

	// Cycle detection using Kahn's algorithm (topological sort)
	queue := make([]string, 0, len(steps))
	for _, s := range steps {
		if inDegree[s.ID] == 0 {
			queue = append(queue, s.ID)
		}
	}

	visited := 0
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		visited++

		for _, dep := range dependents[curr] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				queue = append(queue, dep)
			}
		}
	}

	if visited != len(steps) {
		return fmt.Errorf("%w: %d of %d steps involved in circular dependency", ErrDAGCycle, len(steps)-visited, len(steps))
	}

	return nil
}

// ComputePlanHash generates a deterministic SHA-256 hex digest representing the plan structure.
// Any structural change (step addition, removal, dependency change, intent change, or status change)
// produces a distinct hash.
func ComputePlanHash(steps []PlanStep) string {
	h := sha256.New()
	for _, s := range steps {
		deps := make([]string, len(s.Dependencies))
		copy(deps, s.Dependencies)
		sort.Strings(deps)

		targets := make([]string, len(s.TargetFiles))
		copy(targets, s.TargetFiles)
		sort.Strings(targets)

		line := fmt.Sprintf("%s|%s|%s|%s|%s|deps:%s|targets:%s\n",
			s.ID,
			s.Title,
			s.Intent,
			s.Status,
			s.TaintReason,
			strings.Join(deps, ","),
			strings.Join(targets, ","),
		)
		h.Write([]byte(line))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RecalculateStepReadiness evaluates and updates the readiness state of all steps in the DAG.
//
// Rules:
//  1. Validates the DAG first; returns an error if invalid.
//  2. A step in StepPending transitions to StepReady if and only if ALL of its dependencies
//     are in StepComplete or StepSkipped.
//  3. A step in StepReady reverts to StepPending if any of its dependencies is no longer
//     StepComplete or StepSkipped (e.g. if a dependency was tainted or reset).
//  4. Completed, running, tainted, failed, and skipped statuses are preserved.
func RecalculateStepReadiness(steps []PlanStep) ([]PlanStep, error) {
	if err := ValidateDAG(steps); err != nil {
		return nil, err
	}

	statusMap := make(map[string]StepStatus, len(steps))
	for _, s := range steps {
		statusMap[s.ID] = s.Status
	}

	result := make([]PlanStep, len(steps))
	for i, s := range steps {
		cloned := s
		allDepsSatisfied := true
		for _, dep := range s.Dependencies {
			depStatus := statusMap[dep]
			if depStatus != StepComplete && depStatus != StepSkipped {
				allDepsSatisfied = false
				break
			}
		}

		if cloned.Status == StepPending {
			if allDepsSatisfied {
				cloned.Status = StepReady
			}
		} else if cloned.Status == StepReady {
			if !allDepsSatisfied {
				cloned.Status = StepPending
			}
		}

		result[i] = cloned
		statusMap[cloned.ID] = cloned.Status
	}

	return result, nil
}

// PropagateTaint transitively marks all downstream dependent steps of rootStepID as StepTainted.
//
// If a downstream step was StepComplete, it is marked StepTainted with TaintReason set.
// If a downstream step was StepReady, it reverts to StepPending.
// Returns the updated step slice and the list of step IDs that were marked StepTainted.
func PropagateTaint(steps []PlanStep, rootStepID, reason string) ([]PlanStep, []string) {
	if len(steps) == 0 || rootStepID == "" {
		return steps, nil
	}

	// Build downstream adjacency: dep -> dependents
	dependents := make(map[string][]string)
	for _, s := range steps {
		for _, dep := range s.Dependencies {
			dependents[dep] = append(dependents[dep], s.ID)
		}
	}

	// Find all transitive downstream dependents via BFS
	taintedSet := make(map[string]struct{})
	queue := []string{rootStepID}

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, dep := range dependents[curr] {
			if _, already := taintedSet[dep]; !already {
				taintedSet[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}

	if len(taintedSet) == 0 {
		return steps, nil
	}

	result := make([]PlanStep, len(steps))
	var taintedIDs []string

	for i, s := range steps {
		cloned := s
		if _, shouldTaint := taintedSet[s.ID]; shouldTaint {
			if cloned.Status == StepComplete {
				cloned.Status = StepTainted
				if cloned.TaintReason == "" {
					cloned.TaintReason = reason
				} else {
					cloned.TaintReason = fmt.Sprintf("%s; %s", cloned.TaintReason, reason)
				}
				taintedIDs = append(taintedIDs, s.ID)
			} else if cloned.Status == StepReady {
				cloned.Status = StepPending
			}
		}
		result[i] = cloned
	}

	sort.Strings(taintedIDs)
	return result, taintedIDs
}

// IsDAGComplete checks whether every step in the DAG has completed successfully (StepComplete or StepSkipped).
// Returns (true, nil) if all steps are completed or skipped.
// If any step is incomplete (Pending, Ready, Running, Tainted, Failed, Blocked), returns (false, incompleteIDs).
func IsDAGComplete(steps []PlanStep) (bool, []string) {
	if len(steps) == 0 {
		return false, nil
	}

	var incomplete []string
	for _, s := range steps {
		if s.Status != StepComplete && s.Status != StepSkipped {
			incomplete = append(incomplete, s.ID)
		}
	}

	if len(incomplete) > 0 {
		return false, incomplete
	}

	return true, nil
}

// FindNextReadyStep returns the first step in steps with StepReady status, or nil if none is ready.
func FindNextReadyStep(steps []PlanStep) *PlanStep {
	for i := range steps {
		if steps[i].Status == StepReady {
			return &steps[i]
		}
	}
	return nil
}

// FindStepByID returns a pointer to the step with matching ID and its index, or (nil, -1) if not found.
func FindStepByID(steps []PlanStep, id string) (*PlanStep, int) {
	for i := range steps {
		if steps[i].ID == id {
			return &steps[i], i
		}
	}
	return nil, -1
}

// GetDownstreamStepIDs returns all transitive downstream step IDs that depend directly or indirectly on rootStepID.
func GetDownstreamStepIDs(steps []PlanStep, rootStepID string) []string {
	if len(steps) == 0 || rootStepID == "" {
		return nil
	}

	dependents := make(map[string][]string)
	for _, s := range steps {
		for _, dep := range s.Dependencies {
			dependents[dep] = append(dependents[dep], s.ID)
		}
	}

	visited := make(map[string]struct{})
	queue := []string{rootStepID}

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, dep := range dependents[curr] {
			if _, seen := visited[dep]; !seen {
				visited[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}

	result := make([]string, 0, len(visited))
	for id := range visited {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}

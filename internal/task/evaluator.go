package task

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// ProgressVerdict classifies whether a turn advanced the task toward completion.
type ProgressVerdict string

const (
	// VerdictProgress indicates verifiable forward progress was made.
	VerdictProgress ProgressVerdict = "progress"

	// VerdictStalled indicates no measurable progress or repeated unprogressing actions.
	VerdictStalled ProgressVerdict = "stalled"

	// VerdictOscillating indicates modified files reverted to an earlier content state
	// without independently verified improvement.
	VerdictOscillating ProgressVerdict = "oscillating"

	// VerdictInconclusive indicates evidence is missing or ambiguous, avoiding premature stall calls.
	VerdictInconclusive ProgressVerdict = "inconclusive"
)

// ContentTransition represents the relationship between an observed content hash and revision history.
type ContentTransition int

const (
	TransitionInvalid ContentTransition = iota
	TransitionFirstObservation
	TransitionUnchanged
	TransitionNovel
	TransitionReversion
)

func (t ContentTransition) String() string {
	switch t {
	case TransitionFirstObservation:
		return "first_observation"
	case TransitionUnchanged:
		return "unchanged"
	case TransitionNovel:
		return "novel"
	case TransitionReversion:
		return "reversion"
	default:
		return "invalid"
	}
}

// DefaultHistoryCapacity is the default number of historical revisions kept per file.
const DefaultHistoryCapacity = 8

// FileRevisionHistory tracks bounded content hash revisions for files across turns.
type FileRevisionHistory struct {
	capacity  int
	revisions map[string][]string
}

// NewFileRevisionHistory creates an empty history with the specified per-file capacity.
// If capacity <= 0, DefaultHistoryCapacity is used.
func NewFileRevisionHistory(capacity int) *FileRevisionHistory {
	if capacity <= 0 {
		capacity = DefaultHistoryCapacity
	}
	return &FileRevisionHistory{
		capacity:  capacity,
		revisions: make(map[string][]string),
	}
}

// Capacity returns the maximum revisions retained per file before eviction.
func (h *FileRevisionHistory) Capacity() int {
	if h == nil {
		return DefaultHistoryCapacity
	}
	return h.capacity
}

// normalizePath returns a clean, canonical forward-slash relative representation of path,
// independent of host platform directory separators. The workspace root directory is
// represented consistently as ".".
func normalizePath(path string) string {
	raw := strings.TrimSpace(path)
	if raw == "" {
		return ""
	}
	if raw == "." {
		return "."
	}
	// Convert Windows backslashes to forward slashes before calling filepath.Clean
	// so normalization produces identical forward-slash paths regardless of whether
	// the process runs on Windows or POSIX hosts.
	raw = strings.ReplaceAll(raw, "\\", "/")
	clean := filepath.ToSlash(filepath.Clean(raw))
	clean = strings.TrimPrefix(clean, "./")
	if clean == "" || clean == "." {
		return "."
	}
	if clean == "/" {
		return ""
	}
	return clean
}

// normalizeHash trims whitespace, validates hexadecimal characters, and returns the lowercase canonical hash.
// It returns ("", false) if the hash is malformed, contains non-hexadecimal characters, or is outside
// the valid length bounds (7-128 hex chars).
func normalizeHash(h string) (string, bool) {
	h = strings.ToLower(strings.TrimSpace(h))
	if len(h) < 7 || len(h) > 128 {
		return "", false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", false
		}
	}
	return h, true
}

// isValidHash checks whether the content hash is non-empty, valid hexadecimal, and within bounds.
func isValidHash(h string) bool {
	_, ok := normalizeHash(h)
	return ok
}

// Inspect checks what transition would occur for (path, hash) without mutating history.
// Returns (Transition, priorIndex). If not reversion, priorIndex is -1.
func (h *FileRevisionHistory) Inspect(path, hash string) (ContentTransition, int) {
	if h == nil {
		return TransitionInvalid, -1
	}
	clean := normalizePath(path)
	normHash, ok := normalizeHash(hash)
	if clean == "" || clean == "." || !ok {
		return TransitionInvalid, -1
	}
	past, ok := h.revisions[clean]
	if !ok || len(past) == 0 {
		return TransitionFirstObservation, -1
	}
	latest := past[len(past)-1]
	if latest == normHash {
		return TransitionUnchanged, -1
	}
	// Check older revisions
	for i := len(past) - 2; i >= 0; i-- {
		if past[i] == normHash {
			return TransitionReversion, i
		}
	}
	return TransitionNovel, -1
}

// Observe records a file content hash observation and returns the transition type.
// If the transition is TransitionReversion, priorIndex returns the historical index matched.
func (h *FileRevisionHistory) Observe(path, hash string) (ContentTransition, int) {
	if h == nil {
		return TransitionInvalid, -1
	}
	clean := normalizePath(path)
	normHash, ok := normalizeHash(hash)
	if clean == "" || clean == "." || !ok {
		return TransitionInvalid, -1
	}
	transition, priorIdx := h.Inspect(clean, normHash)
	switch transition {
	case TransitionFirstObservation:
		h.revisions[clean] = []string{normHash}
	case TransitionUnchanged:
		// Do not append duplicate consecutive hash
	case TransitionNovel, TransitionReversion:
		past := append(h.revisions[clean], normHash)
		if len(past) > h.capacity {
			past = past[len(past)-h.capacity:]
		}
		h.revisions[clean] = past
	}
	return transition, priorIdx
}

// GetHistory returns a copy of the recorded distinct revision hashes for path.
func (h *FileRevisionHistory) GetHistory(path string) []string {
	if h == nil {
		return nil
	}
	clean := normalizePath(path)
	if clean == "" || clean == "." {
		return nil
	}
	past := h.revisions[clean]
	if len(past) == 0 {
		return nil
	}
	cp := make([]string, len(past))
	copy(cp, past)
	return cp
}

// LatestHash returns the latest observed hash for path, if any.
func (h *FileRevisionHistory) LatestHash(path string) (string, bool) {
	if h == nil {
		return "", false
	}
	clean := normalizePath(path)
	if clean == "" || clean == "." {
		return "", false
	}
	past := h.revisions[clean]
	if len(past) == 0 {
		return "", false
	}
	return past[len(past)-1], true
}

// Clone creates an independent deep copy of FileRevisionHistory.
func (h *FileRevisionHistory) Clone() *FileRevisionHistory {
	if h == nil {
		return nil
	}
	cloned := NewFileRevisionHistory(h.capacity)
	for k, v := range h.revisions {
		cp := make([]string, len(v))
		copy(cp, v)
		cloned.revisions[k] = cp
	}
	return cloned
}

type fileRevisionHistoryJSON struct {
	Capacity  int                 `json:"capacity"`
	Revisions map[string][]string `json:"revisions"`
}

// MarshalJSON serializes FileRevisionHistory into JSON.
func (h *FileRevisionHistory) MarshalJSON() ([]byte, error) {
	if h == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(fileRevisionHistoryJSON{
		Capacity:  h.capacity,
		Revisions: h.revisions,
	})
}

// UnmarshalJSON deserializes FileRevisionHistory from JSON.
func (h *FileRevisionHistory) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var raw fileRevisionHistoryJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	h.capacity = raw.Capacity
	if h.capacity <= 0 {
		h.capacity = DefaultHistoryCapacity
	}
	h.revisions = make(map[string][]string, len(raw.Revisions))
	for k, v := range raw.Revisions {
		clean := normalizePath(k)
		if clean == "" {
			continue
		}
		cleanRevs := make([]string, 0, len(v))
		for _, hash := range v {
			if normHash, ok := normalizeHash(hash); ok {
				cleanRevs = append(cleanRevs, normHash)
			}
		}
		if len(cleanRevs) > h.capacity {
			cleanRevs = cleanRevs[len(cleanRevs)-h.capacity:]
		}
		if len(cleanRevs) > 0 {
			h.revisions[clean] = cleanRevs
		}
	}
	return nil
}

type VerificationExecution struct {
	Executed    bool     `json:"executed"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	HasExitCode bool     `json:"has_exit_code"`
	ExitCode    int      `json:"exit_code"`
	Output      string   `json:"output,omitempty"`
}

// TestExecutionSummary captures optional structured test runner diagnostics.
type TestExecutionSummary struct {
	RanTests          bool   `json:"ran_tests"`
	HasFailureCount   bool   `json:"has_failure_count"`
	FailingCount      int    `json:"failing_count"`
	HasPassedCount    bool   `json:"has_passed_count"`
	PassedCount       int    `json:"passed_count"`
	AssertionAdvanced bool   `json:"assertion_advanced"`
	FailedAssertion   string `json:"failed_assertion,omitempty"`
}

// SyntaxValidation captures whether language/file syntax checks were performed and their outcome.
type SyntaxValidation struct {
	Checked bool   `json:"checked"`
	Valid   bool   `json:"valid"`
	Details string `json:"details,omitempty"`
}

// TurnEvidence represents the neutral, observable facts produced during a single turn.
// It contains no runtime-specific types, and keeps unknown states distinguishable from false/zero.
type TurnEvidence struct {
	FilesVisited   []string              `json:"files_visited,omitempty"`
	FilesModified  map[string]string     `json:"files_modified,omitempty"`
	Discoveries    []string              `json:"discoveries,omitempty"`
	SymbolsVisited []string              `json:"symbols_visited,omitempty"`
	Verification   VerificationExecution `json:"verification,omitempty"`
	Tests          *TestExecutionSummary `json:"tests,omitempty"`
	Syntax         SyntaxValidation      `json:"syntax,omitempty"`
}

// ProgressAssessment summarizes the evaluator's findings and supporting facts for a turn.
type ProgressAssessment struct {
	Verdict            ProgressVerdict `json:"verdict"`
	Intent             StepIntent      `json:"intent"`
	Reason             string          `json:"reason"`
	OscillatingFiles   []string        `json:"oscillating_files,omitempty"`
	UnchangedFiles     []string        `json:"unchanged_files,omitempty"`
	NovelFiles         []string        `json:"novel_files,omitempty"`
	NovelVisitedFiles  []string        `json:"novel_visited_files,omitempty"`
	NovelSymbols       []string        `json:"novel_symbols,omitempty"`
	HasVerifiedAdvance bool            `json:"has_verified_advance"`
	DiagnosticFiles    []string        `json:"diagnostic_files,omitempty"`
	ResetStallStreak   bool            `json:"reset_stall_streak,omitempty"`
}

// StepEvaluationHistory maintains the multi-turn state needed to evaluate
// progress for a single step across consecutive turns.
type StepEvaluationHistory struct {
	Revisions           *FileRevisionHistory `json:"revisions,omitempty"`
	VisitedFiles        map[string]bool      `json:"visited_files,omitempty"`
	VisitedSymbols      map[string]bool      `json:"visited_symbols,omitempty"`
	KnownDiscoveries    map[string]bool      `json:"known_discoveries,omitempty"`
	PrevFailingTests    int                  `json:"prev_failing_tests"`
	HasPrevFailingTests bool                 `json:"has_prev_failing_tests"`
	PrevFailedAssertion string               `json:"prev_failed_assertion,omitempty"`
}

// NewStepEvaluationHistory initializes an empty history for a step.
func NewStepEvaluationHistory() *StepEvaluationHistory {
	return &StepEvaluationHistory{
		Revisions:           NewFileRevisionHistory(DefaultHistoryCapacity),
		VisitedFiles:        make(map[string]bool),
		VisitedSymbols:      make(map[string]bool),
		KnownDiscoveries:    make(map[string]bool),
		PrevFailingTests:    -1,
		HasPrevFailingTests: false,
	}
}

// Clone creates an independent deep copy of StepEvaluationHistory.
func (s *StepEvaluationHistory) Clone() *StepEvaluationHistory {
	if s == nil {
		return nil
	}
	cloned := &StepEvaluationHistory{
		Revisions:           s.Revisions.Clone(),
		VisitedFiles:        make(map[string]bool, len(s.VisitedFiles)),
		VisitedSymbols:      make(map[string]bool, len(s.VisitedSymbols)),
		KnownDiscoveries:    make(map[string]bool, len(s.KnownDiscoveries)),
		PrevFailingTests:    s.PrevFailingTests,
		HasPrevFailingTests: s.HasPrevFailingTests,
		PrevFailedAssertion: s.PrevFailedAssertion,
	}
	for k, v := range s.VisitedFiles {
		cloned.VisitedFiles[k] = v
	}
	for k, v := range s.VisitedSymbols {
		cloned.VisitedSymbols[k] = v
	}
	for k, v := range s.KnownDiscoveries {
		cloned.KnownDiscoveries[k] = v
	}
	return cloned
}

// UnmarshalJSON deserializes StepEvaluationHistory from JSON, guaranteeing non-nil maps and revision history.
func (s *StepEvaluationHistory) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	type stepEvalAlias StepEvaluationHistory
	var raw stepEvalAlias
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = StepEvaluationHistory(raw)
	if s.Revisions == nil {
		s.Revisions = NewFileRevisionHistory(DefaultHistoryCapacity)
	}
	if s.VisitedFiles == nil {
		s.VisitedFiles = make(map[string]bool)
	}
	if s.VisitedSymbols == nil {
		s.VisitedSymbols = make(map[string]bool)
	}
	if s.KnownDiscoveries == nil {
		s.KnownDiscoveries = make(map[string]bool)
	}
	return nil
}

// Apply commits the facts from TurnEvidence into history after turn evaluation.
// If targetFiles is supplied, only declared target file modifications are committed
// to revision history; unrelated file modifications are preserved in VisitedFiles
// for diagnostic history only.
func (s *StepEvaluationHistory) Apply(ev TurnEvidence, targetFiles ...[]string) {
	if s == nil {
		return
	}
	if s.Revisions == nil {
		s.Revisions = NewFileRevisionHistory(DefaultHistoryCapacity)
	}

	var targetSet map[string]struct{}
	hasTargetScope := false
	if len(targetFiles) > 0 {
		hasTargetScope = true
		if canonical, err := CanonicalizeTargetFiles(targetFiles[0]); err == nil && len(canonical) > 0 {
			targetSet = make(map[string]struct{}, len(canonical))
			for _, t := range canonical {
				targetSet[t] = struct{}{}
			}
		}
	}

	// 1. Files modified
	for path, hash := range ev.FilesModified {
		clean := normalizePath(path)
		if clean == "" {
			continue
		}
		if hasTargetScope {
			if targetSet != nil {
				if _, isTarget := targetSet[clean]; isTarget {
					s.Revisions.Observe(clean, hash)
				} else {
					// Unrelated file: preserved in VisitedFiles as diagnostic evidence
					s.VisitedFiles[clean] = true
				}
			} else {
				// No target files declared: modifications preserved as diagnostic evidence
				s.VisitedFiles[clean] = true
			}
		} else {
			// Legacy unconstrained
			s.Revisions.Observe(clean, hash)
		}
	}
	// 2. Files visited
	for _, path := range ev.FilesVisited {
		clean := normalizePath(path)
		if clean != "" {
			s.VisitedFiles[clean] = true
		}
	}
	// 3. Symbols visited
	for _, sym := range ev.SymbolsVisited {
		sym = strings.TrimSpace(sym)
		if sym != "" {
			s.VisitedSymbols[sym] = true
		}
	}
	// 4. Discoveries
	for _, disc := range ev.Discoveries {
		disc = strings.TrimSpace(disc)
		if disc != "" {
			s.KnownDiscoveries[disc] = true
		}
	}
	// 5. Test diagnostics
	if ev.Tests != nil && ev.Tests.RanTests {
		if ev.Tests.HasFailureCount {
			s.PrevFailingTests = ev.Tests.FailingCount
			s.HasPrevFailingTests = true
		}
		if ev.Tests.FailedAssertion != "" {
			s.PrevFailedAssertion = ev.Tests.FailedAssertion
		}
	} else if ev.Verification.Executed && ev.Verification.HasExitCode && ev.Verification.ExitCode == 0 {
		s.PrevFailingTests = 0
		s.HasPrevFailingTests = true
		s.PrevFailedAssertion = ""
	}
}

// EvaluateTurnProgress performs pure, deterministic evaluation of TurnEvidence against
// the active step's intent and history. It does not mutate history.
//
// Target Scoping:
// If targetFiles is supplied:
// - Declared target files are canonicalized. If any target is invalid, evaluation fails closed.
// - Modified files are partitioned into target modifications and unrelated modifications.
// - Only target modifications drive implementation progress, revision history, and oscillation.
// - Unrelated modifications are preserved in DiagnosticFiles.
// - If only unrelated files changed in an implementation step, evaluates as VerdictStalled.
// - If targetFiles is explicitly empty, implementation steps evaluate as VerdictStalled (missing target declarations).
// If targetFiles is omitted, unconstrained legacy evaluation applies.
func EvaluateTurnProgress(
	intent StepIntent,
	history *StepEvaluationHistory,
	evidence TurnEvidence,
	targetFiles ...[]string,
) ProgressAssessment {
	if history == nil {
		history = NewStepEvaluationHistory()
	}
	revs := history.Revisions
	if revs == nil {
		revs = NewFileRevisionHistory(DefaultHistoryCapacity)
	}

	var diagnosticFiles []string
	evalFilesModified := evidence.FilesModified

	if len(targetFiles) > 0 {
		targets := targetFiles[0]
		if len(targets) > 0 {
			canonicalTargets, err := CanonicalizeTargetFiles(targets)
			if err != nil {
				return ProgressAssessment{
					Verdict: VerdictStalled,
					Intent:  intent,
					Reason:  fmt.Sprintf("invalid declared target file: %v", err),
				}
			}
			targetMod, unrelatedMod, _ := PartitionModifiedFiles(evidence.FilesModified, canonicalTargets)
			evalFilesModified = targetMod

			if len(unrelatedMod) > 0 {
				diagnosticFiles = make([]string, 0, len(unrelatedMod))
				for p := range unrelatedMod {
					diagnosticFiles = append(diagnosticFiles, p)
				}
				sort.Strings(diagnosticFiles)
			}

			// If only unrelated files changed:
			if len(targetMod) == 0 && len(unrelatedMod) > 0 {
				if intent == IntentImplementation {
					return ProgressAssessment{
						Verdict:         VerdictStalled,
						Intent:          intent,
						Reason:          fmt.Sprintf("unrelated file modifications outside target scope (%s); no target files modified", strings.Join(diagnosticFiles, ", ")),
						DiagnosticFiles: diagnosticFiles,
					}
				}
			}
		} else {
			// targets slice was explicitly passed, but is empty:
			if len(evidence.FilesModified) > 0 {
				diagnosticFiles = make([]string, 0, len(evidence.FilesModified))
				for p := range evidence.FilesModified {
					diagnosticFiles = append(diagnosticFiles, p)
				}
				sort.Strings(diagnosticFiles)
			}
			evalFilesModified = nil // no target-scoped modifications

			if intent == IntentImplementation {
				return ProgressAssessment{
					Verdict:         VerdictStalled,
					Intent:          intent,
					Reason:          "missing target declarations: no target files declared for implementation step",
					DiagnosticFiles: diagnosticFiles,
				}
			}
		}
	}

	// 1. Check for completely empty evidence
	isEmptyEvidence := len(evidence.FilesVisited) == 0 &&
		len(evalFilesModified) == 0 &&
		len(diagnosticFiles) == 0 &&
		len(evidence.Discoveries) == 0 &&
		len(evidence.SymbolsVisited) == 0 &&
		!evidence.Verification.Executed &&
		(evidence.Tests == nil || !evidence.Tests.RanTests) &&
		!evidence.Syntax.Checked

	if isEmptyEvidence {
		return ProgressAssessment{
			Verdict: VerdictInconclusive,
			Intent:  intent,
			Reason:  "insufficient evidence: no observable actions recorded in turn",
		}
	}

	// 2. Classify file modifications against revision history
	var novelFiles []string
	var unchangedFiles []string
	var oscillatingFiles []string
	var invalidHashFiles []string

	modPaths := make([]string, 0, len(evalFilesModified))
	for p := range evalFilesModified {
		modPaths = append(modPaths, p)
	}
	sort.Strings(modPaths)

	for _, p := range modPaths {
		hash := evalFilesModified[p]
		clean := normalizePath(p)
		normHash, ok := normalizeHash(hash)
		if clean == "" || !ok {
			invalidHashFiles = append(invalidHashFiles, p)
			continue
		}
		transition, _ := revs.Inspect(clean, normHash)
		switch transition {
		case TransitionFirstObservation, TransitionNovel:
			novelFiles = append(novelFiles, clean)
		case TransitionUnchanged:
			unchangedFiles = append(unchangedFiles, clean)
		case TransitionReversion:
			oscillatingFiles = append(oscillatingFiles, clean)
		default:
			invalidHashFiles = append(invalidHashFiles, p)
		}
	}

	// 3. Classify visited files
	var novelVisitedFiles []string
	visitedSeen := make(map[string]bool)
	for _, p := range evidence.FilesVisited {
		clean := normalizePath(p)
		if clean != "" && !visitedSeen[clean] {
			visitedSeen[clean] = true
			if !history.VisitedFiles[clean] {
				novelVisitedFiles = append(novelVisitedFiles, clean)
			}
		}
	}
	sort.Strings(novelVisitedFiles)

	// 4. Classify symbols visited
	var novelSymbols []string
	symSeen := make(map[string]bool)
	for _, s := range evidence.SymbolsVisited {
		s = strings.TrimSpace(s)
		if s != "" && !symSeen[s] {
			symSeen[s] = true
			if !history.VisitedSymbols[s] {
				novelSymbols = append(novelSymbols, s)
			}
		}
	}
	sort.Strings(novelSymbols)

	// 5. Classify discoveries
	var novelDiscoveries []string
	discSeen := make(map[string]bool)
	for _, d := range evidence.Discoveries {
		d = strings.TrimSpace(d)
		if d != "" && !discSeen[d] {
			discSeen[d] = true
			if !history.KnownDiscoveries[d] {
				novelDiscoveries = append(novelDiscoveries, d)
			}
		}
	}

	// 6. Classify test diagnostics & verification
	verifRan := evidence.Verification.Executed
	verifPassed := verifRan && evidence.Verification.HasExitCode && evidence.Verification.ExitCode == 0
	verifFailed := verifRan && evidence.Verification.HasExitCode && evidence.Verification.ExitCode != 0
	verifExitUnknown := verifRan && !evidence.Verification.HasExitCode

	testsRan := evidence.Tests != nil && evidence.Tests.RanTests
	testReduction := false
	testRegression := false
	testSameCount := false
	assertionAdvanced := false

	if testsRan {
		if evidence.Tests.AssertionAdvanced {
			assertionAdvanced = true
		}
		if evidence.Tests.HasFailureCount {
			if history.HasPrevFailingTests {
				if evidence.Tests.FailingCount < history.PrevFailingTests {
					testReduction = true
				} else if evidence.Tests.FailingCount > history.PrevFailingTests {
					testRegression = true
				} else {
					testSameCount = true
				}
			} else {
				if evidence.Tests.FailingCount == 0 {
					testReduction = true
				}
			}
		}
	}

	hasVerifiedAdvance := verifPassed || testReduction || assertionAdvanced

	assessment := ProgressAssessment{
		Intent:             intent,
		OscillatingFiles:   oscillatingFiles,
		UnchangedFiles:     unchangedFiles,
		NovelFiles:         novelFiles,
		NovelVisitedFiles:  novelVisitedFiles,
		NovelSymbols:       novelSymbols,
		HasVerifiedAdvance: hasVerifiedAdvance,
		DiagnosticFiles:    diagnosticFiles,
	}

	// 7. Intent-specific rules
	switch intent {
	case IntentResearch:
		if len(novelDiscoveries) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("recorded %d new discovery/discoveries", len(novelDiscoveries))
			return assessment
		}
		if len(novelVisitedFiles) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("visited %d novel file(s)", len(novelVisitedFiles))
			return assessment
		}
		if len(novelSymbols) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("discovered %d novel symbol(s)", len(novelSymbols))
			return assessment
		}
		// Visited files present, but all were previously visited
		if len(evidence.FilesVisited) > 0 {
			assessment.Verdict = VerdictStalled
			assessment.Reason = "re-visited already inspected file(s) without new discoveries"
			return assessment
		}
		if len(evidence.Discoveries) > 0 {
			assessment.Verdict = VerdictStalled
			assessment.Reason = "repeated previously recorded discoveries without new insights"
			return assessment
		}
		assessment.Verdict = VerdictStalled
		assessment.Reason = "no novel files, symbols, or discoveries in research step"
		return assessment

	case IntentImplementation:
		// Syntax verification failure takes precedence
		if evidence.Syntax.Checked && !evidence.Syntax.Valid {
			assessment.Verdict = VerdictStalled
			if evidence.Syntax.Details != "" {
				assessment.Reason = fmt.Sprintf("modified files contain syntax errors: %s", evidence.Syntax.Details)
			} else {
				assessment.Reason = "modified files contain syntax errors"
			}
			return assessment
		}

		// Handle file reversions (oscillations)
		if len(oscillatingFiles) > 0 {
			if hasVerifiedAdvance {
				// Independently verified improvement overrides superficial oscillation
				assessment.Verdict = VerdictProgress
				assessment.Reason = fmt.Sprintf("verified improvement achieved despite file reversion in %s", strings.Join(oscillatingFiles, ", "))
				return assessment
			}
			if len(novelFiles) == 0 {
				assessment.Verdict = VerdictOscillating
				assessment.Reason = fmt.Sprintf("reverted file(s) to previous revision without verified improvement: %s", strings.Join(oscillatingFiles, ", "))
				return assessment
			}
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("applied novel modifications to %s (with reversion in %s)", strings.Join(novelFiles, ", "), strings.Join(oscillatingFiles, ", "))
			return assessment
		}

		// Novel file modifications
		if len(novelFiles) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("applied novel content modification to %d file(s)", len(novelFiles))
			return assessment
		}

		// Unchanged file modifications (written with identical content)
		if len(unchangedFiles) > 0 {
			assessment.Verdict = VerdictStalled
			assessment.Reason = fmt.Sprintf("file(s) modified with unchanged content: %s", strings.Join(unchangedFiles, ", "))
			return assessment
		}

		// Invalid or missing hashes
		if len(invalidHashFiles) > 0 {
			assessment.Verdict = VerdictStalled
			assessment.Reason = fmt.Sprintf("modified file(s) have missing or invalid hashes: %s", strings.Join(invalidHashFiles, ", "))
			return assessment
		}

		// No files modified at all
		if hasVerifiedAdvance {
			assessment.Verdict = VerdictProgress
			assessment.Reason = "verified diagnostic advance without file modifications"
			return assessment
		}
		assessment.Verdict = VerdictStalled
		assessment.Reason = "no file modifications in implementation step"
		return assessment

	case IntentDebugging:
		// Check for oscillation overriding first
		if len(oscillatingFiles) > 0 && len(novelFiles) == 0 {
			if hasVerifiedAdvance {
				assessment.Verdict = VerdictProgress
				if testReduction {
					assessment.Reason = fmt.Sprintf("reduced failing tests from %d to %d (overriding file reversion in %s)", history.PrevFailingTests, evidence.Tests.FailingCount, strings.Join(oscillatingFiles, ", "))
				} else if assertionAdvanced {
					assessment.Reason = fmt.Sprintf("advanced past previous assertion failure (overriding file reversion in %s)", strings.Join(oscillatingFiles, ", "))
				} else {
					assessment.Reason = fmt.Sprintf("verification passed (overriding file reversion in %s)", strings.Join(oscillatingFiles, ", "))
				}
				return assessment
			}
			assessment.Verdict = VerdictOscillating
			assessment.Reason = fmt.Sprintf("reverted file(s) without test improvement: %s", strings.Join(oscillatingFiles, ", "))
			return assessment
		}

		// Verified advances
		if verifPassed {
			assessment.Verdict = VerdictProgress
			assessment.Reason = "verification command succeeded with exit code 0"
			return assessment
		}
		if testReduction {
			assessment.Verdict = VerdictProgress
			if history.HasPrevFailingTests {
				assessment.Reason = fmt.Sprintf("reduced failing test count from %d to %d", history.PrevFailingTests, evidence.Tests.FailingCount)
			} else {
				assessment.Reason = "tests passed cleanly (0 failing tests)"
			}
			return assessment
		}
		if assertionAdvanced {
			assessment.Verdict = VerdictProgress
			assessment.Reason = "advanced past previous failing assertion"
			return assessment
		}
		if testRegression {
			assessment.Verdict = VerdictStalled
			assessment.Reason = fmt.Sprintf("failing test count increased from %d to %d", history.PrevFailingTests, evidence.Tests.FailingCount)
			return assessment
		}
		if testSameCount {
			if len(novelFiles) == 0 {
				assessment.Verdict = VerdictStalled
				assessment.Reason = fmt.Sprintf("re-ran tests without code changes; failure count unchanged (%d)", evidence.Tests.FailingCount)
			} else {
				assessment.Verdict = VerdictStalled
				assessment.Reason = fmt.Sprintf("test failure count unchanged (%d) despite code modifications", evidence.Tests.FailingCount)
			}
			return assessment
		}

		// Tests ran, but HasFailureCount == false
		if testsRan && !evidence.Tests.HasFailureCount {
			if verifFailed {
				if len(novelFiles) == 0 {
					assessment.Verdict = VerdictStalled
					assessment.Reason = "verification command failed with no code modifications"
				} else {
					assessment.Verdict = VerdictInconclusive
					assessment.Reason = "verification failed with unknown test failure count; code was modified"
				}
				return assessment
			}
			assessment.Verdict = VerdictInconclusive
			assessment.Reason = "test execution produced inconclusive results (failure count unknown)"
			return assessment
		}

		// No tests ran during this debugging turn: check for diagnostic investigation
		if len(novelDiscoveries) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("debugging investigation: recorded %d new discovery/discoveries", len(novelDiscoveries))
			return assessment
		}
		if len(novelVisitedFiles) > 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = fmt.Sprintf("debugging investigation: inspected %d novel diagnostic file(s)", len(novelVisitedFiles))
			return assessment
		}
		if len(novelFiles) > 0 {
			assessment.Verdict = VerdictInconclusive
			assessment.Reason = "modified code during debugging without running tests"
			return assessment
		}
		if verifExitUnknown {
			assessment.Verdict = VerdictInconclusive
			assessment.Reason = "verification command ran without returning an exit code"
			return assessment
		}

		assessment.Verdict = VerdictStalled
		assessment.Reason = "no diagnostic progress, code modifications, or test executions in debugging step"
		return assessment

	case IntentVerification:
		if verifRan {
			if evidence.Verification.HasExitCode {
				if evidence.Verification.ExitCode == 0 {
					assessment.Verdict = VerdictProgress
					assessment.Reason = fmt.Sprintf("verification command %q succeeded with exit code 0", evidence.Verification.Command)
				} else {
					assessment.Verdict = VerdictStalled
					assessment.Reason = fmt.Sprintf("verification command %q failed with exit code %d", evidence.Verification.Command, evidence.Verification.ExitCode)
				}
			} else {
				assessment.Verdict = VerdictInconclusive
				assessment.Reason = fmt.Sprintf("verification command %q executed but produced no exit code", evidence.Verification.Command)
			}
			return assessment
		}

		if testsRan && evidence.Tests.HasFailureCount && evidence.Tests.FailingCount == 0 {
			assessment.Verdict = VerdictProgress
			assessment.Reason = "test runner reported 0 failing tests"
			return assessment
		}

		assessment.Verdict = VerdictStalled
		assessment.Reason = "no verification command executed in verification step"
		return assessment

	default:
		assessment.Verdict = VerdictInconclusive
		assessment.Reason = fmt.Sprintf("unknown or unsupported step intent: %q", intent)
		return assessment
	}
}

package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"forcefield/internal/providers"
	"forcefield/internal/task"
	"forcefield/internal/tools/filesystem"
)

// DefaultMaxEvidenceOutputBytes bounds output captured in verification evidence (64 KiB).
const DefaultMaxEvidenceOutputBytes = 64 * 1024

// EvidenceExtractor converts executed tool calls and results into verifiable task.TurnEvidence.
type EvidenceExtractor struct {
	workspaceDir   string
	maxOutputBytes int
}

// NewEvidenceExtractor creates an extractor configured for the given workspace.
func NewEvidenceExtractor(workspaceDir string) *EvidenceExtractor {
	return &EvidenceExtractor{
		workspaceDir:   workspaceDir,
		maxOutputBytes: DefaultMaxEvidenceOutputBytes,
	}
}

// normalizeWorkspacePath converts a path to a clean, canonical workspace-relative
// forward-slash representation matching task.EvaluateTurnProgress normalization.
func (e *EvidenceExtractor) normalizeWorkspacePath(path string) string {
	raw := strings.TrimSpace(path)
	if raw == "" || raw == "." || raw == "/" {
		return ""
	}
	// Convert Windows backslashes to forward slashes first
	raw = strings.ReplaceAll(raw, "\\", "/")

	// If absolute path or starts with workspaceDir, make relative
	if e.workspaceDir != "" {
		wsSlash := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(e.workspaceDir, "\\", "/")))
		rawClean := filepath.ToSlash(filepath.Clean(raw))
		if strings.HasPrefix(strings.ToLower(rawClean), strings.ToLower(wsSlash)) {
			raw = strings.TrimPrefix(rawClean[len(wsSlash):], "/")
		}
	}

	clean := filepath.ToSlash(filepath.Clean(raw))
	clean = strings.TrimPrefix(clean, "./")
	if clean == "." || clean == "/" || clean == "" {
		return ""
	}
	return clean
}

// normalizeWorkspaceDirPath converts a directory path to a clean, canonical workspace-relative
// representation where the workspace root is represented consistently as ".".
func (e *EvidenceExtractor) normalizeWorkspaceDirPath(path string) string {
	raw := strings.TrimSpace(path)
	if raw == "" || raw == "." || raw == "/" {
		return "."
	}
	raw = strings.ReplaceAll(raw, "\\", "/")

	if e.workspaceDir != "" {
		wsSlash := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(e.workspaceDir, "\\", "/")))
		rawClean := filepath.ToSlash(filepath.Clean(raw))
		if strings.EqualFold(rawClean, wsSlash) {
			return "."
		}
		if strings.HasPrefix(strings.ToLower(rawClean), strings.ToLower(wsSlash)+"/") {
			raw = strings.TrimPrefix(rawClean[len(wsSlash):], "/")
		} else if filepath.IsAbs(raw) {
			return ""
		}
	} else if filepath.IsAbs(raw) {
		return ""
	}

	clean := filepath.ToSlash(filepath.Clean(raw))
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimSuffix(clean, "/")
	if clean == "" || clean == "." || clean == "/" {
		return "."
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

// validateDiscoveryAgainstObservations validates a model-authored discovery string from
// update_task_state against independently recorded tool observations from this turn (e.g.
// an observed path visited or modified, a discovered symbol/match, or an executed verification command).
// Returns the trimmed discovery and true if grounded, or empty and false if unverified.
func validateDiscoveryAgainstObservations(
	discovery string,
	visitedPaths map[string]struct{},
	modifiedPaths map[string]string,
	symbols map[string]struct{},
	verification task.VerificationExecution,
) (string, bool) {
	d := strings.TrimSpace(discovery)
	if d == "" {
		return "", false
	}
	dLower := strings.ToLower(d)
	for p := range visitedPaths {
		if p != "." && strings.Contains(dLower, strings.ToLower(p)) {
			return d, true
		}
	}
	for p := range modifiedPaths {
		if strings.Contains(dLower, strings.ToLower(p)) {
			return d, true
		}
	}
	for s := range symbols {
		// If symbol is path:line, check if discovery mentions the path or symbol
		symPart := s
		if colonIdx := strings.Index(s, ":"); colonIdx != -1 {
			symPart = s[:colonIdx]
		}
		if symPart != "." && strings.Contains(dLower, strings.ToLower(symPart)) {
			return d, true
		}
	}
	if verification.Executed && verification.Command != "" && strings.Contains(dLower, strings.ToLower(verification.Command)) {
		return d, true
	}
	return "", false
}

// resolveWorkspacePath returns the absolute path within the workspace for disk lookups.
func (e *EvidenceExtractor) resolveWorkspacePath(relPath string) string {
	if filepath.IsAbs(relPath) {
		return relPath
	}
	if e.workspaceDir != "" {
		return filepath.Join(e.workspaceDir, filepath.FromSlash(relPath))
	}
	return filepath.FromSlash(relPath)
}

// sha256Hex returns the 64-character lowercase hex SHA-256 digest of data.
func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// fileSHA256 computes the SHA-256 hash of a file on disk, bounded to 10 MiB.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.IsDir() || fi.Size() > 10*1024*1024 {
		return "", fmt.Errorf("file unsuitable for hash: %w", err)
	}

	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, 10*1024*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractSyntaxDetails extracts the first line of syntax validation error details.
func extractSyntaxDetails(content string) string {
	idx := strings.Index(content, "syntax validation failed:")
	if idx == -1 {
		return content
	}
	details := strings.TrimSpace(content[idx+len("syntax validation failed:"):])
	if newlineIdx := strings.Index(details, "\n"); newlineIdx != -1 {
		details = strings.TrimSpace(details[:newlineIdx])
	}
	return details
}

var testRunnerPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bgo\s+test\b`),
	regexp.MustCompile(`(?i)\b(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?test\b`),
	regexp.MustCompile(`(?i)\b(?:pytest|python\s+-m\s+unittest|python\s+-m\s+pytest)\b`),
	regexp.MustCompile(`(?i)\bcargo\s+test\b`),
	regexp.MustCompile(`(?i)\bmake\s+test\b`),
	regexp.MustCompile(`(?i)\bvitest\b`),
	regexp.MustCompile(`(?i)\bjest\b`),
}

func isTestRunnerCommand(cmd string) bool {
	for _, p := range testRunnerPatterns {
		if p.MatchString(cmd) {
			return true
		}
	}
	return false
}

var goFailRegex = regexp.MustCompile(`(?m)^--- FAIL:\s*([^\s]+)`)
var pytestFailureRegex = regexp.MustCompile(`(?i)(\d+)\s+failed`)
var pytestPassedRegex = regexp.MustCompile(`(?i)(\d+)\s+passed`)

func parseTestSummary(cmd, stdout, stderr string, exitCode int, hasExitCode bool) *task.TestExecutionSummary {
	if !isTestRunnerCommand(cmd) {
		return nil
	}
	combined := stdout + "\n" + stderr

	// Try Go test output first
	if strings.Contains(cmd, "go test") || strings.Contains(combined, "--- FAIL:") || strings.Contains(combined, "PASS\n") || strings.Contains(combined, "ok  \t") {
		return parseGoTestSummary(combined, exitCode, hasExitCode)
	}

	// Try pytest / python unittest output
	if strings.Contains(cmd, "pytest") || strings.Contains(cmd, "unittest") || strings.Contains(combined, "failed, ") || strings.Contains(combined, "passed in ") {
		return parsePytestSummary(combined, exitCode, hasExitCode)
	}

	// Generic test runner fallback: output format is not specifically recognized,
	// so failure counts remain unknown regardless of exit code (never infer zero failures).
	return &task.TestExecutionSummary{
		RanTests:        true,
		HasFailureCount: false,
	}
}

func parseGoTestSummary(output string, exitCode int, hasExitCode bool) *task.TestExecutionSummary {
	// If output was truncated, test count is incomplete and cannot be known
	if strings.Contains(output, "[output truncated:") {
		return &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: false,
		}
	}

	// Check for build / compile failure:
	if strings.Contains(output, "[build failed]") || strings.Contains(output, "# ") && strings.Contains(output, ": undefined:") {
		return &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: false,
		}
	}

	failMatches := goFailRegex.FindAllStringSubmatch(output, -1)
	if len(failMatches) > 0 {
		return &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: true,
			FailingCount:    len(failMatches),
		}
	}

	// Explicit recognized passing output required
	if hasExitCode && exitCode == 0 {
		if strings.Contains(output, "PASS") || strings.Contains(output, "ok  \t") || strings.Contains(output, "ok\t") {
			return &task.TestExecutionSummary{
				RanTests:        true,
				HasFailureCount: true,
				FailingCount:    0,
			}
		}
	}

	// Non-zero exit or unparsed output: failure count remains unknown
	return &task.TestExecutionSummary{
		RanTests:        true,
		HasFailureCount: false,
	}
}

func parsePytestSummary(output string, exitCode int, hasExitCode bool) *task.TestExecutionSummary {
	// If output was truncated, counts are incomplete and cannot be verified
	if strings.Contains(output, "[output truncated:") {
		return &task.TestExecutionSummary{
			RanTests:        true,
			HasFailureCount: false,
		}
	}

	if m := pytestFailureRegex.FindStringSubmatch(output); len(m) > 1 {
		if count, err := strconv.Atoi(m[1]); err == nil {
			return &task.TestExecutionSummary{
				RanTests:        true,
				HasFailureCount: true,
				FailingCount:    count,
			}
		}
	}

	// Pytest requires explicit recognized passing pattern (e.g. "5 passed")
	if hasExitCode && exitCode == 0 {
		if pytestPassedRegex.MatchString(output) || strings.Contains(output, "passed in ") {
			return &task.TestExecutionSummary{
				RanTests:        true,
				HasFailureCount: true,
				FailingCount:    0,
			}
		}
	}

	// Missing or unrecognized output format: failure count remains unknown
	return &task.TestExecutionSummary{
		RanTests:        true,
		HasFailureCount: false,
	}
}

func buildBoundedOutput(stdout, stderr string, maxBytes int) string {
	combined := stdout
	if stderr != "" {
		if combined == "" {
			combined = "stderr:\n" + stderr
		} else {
			combined = combined + "\nstderr:\n" + stderr
		}
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxEvidenceOutputBytes
	}
	if len(combined) > maxBytes {
		truncMsg := fmt.Sprintf("\n[output truncated: %d bytes exceeded %d byte bound]", len(combined), maxBytes)
		headLen := maxBytes - len(truncMsg)
		if headLen < 0 {
			headLen = 0
		}
		combined = combined[:headLen] + truncMsg
	}
	return combined
}

// ExtractTurnEvidence converts executed tool calls and results into verifiable task.TurnEvidence.
func (e *EvidenceExtractor) ExtractTurnEvidence(
	calls []providers.ToolCall,
	results []ToolResult,
) task.TurnEvidence {
	visitedMap := make(map[string]struct{})
	modifiedMap := make(map[string]string)
	symbolsMap := make(map[string]struct{})
	discoveriesMap := make(map[string]struct{})
	var pendingDiscoveries []string
	var syntaxVal task.SyntaxValidation
	var verification task.VerificationExecution
	var testSummary *task.TestExecutionSummary

	processedIDs := make(map[string]bool)

	count := len(calls)
	if len(results) < count {
		count = len(results)
	}

	for i := 0; i < count; i++ {
		call := calls[i]
		res := results[i]

		if call.ID != "" {
			if processedIDs[call.ID] {
				continue
			}
			processedIDs[call.ID] = true
		}

		switch call.Name {
		case "list_files":
			if res.Success && !res.IsError {
				path, _ := call.Arguments["path"].(string)
				dir := e.normalizeWorkspaceDirPath(path)
				if dir != "" && !filesystem.IsSensitivePath(dir) {
					visitedMap[dir] = struct{}{}
				}
			}

		case "read_file":
			if res.Success && !res.IsError {
				if path, ok := call.Arguments["path"].(string); ok {
					clean := e.normalizeWorkspacePath(path)
					if clean != "" {
						visitedMap[clean] = struct{}{}
					}
				}
			}

		case "search_code":
			if res.Success && !res.IsError {
				content := res.Content
				if strings.Contains(content, "no matches for ") || strings.TrimSpace(content) == "" {
					continue
				}
				for _, line := range strings.Split(content, "\n") {
					line = strings.TrimSpace(line)
					if line == "" || strings.HasPrefix(line, "[") {
						continue
					}
					// Parse match row formats:
					// path:line:col: text
					// path:line: text
					// or path alone
					parts := strings.SplitN(line, ":", 4)
					if len(parts) >= 3 {
						filePath := parts[0]
						lineNum := parts[1]
						if _, err := strconv.Atoi(lineNum); err == nil {
							cleanPath := e.normalizeWorkspacePath(filePath)
							if cleanPath != "" && !filesystem.IsSensitivePath(cleanPath) {
								// Record structured match occurrence (path:line) as symbol evidence.
								// Note: search_code does not mark files as visited in visitedMap;
								// actual file visits occur when read_file is invoked on the match,
								// preserving novel exploration when inspecting search results.
								symbolsMap[fmt.Sprintf("%s:%s", cleanPath, lineNum)] = struct{}{}
							}
						}
					} else {
						cleanPath := e.normalizeWorkspacePath(line)
						if cleanPath != "" && !filesystem.IsSensitivePath(cleanPath) {
							symbolsMap[cleanPath] = struct{}{}
						}
					}
				}
			}

		case "update_task_state":
			// update_task_state receives model-authored text. Under Babbage trust rules,
			// model-authored discovery strings are never automatically trusted as verified evidence.
			// Only discoveries validated against independently recorded tool observations (e.g. an
			// observed path visited or modified by another verified tool call in the same turn) may
			// be counted. Unverified discovery claims from update_task_state are discarded.
			if res.Success && !res.IsError {
				if dRaw, ok := call.Arguments["discovery"].(string); ok {
					d := strings.TrimSpace(dRaw)
					if d != "" {
						pendingDiscoveries = append(pendingDiscoveries, d)
					}
				}
			}

		case "write_file":
			if res.Success && !res.IsError {
				path, _ := call.Arguments["path"].(string)
				clean := e.normalizeWorkspacePath(path)
				if clean != "" {
					// Rule 8: Do not read sensitive file contents merely to generate evidence.
					if !filesystem.IsSensitivePath(clean) {
						absPath := e.resolveWorkspacePath(clean)
						if hash, err := fileSHA256(absPath); err == nil {
							modifiedMap[clean] = hash
						}
					}
				}
			}

		case "edit_file":
			path, _ := call.Arguments["path"].(string)
			clean := e.normalizeWorkspacePath(path)

			// Check syntax validation signal
			if res.IsError && strings.Contains(res.Content, "syntax validation failed:") {
				syntaxVal = task.SyntaxValidation{
					Checked: true,
					Valid:   false,
					Details: extractSyntaxDetails(res.Content),
				}
			} else if res.Success && !res.IsError {
				if clean != "" {
					ext := strings.ToLower(filepath.Ext(clean))
					if ext == ".go" {
						syntaxVal = task.SyntaxValidation{
							Checked: true,
							Valid:   true,
						}
					}
					// Rule 8: Do not read sensitive file contents merely to generate evidence.
					if !filesystem.IsSensitivePath(clean) {
						absPath := e.resolveWorkspacePath(clean)
						if hash, err := fileSHA256(absPath); err == nil {
							modifiedMap[clean] = hash
						}
					}
				}
			}

		case "shell":
			cmd, _ := call.Arguments["command"].(string)
			if !isTestRunnerCommand(cmd) {
				continue
			}

			hasExit := res.HasExitCode && !res.ExecutionFailure
			exitCode := res.ExitCode
			if !hasExit {
				if res.HasExitCode && res.ExitCode != 0 {
					exitCode = res.ExitCode
				} else {
					exitCode = -1
				}
			}

			verification = task.VerificationExecution{
				Executed:    true,
				Command:     cmd,
				Args:        strings.Fields(cmd),
				HasExitCode: hasExit,
				ExitCode:    exitCode,
				Output:      buildBoundedOutput(res.Stdout, res.Stderr, e.maxOutputBytes),
			}

			// Structured test result parsing
			testSummary = parseTestSummary(cmd, res.Stdout, res.Stderr, exitCode, hasExit)
		}
	}

	// Validate pending discoveries against independently verified observations from this turn
	for _, d := range pendingDiscoveries {
		if validated, ok := validateDiscoveryAgainstObservations(d, visitedMap, modifiedMap, symbolsMap, verification); ok {
			discoveriesMap[validated] = struct{}{}
		}
	}

	// Sort visited files for deterministic ordering
	visitedFiles := make([]string, 0, len(visitedMap))
	for p := range visitedMap {
		visitedFiles = append(visitedFiles, p)
	}
	sort.Strings(visitedFiles)

	symbolsVisited := make([]string, 0, len(symbolsMap))
	for s := range symbolsMap {
		symbolsVisited = append(symbolsVisited, s)
	}
	sort.Strings(symbolsVisited)

	discoveries := make([]string, 0, len(discoveriesMap))
	for d := range discoveriesMap {
		discoveries = append(discoveries, d)
	}
	sort.Strings(discoveries)

	return task.TurnEvidence{
		FilesVisited:   visitedFiles,
		FilesModified:  modifiedMap,
		Discoveries:    discoveries,
		SymbolsVisited: symbolsVisited,
		Verification:   verification,
		Tests:          testSummary,
		Syntax:         syntaxVal,
	}
}

// ExtractTurnEvidence is a package-level helper that extracts TurnEvidence using
// a standard EvidenceExtractor.
func ExtractTurnEvidence(workspaceDir string, calls []providers.ToolCall, results []ToolResult) task.TurnEvidence {
	extractor := NewEvidenceExtractor(workspaceDir)
	return extractor.ExtractTurnEvidence(calls, results)
}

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
		case "read_file":
			if res.Success && !res.IsError {
				if path, ok := call.Arguments["path"].(string); ok {
					clean := e.normalizeWorkspacePath(path)
					if clean != "" {
						visitedMap[clean] = struct{}{}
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

	// Sort visited files for deterministic ordering
	visitedFiles := make([]string, 0, len(visitedMap))
	for p := range visitedMap {
		visitedFiles = append(visitedFiles, p)
	}
	sort.Strings(visitedFiles)

	return task.TurnEvidence{
		FilesVisited:  visitedFiles,
		FilesModified: modifiedMap,
		Verification:  verification,
		Tests:         testSummary,
		Syntax:        syntaxVal,
		// Discoveries and SymbolsVisited intentionally left empty/unknown
		// as no runtime tool currently provides structured, trustworthy observations.
	}
}

// ExtractTurnEvidence is a package-level helper that extracts TurnEvidence using
// a standard EvidenceExtractor.
func ExtractTurnEvidence(workspaceDir string, calls []providers.ToolCall, results []ToolResult) task.TurnEvidence {
	extractor := NewEvidenceExtractor(workspaceDir)
	return extractor.ExtractTurnEvidence(calls, results)
}

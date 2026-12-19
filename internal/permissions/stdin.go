package permissions

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"forcefield/internal/redact"
)

// StdinAsker prompts the user on a plain terminal - the default
// interactive experience for "ff run" and any other non-TUI entry point.
// It blocks the calling goroutine until an answer arrives on In, honoring
// ctx cancellation only between reads (a blocked terminal read can't be
// interrupted short of closing In).
type StdinAsker struct {
	In  io.Reader
	Out io.Writer
}

// NewStdinAsker returns an asker using the process stdin and stdout.
func NewStdinAsker() *StdinAsker {
	return &StdinAsker{In: os.Stdin, Out: os.Stdout}
}

func (a *StdinAsker) Ask(ctx context.Context, req Request) (Prompt, error) {
	if err := ctx.Err(); err != nil {
		return PromptDenyOnce, err
	}

	out := a.Out
	if out == nil {
		out = os.Stdout
	}
	in := a.In
	if in == nil {
		in = os.Stdin
	}

	args, err := json.MarshalIndent(req.Arguments, "", "  ")
	if err != nil {
		args = []byte("{}")
	}

	// Scrub before printing: arguments can carry credentials (notably
	// shell env objects), and this prompt writes to stdout where it may
	// be captured by logs or pipes. Display only; the approval decision
	// itself is unaffected.
	fmt.Fprintf(out, "\nTool wants permission\n\nTool:\n%s\n\nArguments:\n%s\n", req.Tool, redact.Scrub(string(args)))
	if req.ResolvedPath != "" {
		fmt.Fprintf(out, "\nResolved path:\n%s\n", redact.Scrub(req.ResolvedPath))
	}

	// Child-agent attribution: a delegated child's ask shows the chain
	// that led there (root first) so the operator is never left guessing
	// who is asking. Top-level asks carry no Origin and print nothing
	// extra.
	if req.Origin != nil {
		display := req.Origin.Agent
		if req.Origin.Chain != "" {
			display = req.Origin.Chain
		}
		fmt.Fprintf(out, "\nRequested by child agent: %s\n", display)
	}

	// Execution facts come from the executor itself, so the prompt can
	// never claim more isolation than exists. When absent (tools without
	// an execution story), nothing extra is printed — except MCP tools,
	// which are explicitly labelled unsandboxed since no executor
	// covers them at all.
	if req.Execution != nil {
		fmt.Fprintf(out, "\n%s\n", strings.Join(req.Execution.SummaryLines(), "\n"))
	} else if note := MCPUnsandboxedNotice(req.Tool); note != "" {
		fmt.Fprintf(out, "\n%s\n", note)
	}

	fmt.Fprint(out, "\nAllow?\n\n(y) Yes\n(n) No\n(a) Always allow this tool\n(d) Always deny this tool\n\n> ")

	// Read on a dedicated goroutine so ctx cancellation (Ctrl+C during
	// "ff run") unblocks the prompt: a blocked terminal read cannot be
	// interrupted directly. One reader owns the buffered stream for the
	// whole prompt so multi-line piped input is never lost to over-reads.
	// The reader parks after Ask returns (answer, EOF, or cancel) and
	// exits on EOF or process end; at most one parks per prompt.
	type lineResult struct {
		line string
		err  error
	}
	lines := make(chan lineResult)
	parked := make(chan struct{})
	defer close(parked)
	reader := bufio.NewReader(in)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			select {
			case lines <- lineResult{line: line, err: err}:
			case <-parked:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return PromptDenyOnce, ctx.Err()
		case res := <-lines:
			line, err := res.line, res.err
			answer := strings.ToLower(strings.TrimSpace(line))

			switch answer {
			case "y", "yes":
				return PromptAllowOnce, nil
			case "n", "no":
				return PromptDenyOnce, nil
			case "a", "always":
				return PromptAlwaysAllow, nil
			case "d", "deny":
				return PromptAlwaysDeny, nil
			}

			if err != nil {
				// EOF or read failure with no usable answer: fail closed.
				return PromptDenyOnce, fmt.Errorf("permissions: read answer: %w", err)
			}

			if err := ctx.Err(); err != nil {
				return PromptDenyOnce, err
			}
			fmt.Fprint(out, "please enter y, n, a, or d: ")
		}
	}
}

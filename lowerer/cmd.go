package lowerer

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/smashweaver/norm/norm"
)

// CmdLowerer implements norm.Lowerer by invoking an external command,
// writing the structured lowering prompt to stdin, and reading Go source
// from stdout.
type CmdLowerer struct {
	command string
}

// NewCmdLowerer constructs a CmdLowerer for the supplied command string.
func NewCmdLowerer(command string) *CmdLowerer {
	return &CmdLowerer{command: strings.TrimSpace(command)}
}

// Lower executes the configured command with the structured prompt on stdin
// and returns the Go source written to stdout (extracting fenced blocks if present).
func (c *CmdLowerer) Lower(ctx context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
	if c.command == "" {
		return norm.LowerResult{}, fmt.Errorf("lowerer command is empty")
	}

	args, err := splitCommand(c.command)
	if err != nil {
		return norm.LowerResult{}, fmt.Errorf("parse lowerer command: %w", err)
	}
	if len(args) == 0 {
		return norm.LowerResult{}, fmt.Errorf("lowerer command is empty")
	}

	prompt := buildPrompt(ctx, req)

	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(prompt)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return norm.LowerResult{}, fmt.Errorf("lowerer command canceled: %w", ctxErr)
		}
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return norm.LowerResult{}, fmt.Errorf("lowerer command failed: %w: %s", err, errText)
		}
		return norm.LowerResult{}, fmt.Errorf("lowerer command failed: %w", err)
	}

	out := stdout.String()
	if strings.TrimSpace(out) == "" {
		return norm.LowerResult{}, fmt.Errorf("lowerer command produced empty stdout")
	}

	storeGo, procSQL := extractPairedSource(out, req.Capabilities.SupportsStoredFunctions)
	return norm.LowerResult{
		StoreGo: storeGo,
		ProcSQL: procSQL,
		Model:   args[0],
	}, nil
}

// splitCommand splits a command string on ASCII whitespace while honoring
// single quotes, double quotes, and backslash escapes outside single quotes.
func splitCommand(s string) ([]string, error) {
	var (
		args     []string
		cur      strings.Builder
		inSingle bool
		inDouble bool
		escaped  bool
		inToken  bool
	)

	flush := func() {
		if inToken {
			args = append(args, cur.String())
			cur.Reset()
			inToken = false
		}
	}

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			inToken = true
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			inToken = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			inToken = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			inToken = true
			continue
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r') {
			flush()
			continue
		}
		cur.WriteByte(ch)
		inToken = true
	}

	if escaped {
		return nil, fmt.Errorf("trailing backslash in command")
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote in command")
	}
	flush()
	return args, nil
}

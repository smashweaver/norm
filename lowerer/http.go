// Package lowerer provides build-time lowering adapters that turn custom
// norm operations into Go store source code.
package lowerer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/smashweaver/norm/norm"
)

const (
	defaultAPIBase     = "https://api.openai.com/v1"
	defaultHTTPTimeout = 120 * time.Second
	maxErrorBodyBytes  = 512
)

var (
	goFenceRe      = regexp.MustCompile("(?s)```(?:go|golang)\\s*\\r?\\n(.*?)```")
	genericFenceRe = regexp.MustCompile("(?s)```\\s*\\r?\\n(.*?)```")
)

// HTTPConfig configures the OpenAI-compatible chat-completions HTTPLowerer.
type HTTPConfig struct {
	APIBase string
	APIKey  string
	Model   string
	Timeout time.Duration
	Client  *http.Client
}

// HTTPLowerer implements norm.Lowerer using only Go standard library net/http
// against an OpenAI-compatible chat-completions endpoint.
type HTTPLowerer struct {
	cfg    HTTPConfig
	client *http.Client
}

// NewHTTPLowerer constructs an HTTPLowerer with sensible defaults.
func NewHTTPLowerer(cfg HTTPConfig) *HTTPLowerer {
	cfg.APIBase = strings.TrimSpace(cfg.APIBase)
	if cfg.APIBase == "" {
		cfg.APIBase = defaultAPIBase
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultHTTPTimeout
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	return &HTTPLowerer{
		cfg:    cfg,
		client: client,
	}
}

// NewHTTPLowererFromEnv constructs an HTTPLowerer from NORM_API_BASE,
// NORM_API_KEY, and NORM_MODEL environment variables.
func NewHTTPLowererFromEnv() *HTTPLowerer {
	return NewHTTPLowerer(HTTPConfig{
		APIBase: os.Getenv("NORM_API_BASE"),
		APIKey:  os.Getenv("NORM_API_KEY"),
		Model:   os.Getenv("NORM_MODEL"),
	})
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
}

type chatCompletionResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Lower sends a structured lowering prompt to the configured OpenAI-compatible
// endpoint and extracts the generated Go store source.
func (h *HTTPLowerer) Lower(ctx context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
	if strings.TrimSpace(h.cfg.APIKey) == "" {
		return norm.LowerResult{}, fmt.Errorf("NORM_API_KEY is required for build-time lowering of custom operations")
	}
	if strings.TrimSpace(h.cfg.Model) == "" {
		return norm.LowerResult{}, fmt.Errorf("NORM_MODEL is required for build-time lowering of custom operations")
	}

	prompt := buildPrompt(ctx, req)

	payload := chatCompletionRequest{
		Model: h.cfg.Model,
		Messages: []chatMessage{
			{
				Role:    "system",
				Content: "You are a Go code generator for norm. Return only valid, self-contained Go source code for the requested store package using only the Go standard library. Never import third-party packages, database drivers, or norm. Never call panic().",
			},
			{
				Role:    "user",
				Content: prompt,
			},
		},
		Temperature: 0,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return norm.LowerResult{}, fmt.Errorf("marshal chat completion request: %w", err)
	}

	endpoint := strings.TrimRight(h.cfg.APIBase, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return norm.LowerResult{}, fmt.Errorf("build HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+h.cfg.APIKey)

	resp, err := h.client.Do(httpReq)
	if err != nil {
		return norm.LowerResult{}, fmt.Errorf("send lowering request to %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return norm.LowerResult{}, fmt.Errorf("read lowering response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBody))
		if len(snippet) > maxErrorBodyBytes {
			snippet = snippet[:maxErrorBodyBytes] + "..."
		}
		if snippet == "" {
			return norm.LowerResult{}, fmt.Errorf("lowerer HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		return norm.LowerResult{}, fmt.Errorf("lowerer HTTP %d %s: %s", resp.StatusCode, http.StatusText(resp.StatusCode), snippet)
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return norm.LowerResult{}, fmt.Errorf("decode lowering response JSON: %w", err)
	}
	if parsed.Error != nil && strings.TrimSpace(parsed.Error.Message) != "" {
		return norm.LowerResult{}, fmt.Errorf("lowerer API error: %s", strings.TrimSpace(parsed.Error.Message))
	}
	if len(parsed.Choices) == 0 {
		return norm.LowerResult{}, fmt.Errorf("lowerer response contained no choices")
	}

	content := parsed.Choices[0].Message.Content
	if strings.TrimSpace(content) == "" {
		return norm.LowerResult{}, fmt.Errorf("lowerer response contained empty content")
	}

	model := parsed.Model
	if model == "" {
		model = h.cfg.Model
	}

	return norm.LowerResult{
		StoreGo: extractGoSource(content),
		Model:   model,
	}, nil
}

func buildPrompt(ctx context.Context, req norm.LowerRequest) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Module: %s\n", req.Module)
	fmt.Fprintf(&b, "Target: %s\n", req.Target)
	fmt.Fprintf(&b, "Store package path: %s\n", req.StorePackage)
	fmt.Fprintf(&b, "Go package name: %s\n", path.Base(strings.ReplaceAll(req.StorePackage, "\\", "/")))
	fmt.Fprintf(&b, "Attempt: %d\n", req.Attempt)

	if rules := strings.TrimSpace(req.DialectRules); rules != "" {
		b.WriteString("\n## Dialect Rules\n")
		b.WriteString(rules)
		b.WriteByte('\n')
	}

	b.WriteString("\n## Contract Spec (JSON)\n")
	if specJSON, err := json.MarshalIndent(req.Spec, "", "  "); err == nil {
		b.Write(specJSON)
		b.WriteByte('\n')
	} else {
		fmt.Fprintf(&b, "module=%s\n", req.Spec.Module)
	}

	if len(req.Migrations) > 0 {
		b.WriteString("\n## Migrations\n")
		for _, m := range req.Migrations {
			fmt.Fprintf(&b, "### %s\n```sql\n%s\n```\n", m.Name, strings.TrimSpace(string(m.Content)))
		}
	}

	if feedback, ok := norm.FeedbackFromContext(ctx); ok {
		b.WriteString("\n## Verifier Feedback From Previous Attempt\n")
		b.WriteString("Fix the following verification failure in your regenerated store.go:\n")
		b.WriteString(feedback)
		b.WriteByte('\n')
	}

	return b.String()
}

func extractGoSource(content string) []byte {
	if match := goFenceRe.FindStringSubmatch(content); len(match) == 2 {
		return []byte(match[1])
	}
	if match := genericFenceRe.FindStringSubmatch(content); len(match) == 2 {
		return []byte(match[1])
	}
	return []byte(content)
}

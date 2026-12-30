package lowerer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/smashweaver/norm/norm"
)

func sampleLowerRequest() norm.LowerRequest {
	return norm.LowerRequest{
		Module:       "ledger",
		Target:       "sqlite",
		StorePackage: "internal/store",
		DialectRules: "Use BEGIN IMMEDIATE and context.WithoutCancel on ROLLBACK.",
		Spec: norm.Spec{
			Module:  "ledger",
			Targets: []string{"sqlite"},
			Tables: map[string]norm.Table{
				"accounts": {
					Columns: map[string]norm.Column{
						"id":    {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
						"title": {Type: norm.TypeText, NotNull: true},
					},
				},
			},
			Operations: map[string]norm.Operation{
				"Transfer": {
					Kind:        norm.OpWrite,
					Description: "Move balance between accounts atomically",
					Tables:      []string{"accounts"},
					Custom:      true,
				},
			},
		},
		Migrations: []norm.MigrationFile{
			{
				Name:    "0001_init.sql",
				Content: []byte(`CREATE TABLE "accounts" ("id" TEXT PRIMARY KEY NOT NULL, "title" TEXT NOT NULL);`),
			},
		},
		Attempt: 1,
	}
}

type capturedChatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func TestHTTPLowererBareGoSource(t *testing.T) {
	t.Parallel()

	const wantCode = "package store\n\ntype Store struct{}\n"
	var gotAuth string
	var gotReq capturedChatRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("expected path /v1/chat/completions, got %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		if err := json.Unmarshal(body, &gotReq); err != nil {
			t.Fatalf("unmarshal request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-model",
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"role":    "assistant",
						"content": wantCode,
					},
				},
			},
		})
	}))
	defer srv.Close()

	l := NewHTTPLowerer(HTTPConfig{
		APIBase: "  " + srv.URL + "/v1  ",
		APIKey:  "sk-test-123",
		Model:   "test-model",
		Timeout: 5 * time.Second,
	})

	req := sampleLowerRequest()
	res, err := l.Lower(context.Background(), req)
	if err != nil {
		t.Fatalf("Lower returned unexpected error: %v", err)
	}
	if string(res.StoreGo) != wantCode {
		t.Fatalf("StoreGo mismatch:\ngot:\n%q\nwant:\n%q", string(res.StoreGo), wantCode)
	}
	if res.Model != "test-model" {
		t.Fatalf("Model mismatch: got %q, want %q", res.Model, "test-model")
	}
	if gotAuth != "Bearer sk-test-123" {
		t.Fatalf("Authorization header mismatch: got %q", gotAuth)
	}
	if gotReq.Model != "test-model" {
		t.Fatalf("request model mismatch: got %q", gotReq.Model)
	}

	var combined strings.Builder
	for _, m := range gotReq.Messages {
		combined.WriteString(m.Content)
		combined.WriteByte('\n')
	}
	prompt := combined.String()
	for _, needle := range []string{
		req.DialectRules,
		req.Spec.Module,
		"accounts",
		"0001_init.sql",
		"CREATE TABLE",
		req.StorePackage,
		"Go package name: store",
	} {
		if !strings.Contains(prompt, needle) {
			t.Errorf("prompt missing %q:\n%s", needle, prompt)
		}
	}
}

func TestHTTPLowererFencedGoExtraction(t *testing.T) {
	t.Parallel()

	const innerCode = "package store\n\nimport \"database/sql\"\n\ntype Store struct {\n\tdb *sql.DB\n}"
	wrapped := "Here is the generated store implementation:\n\n```go\n" + innerCode + "\n```\n\nIt follows all SQLite rules."

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-model",
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"role":    "assistant",
						"content": wrapped,
					},
				},
			},
		})
	}))
	defer srv.Close()

	l := NewHTTPLowerer(HTTPConfig{
		APIBase: srv.URL,
		APIKey:  "sk-test-456",
		Model:   "test-model",
	})

	res, err := l.Lower(context.Background(), sampleLowerRequest())
	if err != nil {
		t.Fatalf("Lower returned unexpected error: %v", err)
	}
	if strings.TrimSpace(string(res.StoreGo)) != innerCode {
		t.Fatalf("extracted code mismatch:\ngot:\n%s\nwant:\n%s", string(res.StoreGo), innerCode)
	}
}

func TestHTTPLowererBoundedRepairFeedback(t *testing.T) {
	t.Parallel()

	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		var combined strings.Builder
		for _, m := range req.Messages {
			combined.WriteString(m.Content)
			combined.WriteByte('\n')
		}
		prompts = append(prompts, combined.String())

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-model",
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"role":    "assistant",
						"content": "package store\n",
					},
				},
			},
		})
	}))
	defer srv.Close()

	l := NewHTTPLowerer(HTTPConfig{
		APIBase: srv.URL,
		APIKey:  "sk-test-789",
		Model:   "test-model",
	})

	req := sampleLowerRequest()
	if _, err := l.Lower(context.Background(), req); err != nil {
		t.Fatalf("attempt 1 failed: %v", err)
	}

	const stderrFeedback = "FAIL: TestConcurrentDoubleSpend\ndatabase is locked (5) (SQLITE_BUSY)"
	req.Attempt = 2
	ctx2 := norm.WithFeedback(context.Background(), stderrFeedback)
	if _, err := l.Lower(ctx2, req); err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}

	if len(prompts) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(prompts))
	}
	if strings.Contains(prompts[0], stderrFeedback) {
		t.Fatalf("attempt 1 unexpectedly contained retry feedback")
	}
	if !strings.Contains(prompts[1], stderrFeedback) {
		t.Fatalf("attempt 2 prompt missing verifier feedback %q:\n%s", stderrFeedback, prompts[1])
	}
}

func TestHTTPLowererMissingAPIKey(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	l := NewHTTPLowerer(HTTPConfig{
		APIBase: srv.URL,
		APIKey:  "",
		Model:   "test-model",
	})

	_, err := l.Lower(context.Background(), sampleLowerRequest())
	if err == nil {
		t.Fatal("expected error when API key is missing, got nil")
	}
	if !strings.Contains(err.Error(), "NORM_API_KEY") {
		t.Fatalf("expected error mentioning NORM_API_KEY, got: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 network calls when API key is missing, got %d", calls.Load())
	}
}

func TestHTTPLowererHTTPErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "rate_limited_429", status: http.StatusTooManyRequests, body: `{"error":"rate limit exceeded"}`},
		{name: "server_error_500", status: http.StatusInternalServerError, body: `{"error":"internal failure"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			l := NewHTTPLowerer(HTTPConfig{
				APIBase: srv.URL,
				APIKey:  "sk-err",
				Model:   "test-model",
			})

			_, err := l.Lower(context.Background(), sampleLowerRequest())
			if err == nil {
				t.Fatalf("expected error for HTTP %d, got nil", tc.status)
			}
			wantStatus := http.StatusText(tc.status)
			if !strings.Contains(err.Error(), wantStatus) && !strings.Contains(err.Error(), tc.body) {
				t.Fatalf("expected actionable error containing status/body, got: %v", err)
			}
		})
	}
}

func TestHTTPLowererHTTP200ErrorEnvelope(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream quota exhausted"}}`))
	}))
	defer srv.Close()

	l := NewHTTPLowerer(HTTPConfig{
		APIBase: srv.URL,
		APIKey:  "sk-err-200",
		Model:   "test-model",
	})

	_, err := l.Lower(context.Background(), sampleLowerRequest())
	if err == nil {
		t.Fatal("expected error for HTTP 200 error envelope, got nil")
	}
	if !strings.Contains(err.Error(), "upstream quota exhausted") {
		t.Fatalf("expected error containing upstream message, got: %v", err)
	}
}

func TestCmdLowererRoundTrip(t *testing.T) {
	t.Parallel()

	cmd := NewCmdLowerer(`sh -c 'input=$(cat); case "$input" in *accounts*) printf "package store\n// ok\n";; *) echo "missing accounts" >&2; exit 2;; esac'`)
	res, err := cmd.Lower(context.Background(), sampleLowerRequest())
	if err != nil {
		t.Fatalf("CmdLowerer.Lower returned unexpected error: %v", err)
	}
	want := "package store\n// ok\n"
	if string(res.StoreGo) != want {
		t.Fatalf("CmdLowerer stdout mismatch:\ngot:\n%q\nwant:\n%q", string(res.StoreGo), want)
	}
}

func TestCmdLowererFencedOutput(t *testing.T) {
	t.Parallel()

	cmd := NewCmdLowerer(`sh -c 'cat >/dev/null; printf "Here:\n\140\140\140go\npackage store\ntype Store struct{}\n\140\140\140\n"'`)
	res, err := cmd.Lower(context.Background(), sampleLowerRequest())
	if err != nil {
		t.Fatalf("CmdLowerer.Lower returned unexpected error: %v", err)
	}
	want := "package store\ntype Store struct{}"
	if strings.TrimSpace(string(res.StoreGo)) != want {
		t.Fatalf("CmdLowerer fenced extraction mismatch:\ngot:\n%q\nwant:\n%q", string(res.StoreGo), want)
	}
}

func TestCmdLowererNonZeroExit(t *testing.T) {
	t.Parallel()

	cmd := NewCmdLowerer(`sh -c 'cat >/dev/null; echo "boom from lowerer" >&2; exit 7'`)
	_, err := cmd.Lower(context.Background(), sampleLowerRequest())
	if err == nil {
		t.Fatal("expected error for non-zero exit, got nil")
	}
	if !strings.Contains(err.Error(), "boom from lowerer") {
		t.Fatalf("expected stderr in error, got: %v", err)
	}
}

func TestCmdLowererContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	cmd := NewCmdLowerer(`sh -c 'sleep 5'`)
	_, err := cmd.Lower(ctx, sampleLowerRequest())
	if err == nil {
		t.Fatal("expected error on context cancellation, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "killed") && !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("expected context cancellation error, got: %v", err)
	}
}

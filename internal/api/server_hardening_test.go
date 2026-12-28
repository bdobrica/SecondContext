package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
)

func TestRequiresSubjectFenceSkipsStatelessRoutes(t *testing.T) {
	server := NewServerWithClient(config.Config{
		App:  config.AppConfig{Name: "test", Env: "development"},
		HTTP: config.HTTPConfig{MetricsEnabled: true, MetricsPath: "/metrics"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, &fakeLLMClient{})

	for _, path := range []string{"/healthz", "/v1/models", "/metrics", "/memory/inspector", "/memory/inspector.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if server.requiresSubjectFence(req) {
			t.Fatalf("expected %s to skip subjectFence", path)
		}
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/subjects/purge", "/memory", "/v1/knowledge/capabilities"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if !server.requiresSubjectFence(req) {
			t.Fatalf("expected %s to require subjectFence", path)
		}
	}
}

func TestSubjectFenceNeedsExclusiveLock(t *testing.T) {
	shared := []*http.Request{
		httptest.NewRequest(http.MethodGet, "/memory", nil),
		httptest.NewRequest(http.MethodGet, "/memory/observations", nil),
		httptest.NewRequest(http.MethodPost, "/v1/responses", nil),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		httptest.NewRequest(http.MethodPost, "/memory/search", nil),
	}
	for _, req := range shared {
		if subjectFenceNeedsExclusiveLock(req) {
			t.Fatalf("expected %s %s to use shared subject lock", req.Method, req.URL.Path)
		}
	}

	managed := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	managed.Header.Set("X-SecondContext-Turn", "00000000-0000-4000-8000-000000000001")
	exclusive := []*http.Request{
		managed,
		httptest.NewRequest(http.MethodPost, "/v1/subjects/purge", nil),
		httptest.NewRequest(http.MethodPut, "/memory/learning", nil),
		httptest.NewRequest(http.MethodDelete, "/memory/123", nil),
		httptest.NewRequest(http.MethodPatch, "/memory/123", nil),
	}
	for _, req := range exclusive {
		if !subjectFenceNeedsExclusiveLock(req) {
			t.Fatalf("expected %s %s to use exclusive subject lock", req.Method, req.URL.Path)
		}
	}
}

func TestAcquireSubjectLockSlotRespectsCancellation(t *testing.T) {
	server := &Server{subjectLockSlots: make(chan struct{}, 1)}
	release, err := server.acquireSubjectLockSlot(context.Background())
	if err != nil {
		t.Fatalf("unexpected error acquiring first slot: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := server.acquireSubjectLockSlot(ctx); err == nil {
		t.Fatal("expected error when subject lock slots are saturated")
	}
}

func TestRequestTimeoutRoutingAndMiddleware(t *testing.T) {
	server := NewServerWithClient(config.Config{
		App:    config.AppConfig{Name: "test", Env: "development"},
		OpenAI: config.OpenAIConfig{RequestTimeout: 45 * time.Second},
		Knowledge: config.KnowledgeConfig{
			Timeout: 5 * time.Second,
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, &fakeLLMClient{})

	if got := server.requestTimeout(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)); got < 5*time.Minute {
		t.Fatalf("expected >=5m stream ceiling for /v1/chat/completions, got %v", got)
	}
	if got := server.requestTimeout(httptest.NewRequest(http.MethodPost, "/memory/notes", nil)); got < 30*time.Second {
		t.Fatalf("expected >=30s note timeout ceiling, got %v", got)
	}
	if got := server.requestTimeout(httptest.NewRequest(http.MethodGet, "/memory", nil)); got != 60*time.Second {
		t.Fatalf("expected 60s timeout for standard route, got %v", got)
	}
}

func TestRequestTimeoutMiddlewareStatusLoggingAndNoDoubleWrite(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	server := NewServerWithClient(config.Config{
		App: config.AppConfig{Name: "test", Env: "development"},
	}, logger, nil, &fakeLLMClient{})

	t.Run("writes 504 JSON and logs 504 when nothing was written", func(t *testing.T) {
		logBuf.Reset()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/memory", nil)
		h := server.loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.serveWithTimeout(15*time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}), w, r)
		}))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("expected 504, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"gateway_timeout"`) {
			t.Fatalf("expected gateway_timeout JSON body, got %q", rec.Body.String())
		}
		var logEntry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &logEntry); err != nil {
			t.Fatalf("expected JSON access log, got %q (%v)", logBuf.String(), err)
		}
		if status, ok := logEntry["status"].(float64); !ok || int(status) != http.StatusGatewayTimeout {
			t.Fatalf("expected access log status=504, got %v", logEntry["status"])
		}
	})

	t.Run("does not overwrite already-started SSE response", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h := server.loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.serveWithTimeout(15*time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
				<-r.Context().Done()
			}), w, r)
		}))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "gateway_timeout") {
			t.Fatalf("unexpected 504 payload appended to SSE body: %q", rec.Body.String())
		}
	})
}

func TestClassifyJSONBodyReadTimeout(t *testing.T) {
	syntaxErr := classifyJSONBodyError(io.ErrUnexpectedEOF)
	bodyErr, ok := syntaxErr.(*requestBodyError)
	if !ok || bodyErr.status != http.StatusBadRequest {
		t.Fatalf("expected 400 for syntax/EOF error, got %#v", syntaxErr)
	}

	for _, timeoutErr := range []error{context.DeadlineExceeded, fakeNetTimeoutError{}} {
		classified := classifyJSONBodyError(timeoutErr)
		bodyErr, ok := classified.(*requestBodyError)
		if !ok || bodyErr.status != http.StatusRequestTimeout || bodyErr.code != "request_timeout" {
			t.Fatalf("expected 408 request_timeout for %v, got %#v", timeoutErr, classified)
		}
	}
}

type fakeNetTimeoutError struct{}

func (fakeNetTimeoutError) Error() string   { return "i/o timeout" }
func (fakeNetTimeoutError) Timeout() bool   { return true }
func (fakeNetTimeoutError) Temporary() bool { return true }

func TestRunLearningCaptureSafeRecoversPanic(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	// dbPool is nil, so processLearningCapture panics on s.dbPool.Config();
	// runLearningCaptureSafe must recover cleanly and log an error.
	server := &Server{logger: logger}
	server.runLearningCaptureSafe(context.Background(), "cap-panic-test")

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("expected JSON panic log, got %q (%v)", logBuf.String(), err)
	}
	if entry["msg"] != "learning capture panicked" || entry["capture_id"] != "cap-panic-test" {
		t.Fatalf("unexpected panic log entry: %v", entry)
	}
}

func TestLearningEndpointsUseDomainErrorMessages(t *testing.T) {
	cfg := config.Config{
		App: config.AppConfig{Name: "second-context", Env: "test"},
		Auth: config.AuthConfig{
			Enabled: true,
			Tokens:  []config.AuthTokenConfig{{Subject: "alice", Token: "alice-secret"}},
		},
	}
	server := NewServerWithClient(cfg, slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)), nil, &fakeLLMClient{})
	handler := server.Handler()

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{name: "learning unavailable", method: http.MethodGet, path: "/memory/learning", wantStatus: http.StatusServiceUnavailable, wantCode: "learning_unavailable"},
		{name: "learning retry unavailable", method: http.MethodPost, path: "/memory/learning/retry", body: `{}`, wantStatus: http.StatusServiceUnavailable, wantCode: "learning_unavailable"},
		{name: "correct observation unavailable", method: http.MethodPatch, path: "/memory/00000000-0000-4000-8000-000000000001", body: `{"summary":"updated"}`, wantStatus: http.StatusServiceUnavailable, wantCode: "learning_unavailable"},
		{name: "meeting notes unavailable", method: http.MethodPost, path: "/memory/notes", wantStatus: http.StatusServiceUnavailable, wantCode: "learning_unavailable"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer alice-secret")
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "conversation history") {
				t.Fatalf("non-history endpoint returned misleading history error message: %s", rec.Body.String())
			}
			var payload apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if payload.Error.Code != tc.wantCode {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, tc.wantCode)
			}
		})
	}
}

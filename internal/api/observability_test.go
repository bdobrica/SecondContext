package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/llm"
)

func TestMetricsEndpointExposesHTTPAndLLMMetrics(t *testing.T) {
	fakeClient := &fakeLLMClient{response: llm.GenerateResponse{
		ID:         "chatcmpl_metrics_test",
		Model:      "gpt-4.1-mini",
		OutputText: "Draft a narrow review request.",
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 8, TotalTokens: 18},
	}}

	server := NewServerWithClient(config.Config{
		App:    config.AppConfig{Name: "salience-graph", Env: "test"},
		Dev:    config.DevConfig{UserExternalID: "dev-user", UserName: "Dev User", UserEmail: "dev@example.com"},
		HTTP:   config.HTTPConfig{MetricsEnabled: true, MetricsPath: "/metrics"},
		OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"},
	}, slog.New(slog.NewJSONHandler(bytes.NewBuffer(nil), nil)), nil, fakeClient)

	modelsRecorder := httptest.NewRecorder()
	modelsRequest := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	server.Handler().ServeHTTP(modelsRecorder, modelsRequest)
	if modelsRecorder.Code != http.StatusOK {
		t.Fatalf("unexpected models status %d body=%s", modelsRecorder.Code, modelsRecorder.Body.String())
	}

	responseRecorder := httptest.NewRecorder()
	responseRequest := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte(`{"model":"context-agent-1","input":"Help me ask Alex to review the proposal."}`)))
	responseRequest.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(responseRecorder, responseRequest)
	if responseRecorder.Code != http.StatusOK {
		t.Fatalf("unexpected response status %d body=%s", responseRecorder.Code, responseRecorder.Body.String())
	}

	metricsRecorder := httptest.NewRecorder()
	metricsRequest := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	server.Handler().ServeHTTP(metricsRecorder, metricsRequest)
	if metricsRecorder.Code != http.StatusOK {
		t.Fatalf("unexpected metrics status %d body=%s", metricsRecorder.Code, metricsRecorder.Body.String())
	}

	body := metricsRecorder.Body.String()
	for _, expected := range []string{
		`second_context_http_requests_total{method="GET",route="/v1/models",status="200"} 1`,
		`second_context_http_requests_total{method="POST",route="/v1/responses",status="200"} 1`,
		`second_context_llm_requests_total{model="gpt-4.1-mini",operation="generate",outcome="success"} 1`,
		`second_context_llm_input_tokens_total{model="gpt-4.1-mini",operation="generate",outcome="success"} 10`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("expected metrics output to contain %q, got %s", expected, body)
		}
	}
}

func TestRequestLoggingIncludesRouteAndAuthSubject(t *testing.T) {
	var buffer bytes.Buffer
	server := NewServerWithClient(config.Config{
		App:    config.AppConfig{Name: "salience-graph", Env: "test"},
		Auth:   config.AuthConfig{Enabled: true, Realm: "second-context", Tokens: []config.AuthTokenConfig{{Subject: "auth-user", Token: "secret-token"}}},
		HTTP:   config.HTTPConfig{MetricsEnabled: true, MetricsPath: "/metrics"},
		OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"},
	}, slog.New(slog.NewJSONHandler(&buffer, nil)), nil, &fakeLLMClient{})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.RemoteAddr = "203.0.113.10:1234"
	request.Header.Set(forwardedForHeader, "198.51.100.8")
	request.Header.Set("User-Agent", "observability-test")
	request.Header.Set(authorizationHeaderName, "Bearer secret-token")

	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", recorder.Code, recorder.Body.String())
	}

	lines := strings.Split(strings.TrimSpace(buffer.String()), "\n")
	if len(lines) == 0 {
		t.Fatal("expected request log output")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &payload); err != nil {
		t.Fatalf("decode log line: %v", err)
	}
	if payload["msg"] != "http request" {
		t.Fatalf("unexpected log payload %#v", payload)
	}
	if payload["route"] != "/v1/models" {
		t.Fatalf("expected route label, got %#v", payload)
	}
	if payload["auth_subject"] != "auth-user" {
		t.Fatalf("expected auth_subject, got %#v", payload)
	}
	if payload["remote_ip"] != "203.0.113.10" {
		t.Fatalf("expected remote_ip, got %#v", payload)
	}
}

func TestRequestLoggingUsesTrustedForwardedClientIP(t *testing.T) {
	var buffer bytes.Buffer
	server := NewServerWithClient(config.Config{
		App: config.AppConfig{Name: "salience-graph", Env: "test"},
		HTTP: config.HTTPConfig{
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
		},
		OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"},
	}, slog.New(slog.NewJSONHandler(&buffer, nil)), nil, &fakeLLMClient{})

	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.RemoteAddr = "10.0.0.4:4000"
	request.Header.Set(forwardedForHeader, "203.0.113.10")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buffer.Bytes()), &payload); err != nil {
		t.Fatalf("decode log line: %v", err)
	}
	if payload["remote_ip"] != "203.0.113.10" {
		t.Fatalf("expected trusted forwarded remote_ip, got %#v", payload)
	}
}

func TestMetricsEscapesQuotesAndCollapsesUnmatchedRoutes(t *testing.T) {
	if got := escapePrometheusLabel("a\"b\\c\nd"); got != `a\"b\\c\nd` {
		t.Fatalf("escapePrometheusLabel() = %q, want %q", got, `a\"b\\c\nd`)
	}

	server := NewServerWithClient(config.Config{
		App:    config.AppConfig{Name: "salience-graph", Env: "test"},
		Auth:   config.AuthConfig{Enabled: true, Tokens: []config.AuthTokenConfig{{Subject: "metrics-user", Token: "metrics-token"}}},
		HTTP:   config.HTTPConfig{MetricsEnabled: true, MetricsPath: "/metrics"},
		OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"},
	}, slog.New(slog.NewJSONHandler(bytes.NewBuffer(nil), nil)), nil, &fakeLLMClient{})

	for _, path := range []string{"/%22", "/random-probe-alpha", "/random-probe-beta"} {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("path %s: expected 401, got %d", path, rec.Code)
		}
	}

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsReq.Header.Set(authorizationHeaderName, "Bearer metrics-token")
	metricsRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(metricsRec, metricsReq)
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", metricsRec.Code)
	}
	body := metricsRec.Body.String()
	if !strings.Contains(body, `second_context_http_requests_total{method="GET",route="unmatched",status="401"} 3`) {
		t.Fatalf("expected collapsed unmatched route metric, got:\n%s", body)
	}
	for _, forbidden := range []string{"random-probe-alpha", "random-probe-beta", `route="/\\""`} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("metrics leaked uncollapsed or malformed label %q:\n%s", forbidden, body)
		}
	}
}

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
)

func TestOpenAIClientRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("x", MaxOpenAIResponseBodyBytes+1)))
	}))
	defer server.Close()

	client := NewOpenAIClient(config.OpenAIConfig{BaseURL: server.URL, APIKey: "test-key", RequestTimeout: time.Second})
	_, err := client.Generate(context.Background(), GenerateRequest{Model: "test"})
	var clientError *Error
	if !errors.As(err, &clientError) || clientError.Code != "response_too_large" {
		t.Fatalf("Generate error = %#v, want response_too_large", err)
	}
}

func TestOpenAIClientDoesNotEchoUpstreamErrorBody(t *testing.T) {
	const secret = "provider-secret-diagnostic"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": secret, "type": secret, "code": secret}})
	}))
	defer server.Close()

	client := NewOpenAIClient(config.OpenAIConfig{BaseURL: server.URL, APIKey: "test-key", RequestTimeout: time.Second})
	_, err := client.Generate(context.Background(), GenerateRequest{Model: "test"})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("Generate error exposed upstream body: %v", err)
	}
}

func TestOpenAIClientGenerate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}

		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		if request["model"] != "gpt-4.1-mini" {
			t.Fatalf("unexpected model %#v", request["model"])
		}

		writeTestJSON(w, http.StatusOK, map[string]any{
			"id":    "chatcmpl_test",
			"model": "gpt-4.1-mini",
			"choices": []map[string]any{{
				"message": map[string]any{"content": "Hello from upstream."},
			}},
			"usage": map[string]any{
				"prompt_tokens":     11,
				"completion_tokens": 5,
				"total_tokens":      16,
			},
		})
	}))
	defer server.Close()

	client := NewOpenAIClient(config.OpenAIConfig{
		BaseURL:        server.URL,
		APIKey:         "test-key",
		RequestTimeout: time.Second,
	})

	response, err := client.Generate(context.Background(), GenerateRequest{
		Model: "gpt-4.1-mini",
		Messages: []Message{{
			Role:    "user",
			Content: "Say hello",
		}},
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	if response.OutputText != "Hello from upstream." {
		t.Fatalf("unexpected output text %q", response.OutputText)
	}
	if response.Usage.TotalTokens != 16 {
		t.Fatalf("unexpected usage %#v", response.Usage)
	}
}

func TestOpenAIClientEmbed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}

		writeTestJSON(w, http.StatusOK, map[string]any{
			"data": []map[string]any{{"embedding": []float64{0.1, 0.2, 0.3}}},
			"usage": map[string]any{
				"prompt_tokens": 7,
				"total_tokens":  7,
			},
		})
	}))
	defer server.Close()

	client := NewOpenAIClient(config.OpenAIConfig{
		BaseURL:        server.URL,
		APIKey:         "test-key",
		RequestTimeout: time.Second,
	})

	response, err := client.Embed(context.Background(), EmbedRequest{
		Model: "text-embedding-3-small",
		Input: "Alex prefers narrow review scopes.",
	})
	if err != nil {
		t.Fatalf("embed: %v", err)
	}

	if len(response.Vector) != 3 {
		t.Fatalf("unexpected embedding %#v", response.Vector)
	}
}

func writeTestJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(err)
	}
}

func TestOpenAIClientRefusesRedirects(t *testing.T) {
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected = true
		writeTestJSON(w, http.StatusOK, map[string]any{})
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	client := NewOpenAIClient(config.OpenAIConfig{
		BaseURL:        redirector.URL,
		APIKey:         "secret-openai-key",
		RequestTimeout: time.Second,
	})
	if _, err := client.Generate(context.Background(), GenerateRequest{Model: "gpt-4.1-mini", Messages: []Message{{Role: "user", Content: "hi"}}}); err == nil {
		t.Fatal("expected redirect on Generate to fail")
	}
	if _, err := client.Embed(context.Background(), EmbedRequest{Model: "text-embedding-3-small", Input: "hi"}); err == nil {
		t.Fatal("expected redirect on Embed to fail")
	}
	if redirected {
		t.Fatal("OpenAIClient followed a redirect with credentials")
	}
}

func TestOpenAIClientChatStreamOutlivesRequestHeaderTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4.1-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl_stream","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4.1-mini","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, chunk := range chunks {
			_, _ = w.Write([]byte(chunk))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(config.OpenAIConfig{
		BaseURL:        server.URL,
		APIKey:         "test-key",
		RequestTimeout: 80 * time.Millisecond,
	})
	emitted := 0
	_, err := client.Chat(context.Background(), ChatRequest{
		Model:  "gpt-4.1-mini",
		Body:   map[string]json.RawMessage{"model": json.RawMessage(`"gpt-4.1-mini"`), "stream": json.RawMessage("true")},
		Stream: true,
	}, func(json.RawMessage) error {
		emitted++
		return nil
	})
	if err != nil {
		t.Fatalf("expected active SSE stream exceeding RequestTimeout to succeed, got %v", err)
	}
	if emitted != 2 {
		t.Fatalf("expected 2 emitted chunks, got %d", emitted)
	}
}

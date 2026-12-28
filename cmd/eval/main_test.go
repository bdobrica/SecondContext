package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLoadDataset(t *testing.T) {
	dataset, err := loadDataset()
	if err != nil {
		t.Fatalf("load dataset: %v", err)
	}
	if dataset.Name == "" {
		t.Fatal("expected dataset name")
	}
	if len(dataset.Cases) < 2 {
		t.Fatalf("expected multiple evaluation cases, got %d", len(dataset.Cases))
	}
	for _, currentCase := range dataset.Cases {
		if currentCase.ID == "" || currentCase.Title == "" {
			t.Fatalf("expected case id and title, got %#v", currentCase)
		}
		if len(currentCase.ExpectedMemoryKeys) == 0 {
			t.Fatalf("expected expected memory keys for case %s", currentCase.ID)
		}
		if len(currentCase.Memories) <= len(currentCase.ExpectedMemoryKeys) {
			t.Fatalf("expected distractor memories in case %s so precision@5 discriminates", currentCase.ID)
		}
	}
}

func TestDemoClientSendsBearerToken(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	client := &demoClient{baseURL: srv.URL, bearerToken: "eval-secret", httpClient: srv.Client()}
	if _, err := client.searchMemories(context.Background(), memorySearchRequest{Query: "test"}); err != nil {
		t.Fatalf("searchMemories failed: %v", err)
	}
	if seenAuth != "Bearer eval-secret" {
		t.Fatalf("expected Authorization header %q, got %q", "Bearer eval-secret", seenAuth)
	}
}

func TestCueHits(t *testing.T) {
	hits, misses := cueHits("Ask Alex for an API-only review and send Dana a quantified risk summary.", []string{"Alex", "API-only", "quantified risk", "migration board"})
	if hits != 3 {
		t.Fatalf("expected 3 hits, got %d", hits)
	}
	if len(misses) != 1 || misses[0] != "migration board" {
		t.Fatalf("unexpected misses %#v", misses)
	}
}

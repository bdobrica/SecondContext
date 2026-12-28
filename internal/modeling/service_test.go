package modeling

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/bdobrica/SecondContext/internal/models"
)

type fakeLLMClient struct {
	responses []llm.GenerateResponse
	err       error
	calls     int
}

func (f *fakeLLMClient) Generate(_ context.Context, _ llm.GenerateRequest) (llm.GenerateResponse, error) {
	f.calls++
	if f.err != nil {
		return llm.GenerateResponse{}, f.err
	}
	if len(f.responses) == 0 {
		return llm.GenerateResponse{}, nil
	}
	idx := f.calls - 1
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	return f.responses[idx], nil
}

func (f *fakeLLMClient) Embed(_ context.Context, _ llm.EmbedRequest) (llm.EmbedResponse, error) {
	return llm.EmbedResponse{}, nil
}

func TestParseObservationFiltersAndClamps(t *testing.T) {
	raw := `{"pairs":[
		{"person_name":"","topic_name":"api","niceness":0.5},
		{"person_name":"Alex","topic_name":"","niceness":0.5},
		{"person_name":"Alex","person_aliases":["Al"," al "],"topic_name":"api_review","topic_aliases":["API","api"],"niceness":1.5,"readiness":-0.2,"competence":0.9,"capacity":0.3,"confidence":0.8}
	]}`
	got, err := parseObservation(raw)
	if err != nil {
		t.Fatalf("parseObservation failed: %v", err)
	}
	if len(got.Pairs) != 1 {
		t.Fatalf("expected 1 valid pair, got %d", len(got.Pairs))
	}
	pair := got.Pairs[0]
	if pair.Niceness != 1.0 || pair.Readiness != 0.0 || pair.Competence != 0.9 {
		t.Fatalf("scores not clamped properly: %#v", pair)
	}
	if len(pair.PersonAliases) != 1 || len(pair.TopicAliases) != 1 {
		t.Fatalf("aliases not deduplicated: %#v", pair)
	}
}

func TestResolveCandidateMatchesNameOrAlias(t *testing.T) {
	name, aliases, ok := resolveCandidate("Alexandra", []string{"Alex"}, []string{"Alex", "Dana"})
	if !ok || name != "Alex" || len(aliases) != 1 || aliases[0] != "Alex" {
		t.Fatalf("unexpected alias match: name=%q aliases=%#v ok=%t", name, aliases, ok)
	}
	if _, _, ok := resolveCandidate("Unknown", []string{"Nobody"}, []string{"Alex"}); ok {
		t.Fatal("expected unmatched candidate to return false")
	}
}

func TestMergeObservationInitialIdempotentAndRunningAverage(t *testing.T) {
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

	first := mergeObservation(models.PersonTopicModel{UserID: "u1", PersonID: "p1", TopicID: "t1"}, observationPair{
		Niceness:        0.8,
		Readiness:       0.6,
		Competence:      0.9,
		Capacity:        0.4,
		Confidence:      0.8,
		EvidenceSummary: "Quick API review",
		LastObservedAt:  t1.Format(time.RFC3339),
	}, "mem-1")
	if first.EvidenceCount != 1 || first.Niceness != 0.8 || first.LastObservedAt == nil || !first.LastObservedAt.Equal(t1) {
		t.Fatalf("unexpected initial merged model: %#v", first)
	}

	duplicate := mergeObservation(first, observationPair{
		Niceness:   0.1,
		Confidence: 0.1,
	}, "mem-1")
	if duplicate.EvidenceCount != 1 || duplicate.Niceness != 0.8 {
		t.Fatalf("duplicate memory ID should be idempotent, got %#v", duplicate)
	}

	second := mergeObservation(first, observationPair{
		Niceness:        0.6,
		Readiness:       0.8,
		Competence:      0.9,
		Capacity:        0.2,
		Confidence:      0.9,
		EvidenceSummary: "Tightly scoped ask",
		LastObservedAt:  t2.Format(time.RFC3339),
	}, "mem-2")
	if second.EvidenceCount != 2 {
		t.Fatalf("expected evidence count 2, got %d", second.EvidenceCount)
	}
	if math.Abs(second.Niceness-0.7) > 1e-9 || math.Abs(second.Readiness-0.7) > 1e-9 || math.Abs(second.Capacity-0.3) > 1e-9 || math.Abs(second.Confidence-0.85) > 1e-9 {
		t.Fatalf("unexpected averaged scores: %#v", second)
	}
	if second.LastObservedAt == nil || !second.LastObservedAt.Equal(t2) {
		t.Fatalf("expected latest timestamp %v, got %v", t2, second.LastObservedAt)
	}
	ids := extractEvidenceMemoryIDs(second.Metadata)
	if len(ids) != 2 || ids[0] != "mem-1" || ids[1] != "mem-2" {
		t.Fatalf("unexpected evidence IDs: %#v", ids)
	}
}

func TestSafeSummaryAndBands(t *testing.T) {
	summary := safeSummary("Alex", "api_review", models.PersonTopicModel{
		Niceness:      0.85,
		Readiness:     0.5,
		Competence:    0.9,
		Capacity:      0.25,
		Confidence:    0.80,
		EvidenceCount: 3,
	})
	for _, want := range []string{
		"Alex on api_review:",
		"niceness high",
		"readiness mixed",
		"competence high",
		"capacity low",
		"confidence=0.8",
		"evidence_count=3",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary %q missing %q", summary, want)
		}
	}
}

func TestExtractObservationRepairsMalformedJSON(t *testing.T) {
	client := &fakeLLMClient{
		responses: []llm.GenerateResponse{
			{OutputText: "{bad json"},
			{OutputText: `{"pairs":[{"person_name":"Alex","topic_name":"api_review","niceness":0.8,"readiness":0.7,"competence":0.9,"capacity":0.4,"confidence":0.85}]}`},
		},
	}
	svc := NewService(config.Config{OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"}}, nil, client)
	obs, err := svc.extractObservation(context.Background(), models.MemoryItem{
		RawText: "Alex likes short API reviews.",
		Summary: "Alex likes short API reviews.",
		People:  []string{"Alex"},
		Topics:  []string{"api_review"},
	})
	if err != nil {
		t.Fatalf("extractObservation repair failed: %v", err)
	}
	if client.calls != 2 {
		t.Fatalf("expected 2 LLM calls (extract + repair), got %d", client.calls)
	}
	if len(obs.Pairs) != 1 || obs.Pairs[0].PersonName != "Alex" {
		t.Fatalf("unexpected repaired pairs: %#v", obs)
	}
}

func TestServiceValidationWithoutPool(t *testing.T) {
	svc := NewService(config.Config{}, nil, &fakeLLMClient{})
	if err := svc.ObserveMemory(context.Background(), models.MemoryItem{People: []string{"Alex"}, Topics: []string{"api"}}); err != nil {
		t.Fatalf("expected nil pool ObserveMemory no-op, got %v", err)
	}
	if lines, err := svc.BuildPromptContext(context.Background(), "user-1", []string{"Alex"}, []string{"api"}, 5); err != nil || lines != nil {
		t.Fatalf("expected nil pool BuildPromptContext nil, got %v %v", lines, err)
	}
	for _, call := range []func() error{
		func() error { _, err := svc.GetPersonProfile(context.Background(), "p1", "", ""); return err },
		func() error {
			_, err := svc.UpdatePersonModel(context.Background(), "p1", UpdatePersonModelParams{})
			return err
		},
	} {
		var svcErr *Error
		if err := call(); !errors.As(err, &svcErr) || svcErr.StatusCode != http.StatusInternalServerError || svcErr.Code != "postgres_disabled" {
			t.Fatalf("expected postgres_disabled error, got %v", err)
		}
	}
	if ids := extractEvidenceMemoryIDs(json.RawMessage(`not-json`)); ids != nil {
		t.Fatalf("expected nil for invalid metadata JSON, got %#v", ids)
	}
}

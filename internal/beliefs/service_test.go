package beliefs

import (
	"context"
	"encoding/json"
	"errors"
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

func TestParseObservationNormalizesAndFilters(t *testing.T) {
	raw := `{"beliefs":[
		{"claim":"  ","topic_name":"api","stance":"supports","confidence":0.9},
		{"claim":"Alex prefers narrow API reviews.","topic_name":"api_review","topic_aliases":["API"," api ","review"],"stance":"SUPPORT","confidence":1.4,"evidence_summary":"Confirmed in review"},
		{"claim":"Cutover needs more time.","topic_name":"migration","stance":"refutes","confidence":-0.3}
	]}`
	got, err := parseObservation(raw)
	if err != nil {
		t.Fatalf("parseObservation failed: %v", err)
	}
	if len(got.Beliefs) != 2 {
		t.Fatalf("expected 2 non-empty beliefs, got %d", len(got.Beliefs))
	}
	if got.Beliefs[0].Stance != "supports" || got.Beliefs[0].Confidence != 1.0 {
		t.Fatalf("unexpected first belief: %#v", got.Beliefs[0])
	}
	if len(got.Beliefs[0].TopicAliases) != 2 {
		t.Fatalf("expected deduplicated topic aliases, got %#v", got.Beliefs[0].TopicAliases)
	}
	if got.Beliefs[1].Stance != "contradicts" || got.Beliefs[1].Confidence != 0.0 {
		t.Fatalf("unexpected second belief: %#v", got.Beliefs[1])
	}
}

func TestMergeBeliefObservationHandlesNewIdempotentReinforceAndConflict(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	created := mergeBeliefObservation(models.Belief{}, beliefObservation{
		Claim:           "Rollout needs extra QA",
		Stance:          "supports",
		Confidence:      0.8,
		EvidenceSummary: "QA slipped 4 days",
	}, "mem-1", now)
	if created.Claim != "Rollout needs extra QA" || created.Stance != "supports" || created.Confidence != 0.8 {
		t.Fatalf("unexpected created belief: %#v", created)
	}
	if len(created.EvidenceMemoryIDs) != 1 || created.EvidenceMemoryIDs[0] != "mem-1" {
		t.Fatalf("unexpected evidence IDs: %#v", created.EvidenceMemoryIDs)
	}

	// Simulate persisted belief with user ID populated.
	created.UserID = "user-1"
	duplicate := mergeBeliefObservation(created, beliefObservation{
		Claim:      "Rollout needs extra QA",
		Stance:     "contradicts",
		Confidence: 0.9,
	}, "mem-1", now.Add(time.Hour))
	if duplicate.Stance != "supports" || len(duplicate.EvidenceMemoryIDs) != 1 {
		t.Fatalf("duplicate memory ID should be idempotent, got %#v", duplicate)
	}

	reinforced := mergeBeliefObservation(created, beliefObservation{
		Claim:           "Rollout needs extra QA",
		Stance:          "supports",
		Confidence:      1.0,
		EvidenceSummary: "Rehearsal delayed",
	}, "mem-2", now.Add(time.Hour))
	if reinforced.Stance != "supports" || reinforced.Confidence != 0.9 || len(reinforced.EvidenceMemoryIDs) != 2 {
		t.Fatalf("unexpected reinforced belief: %#v", reinforced)
	}
	if hasContradiction(reinforced.Metadata) {
		t.Fatal("reinforcing observation should not mark contradiction")
	}

	conflicted := mergeBeliefObservation(reinforced, beliefObservation{
		Claim:           "Rollout needs extra QA",
		Stance:          "contradicts",
		Confidence:      0.9,
		EvidenceSummary: "Rehearsal passed quickly",
	}, "mem-3", now.Add(2*time.Hour))
	if conflicted.Stance != "unknown" {
		t.Fatalf("expected conflicting stance to become unknown, got %q", conflicted.Stance)
	}
	if conflicted.Confidence > 0.6 {
		t.Fatalf("expected conflicting confidence to be capped at 0.6, got %v", conflicted.Confidence)
	}
	if !hasContradiction(conflicted.Metadata) {
		t.Fatal("expected contradiction_detected in metadata")
	}
	if len(conflicted.EvidenceMemoryIDs) != 3 {
		t.Fatalf("expected 3 evidence IDs, got %#v", conflicted.EvidenceMemoryIDs)
	}
}

func TestSummarizeBeliefFormatsTopicAndContradiction(t *testing.T) {
	view := BeliefView{
		Belief: models.Belief{
			Claim:             "Alex prefers async reviews",
			Stance:            "supports",
			Confidence:        0.80,
			EvidenceMemoryIDs: []string{"m1", "m2"},
		},
		Topic:            models.Topic{Name: "api_review"},
		HasContradiction: false,
	}
	summary := summarizeBelief(view)
	if !strings.Contains(summary, `api_review: claim "Alex prefers async reviews" is currently supported (confidence=0.8, evidence_count=2).`) {
		t.Fatalf("unexpected summary: %q", summary)
	}

	view.Topic = models.Topic{}
	view.Belief.Stance = "unknown"
	view.HasContradiction = true
	contradicted := summarizeBelief(view)
	if !strings.HasPrefix(contradicted, "general: ") || !strings.Contains(contradicted, "Conflicting evidence exists") {
		t.Fatalf("unexpected contradicted summary: %q", contradicted)
	}
}

func TestExtractObservationRepairsMalformedJSON(t *testing.T) {
	client := &fakeLLMClient{
		responses: []llm.GenerateResponse{
			{OutputText: "not valid json"},
			{OutputText: `{"beliefs":[{"claim":"Dana wants quantified risk","topic_name":"risk","stance":"supports","confidence":0.85}]}`},
		},
	}
	svc := NewService(config.Config{OpenAI: config.OpenAIConfig{ChatModel: "gpt-4.1-mini"}}, nil, client)
	obs, err := svc.extractObservation(context.Background(), models.MemoryItem{
		RawText: "Dana wants quantified risk.",
		Summary: "Dana wants quantified risk.",
		Topics:  []string{"risk"},
	})
	if err != nil {
		t.Fatalf("extractObservation repair failed: %v", err)
	}
	if client.calls != 2 {
		t.Fatalf("expected 2 LLM calls (extract + repair), got %d", client.calls)
	}
	if len(obs.Beliefs) != 1 || obs.Beliefs[0].Claim != "Dana wants quantified risk" {
		t.Fatalf("unexpected repaired observation: %#v", obs)
	}
}

func TestServiceValidationWithoutPool(t *testing.T) {
	svc := NewService(config.Config{}, nil, &fakeLLMClient{})
	if err := svc.ObserveMemory(context.Background(), models.MemoryItem{MemoryType: "belief_update"}); err != nil {
		t.Fatalf("expected nil pool ObserveMemory no-op, got %v", err)
	}
	if lines, err := svc.BuildPromptContext(context.Background(), "user-1", []string{"api"}, 5); err != nil || lines != nil {
		t.Fatalf("expected nil pool BuildPromptContext nil, got %v %v", lines, err)
	}
	_, err := svc.ListBeliefs(context.Background(), ListBeliefsParams{Limit: 10})
	var svcErr *Error
	if !errors.As(err, &svcErr) || svcErr.StatusCode != http.StatusInternalServerError || svcErr.Code != "postgres_disabled" {
		t.Fatalf("expected postgres_disabled error, got %v", err)
	}
}

func TestBeliefHelpers(t *testing.T) {
	if !isBeliefBearingMemoryType("belief_update") || !isBeliefBearingMemoryType("OUTCOME") || isBeliefBearingMemoryType("person_preference") {
		t.Fatal("unexpected isBeliefBearingMemoryType classification")
	}
	if !stancesConflict("supports", "contradicts") || stancesConflict("supports", "unknown") || stancesConflict("supports", "supports") {
		t.Fatal("unexpected stancesConflict result")
	}
	if got := mergeStance("unknown", "weakens"); got != "weakens" {
		t.Fatalf("mergeStance = %q, want weakens", got)
	}
	if got := mergeStance("supports", "weakens"); got != "unknown" {
		t.Fatalf("mergeStance = %q, want unknown", got)
	}
	if got := matchCandidate("API Review", []string{"api review", "migration"}); got != "api review" {
		t.Fatalf("matchCandidate = %q", got)
	}
	if hasContradiction(json.RawMessage(`not-json`)) {
		t.Fatal("malformed metadata should not report contradiction")
	}
}

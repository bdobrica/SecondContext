package scenarios

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/bdobrica/SecondContext/internal/prompts"
)

type stubScenarioLLM struct {
	responses []llm.GenerateResponse
	calls     int
}

func (s *stubScenarioLLM) Generate(context.Context, llm.GenerateRequest) (llm.GenerateResponse, error) {
	if s.calls >= len(s.responses) {
		return llm.GenerateResponse{}, nil
	}
	resp := s.responses[s.calls]
	s.calls++
	return resp, nil
}

func (s *stubScenarioLLM) Embed(context.Context, llm.EmbedRequest) (llm.EmbedResponse, error) {
	return llm.EmbedResponse{}, nil
}

func (s *stubScenarioLLM) Chat(context.Context, llm.ChatRequest, func(json.RawMessage) error) (llm.ChatResult, error) {
	return llm.ChatResult{}, nil
}

func TestRenderPlanRiskSummaryUsesExecutiveSummaryFormat(t *testing.T) {
	plan := Plan{
		RecommendedStrategyID:   "risk_summary",
		RecommendationRationale: "It keeps the summary grounded while still highlighting the decision tradeoffs Dana cares about.",
		Strategies: []Strategy{
			{
				ID:                  "risk_summary",
				Label:               "Grounded risk summary",
				MessageDraft:        "Dana, migration risk is elevated because QA slipped by four days and cutover rehearsals exposed extra dependencies. We should quantify schedule and resource impacts before deciding on schedule changes.",
				PredictedResponse:   "Please bring me the quantified tradeoffs before we change the schedule.",
				Benefits:            []string{"Keeps the message grounded in known facts", "Calls out the next metrics to quantify"},
				Risks:               []string{"Still needs follow-up data for precise tradeoffs"},
				LikelihoodOfSuccess: 0.82,
				FallbackOption:      "If exact metrics are still missing, provide a short qualitative summary and a plan for collecting them.",
			},
			{
				ID:                  "heavier",
				Label:               "Detailed committee brief",
				MessageDraft:        "Prepare a longer briefing for the steering committee with explicit risk drivers and open questions.",
				LikelihoodOfSuccess: 0.61,
				FallbackOption:      "Condense the briefing into a shorter executive note.",
			},
		},
	}

	output := RenderPlan(&prompts.ContextPacket{
		Mode:   prompts.ResponseModeCommunicationAdvice,
		Goal:   "assess_risk",
		Query:  "Summarize the current migration risk for the steering committee and tell me what to emphasize to Dana.",
		Topics: []string{"migration", "risk_quantification"},
	}, plan)

	for _, expected := range []string{"Executive summary:", "Why this framing:", "What to emphasize:", "Watchouts:", "Alternative framings:"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("expected output to contain %q, got %s", expected, output)
		}
	}
	for _, unexpected := range []string{"Recommended approach:", "Predicted response:", "likelihood"} {
		if strings.Contains(strings.ToLower(output), strings.ToLower(unexpected)) {
			t.Fatalf("did not expect %q in output %s", unexpected, output)
		}
	}
}

func TestRenderPlanDecisionSummaryOmitsLikelihoods(t *testing.T) {
	plan := Plan{
		RecommendedStrategyID:   "briefing",
		RecommendationRationale: "It is the clearest summary for an upcoming steering committee briefing.",
		Strategies: []Strategy{{
			ID:                  "briefing",
			Label:               "Briefing note",
			MessageDraft:        "Summarize the current risk drivers and ask the committee to confirm the mitigation path.",
			PredictedResponse:   "Please bring the final tradeoff analysis.",
			Benefits:            []string{"Clear"},
			Risks:               []string{"Needs follow-up data"},
			LikelihoodOfSuccess: 0.74,
			FallbackOption:      "Shorten to a one-paragraph note.",
		}},
	}

	output := RenderPlan(&prompts.ContextPacket{
		Mode:   prompts.ResponseModeScenarioGeneration,
		Goal:   "prepare_meeting",
		Query:  "Prepare me for a steering committee briefing on migration risk.",
		Topics: []string{"migration"},
	}, plan)

	for _, unexpected := range []string{"Likelihood of success:", "(likelihood"} {
		if strings.Contains(output, unexpected) {
			t.Fatalf("did not expect %q in output %s", unexpected, output)
		}
	}
	if !strings.Contains(output, "Recommended strategy:") {
		t.Fatalf("expected standard scenario heading, got %s", output)
	}
}

func TestRenderPlanKeepsLikelihoodsForNonSummaryAdvice(t *testing.T) {
	plan := Plan{
		RecommendedStrategyID:   "scoped",
		RecommendationRationale: "It best matches Alex's preferences.",
		Strategies: []Strategy{{
			ID:                  "scoped",
			Label:               "Scoped ask",
			MessageDraft:        "Ask Alex to review only the API section.",
			PredictedResponse:   "I can do that.",
			LikelihoodOfSuccess: 0.79,
			FallbackOption:      "Reduce scope further.",
		}},
	}

	output := RenderPlan(&prompts.ContextPacket{
		Mode:   prompts.ResponseModeCommunicationAdvice,
		Goal:   "get_review",
		Query:  "Help me ask Alex to review the proposal.",
		People: []string{"Alex"},
		Topics: []string{"api_review"},
	}, plan)

	if !strings.Contains(output, "Recommended approach:") || !strings.Contains(output, "likelihood 79%") {
		t.Fatalf("expected standard communication-advice rendering with likelihood, got %s", output)
	}
}

func TestServiceGenerateRepairsBlankStrategiesAndHandlesFencedJSON(t *testing.T) {
	packet := &prompts.ContextPacket{Mode: prompts.ResponseModeCommunicationAdvice, Goal: "get_review"}

	// Blank/drifted strategy fields must trigger repair instead of panicking on strategies[0],
	// and usage from both calls must be accumulated.
	repairing := &stubScenarioLLM{responses: []llm.GenerateResponse{
		{OutputText: `{"strategies":[{"title":"WrongKey","draft":"Ignored"}]}`, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}},
		{OutputText: `{"strategies":[{"id":"s1","label":"Scoped ask","message_draft":"Please review the API section."}]}`, Usage: llm.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30}},
	}}
	res, err := NewService(config.Config{}, repairing).Generate(context.Background(), "test-model", packet, "")
	if err != nil {
		t.Fatalf("expected repair to succeed, got %v", err)
	}
	if repairing.calls != 2 || res.LLMResponse.Usage.TotalTokens != 45 {
		t.Fatalf("unexpected calls/usage: calls=%d usage=%+v", repairing.calls, res.LLMResponse.Usage)
	}

	// Persistent blank strategies must return an error rather than panicking.
	alwaysBlank := &stubScenarioLLM{responses: []llm.GenerateResponse{
		{OutputText: `{"strategies":[{}]}`},
		{OutputText: `{"strategies":[{}]}`},
	}}
	if _, err := NewService(config.Config{}, alwaysBlank).Generate(context.Background(), "test-model", packet, ""); err == nil {
		t.Fatal("expected error for blank strategies after repair")
	}

	// Markdown-fenced valid JSON should parse directly without a repair call.
	fenced := &stubScenarioLLM{responses: []llm.GenerateResponse{
		{OutputText: "```json\n{\"strategies\":[{\"id\":\"s1\",\"label\":\"Direct\",\"message_draft\":\"Hi Alex.\"}]}\n```"},
	}}
	if _, err := NewService(config.Config{}, fenced).Generate(context.Background(), "test-model", packet, ""); err != nil || fenced.calls != 1 {
		t.Fatalf("expected fenced JSON parsed in 1 call, calls=%d err=%v", fenced.calls, err)
	}

	// RenderPlan and summarizeSentence must remain panic-free and UTF-8 safe.
	_ = RenderPlan(packet, Plan{})
	summary := summarizeSentence(strings.Repeat("日本語", 60))
	if !utf8.ValidString(summary) {
		t.Fatalf("summarizeSentence produced invalid UTF-8: %q", summary)
	}
}

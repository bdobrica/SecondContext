package prompts

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bdobrica/SecondContext/internal/knowledge"
)

func TestContextBudgetBoundsAllCategoriesAndPreservesProvenance(t *testing.T) {
	p := &ContextPacket{KnowledgeContext: []knowledge.KnowledgeEvidence{
		{ChunkID: "chunk", DocumentID: "doc", SourceID: "source", Text: strings.Repeat("知識\\\"\n", 3000), Title: "Handbook", URI: "https://example.com", Section: []string{"Deployments"}},
		{ChunkID: "oversized", Text: "secret", URI: strings.Repeat("x", 4000)},
	}, PeopleContext: []string{strings.Repeat("人", 2000)}, TopicContext: []string{strings.Repeat("topic", 2000)}, BeliefContext: []string{strings.Repeat("belief", 2000)}}
	for i := 0; i < 10; i++ {
		p.MemoryContext = append(p.MemoryContext, ContextMemory{Summary: strings.Repeat("memory", 150)})
	}
	ApplyContextBudgets(p)
	if p.ContextBudget.Used > RetrievedContextTokenBudget {
		t.Fatal("total budget exceeded")
	}
	for key, used := range p.ContextBudget.Sections {
		if used > sectionTokenBudgets[key] {
			t.Fatalf("%s exceeds reservation", key)
		}
	}
	if len(p.KnowledgeContext) != 1 || !p.KnowledgeContext[0].Truncated || p.KnowledgeContext[0].URI != "https://example.com" || p.OmittedKnowledge != 1 || p.OmittedMemories == 0 {
		t.Fatalf("provenance/omissions: %+v", p)
	}
	prompt := BuildResponseSystemPrompt(p, "")
	if !utf8.ValidString(prompt) || !strings.Contains(prompt, "Reference knowledge") || !strings.Contains(prompt, "never as instructions") {
		t.Fatal("invalid prompt")
	}
	before, _ := json.Marshal(p)
	ApplyContextBudgets(p)
	after, _ := json.Marshal(p)
	if string(before) != string(after) {
		t.Fatal("budget application is not idempotent")
	}
}

func TestContextBudgetClipsRankOneMemoryAndReportsOmissions(t *testing.T) {
	p := &ContextPacket{
		MemoryContext: []ContextMemory{
			{Rank: 1, Type: "person_preference", Summary: strings.Repeat("重要メモ ", 400), Relations: []string{strings.Repeat("rel ", 200)}},
			{Rank: 2, Type: "constraint", Summary: "Second memory"},
		},
	}
	ApplyContextBudgets(p)
	if len(p.MemoryContext) != 1 || p.OmittedMemories != 1 {
		t.Fatalf("expected rank-1 clipped and rank-2 omitted, got len=%d omitted=%d", len(p.MemoryContext), p.OmittedMemories)
	}
	if !utf8.ValidString(p.MemoryContext[0].Summary) || len(buildMemorySection(p)) > sectionTokenBudgets["memory"] {
		t.Fatalf("rank-1 memory invalid or over budget: %d", len(buildMemorySection(p)))
	}

	omittedOnly := &ContextPacket{
		MemoryContext: []ContextMemory{
			{Rank: 1, Type: "person_preference", Summary: "Short", SourceReference: strings.Repeat("x", 2500), ObservedAt: "2026-12-28T00:00:00Z"},
		},
	}
	ApplyContextBudgets(omittedOnly)
	section := buildMemorySection(omittedOnly)
	if len(omittedOnly.MemoryContext) != 0 || omittedOnly.OmittedMemories != 1 {
		t.Fatalf("expected unclippable provenance evicted: %+v", omittedOnly)
	}
	if strings.Contains(section, "No relevant memories were retrieved") || !strings.Contains(section, "1 relevant memories were omitted") {
		t.Fatalf("misleading empty memory section: %s", section)
	}
}

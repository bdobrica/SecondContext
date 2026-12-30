package api

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/bdobrica/SecondContext/internal/knowledge"

	beliefsvc "github.com/bdobrica/SecondContext/internal/beliefs"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/bdobrica/SecondContext/internal/modeling"
	"github.com/bdobrica/SecondContext/internal/prompts"
	retrievalsvc "github.com/bdobrica/SecondContext/internal/retrieval"
)

const (
	responseContextMemoryLimit     = 6
	responseContextSummaryChars    = 180
	responseContextPeopleLimit     = 6
	responseContextTopicsLimit     = 6
	responseContextBeliefLimit     = 6
	responseContextCharacterBudget = 2200
)

func (s *Server) buildResponseContext(ctx context.Context, request createResponseRequest, metadata requestMetadata, messages []llm.Message) (*prompts.ContextPacket, error) {
	if parseMemoryCommand(messages).Action != "" {
		return commandPacket(metadata.UserExternalID), nil
	}
	packet := buildBaseContextPacket(request, messages, metadata.UserExternalID)
	if requestDisablesMemory(request) {
		packet.InterpretationStatus = "disabled"
		packet.EvidenceStatus = "disabled"
	}
	if !requestDisablesMemory(request) && s.dbPool != nil {
		s.interpretResponseContext(ctx, packet, request, messages)
	}
	_, explicitPeople := request.Metadata["people"]
	_, explicitTopics := request.Metadata["topics"]
	_, explicitMode := request.Metadata["memory_mode"]
	packet.UseStructuredModels = explicitPeople || explicitTopics || explicitMode
	packet.FilterPeople = explicitPeople
	packet.FilterTopics = explicitTopics
	// The two branches mutate separate packets, then merge after both complete.
	// Memory/embedding failure cannot suppress reference retrieval (or vice versa).
	knowledgePacket := *packet
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.populateKnowledgeContext(ctx, &knowledgePacket, request)
	}()
	var err error
	if !requestDisablesMemory(request) {
		err = s.populateResponseContext(ctx, packet)
	}
	<-done
	packet.KnowledgeContext = knowledgePacket.KnowledgeContext
	packet.KnowledgeStatus = knowledgePacket.KnowledgeStatus
	prompts.ApplyContextBudgets(packet)
	selected := map[string]bool{}
	for _, m := range packet.MemoryContext {
		selected[m.ID] = true
	}
	for id := range packet.EvidenceReasons {
		if !selected[id] {
			delete(packet.EvidenceReasons, id)
		}
	}
	return packet, err
}

func buildBaseContextPacket(request createResponseRequest, messages []llm.Message, defaultUserExternalID string) *prompts.ContextPacket {
	metadata := request.Metadata
	mode := resolveResponseMode(stringFromMap(metadata, "memory_mode"))
	if requestDisablesMemory(request) {
		mode = prompts.ResponseModeNormalAnswer
	}
	return &prompts.ContextPacket{
		Mode:           mode,
		Goal:           stringFromMap(metadata, "goal"),
		Query:          collectUserQuery(messages),
		UserExternalID: strings.TrimSpace(defaultUserExternalID),
		People:         uniqueStrings(stringSliceFromMap(metadata, "people")),
		Topics:         uniqueStrings(stringSliceFromMap(metadata, "topics")),
	}
}

func (s *Server) populateResponseContext(ctx context.Context, packet *prompts.ContextPacket) error {
	if packet == nil || s.dbPool == nil {
		return nil
	}
	if strings.TrimSpace(firstNonEmpty(packet.Query, packet.Goal)) == "" {
		return nil
	}

	if packet.IdentityUncertain {
		packet.EvidenceStatus = "identity_unresolved"
		return nil
	}
	// Inferred labels are hints. Only explicit metadata retains hard filters.
	var people, topics []string
	if packet.FilterPeople {
		people = packet.People
	}
	if packet.FilterTopics {
		topics = packet.Topics
	}
	results, err := retrievalsvc.NewService(s.cfg, s.dbPool, s.llm).Search(ctx, retrievalsvc.SearchParams{
		Query:          firstNonEmpty(packet.Query, packet.Goal),
		Goal:           packet.Goal,
		UserExternalID: packet.UserExternalID,
		People:         people,
		Topics:         topics,
		Limit:          responseContextMemoryLimit,
	})
	if err != nil {
		packet.EvidenceStatus = "unavailable"
		return err
	}

	results = s.selectContextEvidence(ctx, packet, results)
	packet.MemoryContext, packet.OmittedMemories = buildMemoryContext(results)
	if !packet.UseStructuredModels || packet.IdentityUncertain {
		// The conversational path uses current source-backed evidence, not derived
		// person/belief models that may outlive a correction.
		return nil
	}
	modelContext, err := modeling.NewService(s.cfg, s.dbPool, s.llm).BuildPromptContext(ctx, packet.UserExternalID, collectContextPeople(packet, results), collectContextTopics(packet, results), responseContextPeopleLimit)
	if err == nil {
		packet.PeopleContext = buildPeopleContext(packet, modelContext, results)
	} else {
		packet.PeopleContext = buildPeopleContext(packet, nil, results)
	}
	packet.TopicContext = buildTopicContext(packet, results)
	beliefContext, err := beliefsvc.NewService(s.cfg, s.dbPool, s.llm).BuildPromptContext(ctx, packet.UserExternalID, collectContextTopics(packet, results), responseContextBeliefLimit)
	if err == nil {
		packet.BeliefContext = beliefContext
	}

	return nil
}

func buildMemoryContext(results []retrievalsvc.Result) ([]prompts.ContextMemory, int) {
	if len(results) == 0 {
		return nil, 0
	}

	memories := make([]prompts.ContextMemory, 0, minInt(responseContextMemoryLimit, len(results)))
	seen := make(map[string]struct{})
	usedChars := 0
	omitted := 0
	for _, result := range results {
		key := strings.ToLower(strings.TrimSpace(result.Memory.Summary))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(result.Memory.RawText))
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}

		summary := truncateText(firstNonEmpty(strings.TrimSpace(result.Memory.Summary), strings.TrimSpace(result.Memory.RawText)), responseContextSummaryChars)
		candidateChars := usedChars + len(summary)
		if len(memories) >= responseContextMemoryLimit || candidateChars > responseContextCharacterBudget {
			omitted++
			continue
		}
		usedChars = candidateChars
		var provenance struct {
			Definition      string         `json:"definition"`
			Data            map[string]any `json:"data"`
			CorrectedAt     string         `json:"corrected_at"`
			ObservedAt      string         `json:"observed_at"`
			Speaker         string         `json:"speaker"`
			MeetingDate     string         `json:"meeting_date"`
			SourceTitle     string         `json:"title"`
			Evidence        string         `json:"evidence"`
			SourceReference string         `json:"source_reference"`
			TimeScope       string         `json:"time_scope"`
		}
		_ = json.Unmarshal(result.Memory.Metadata, &provenance)
		state, relations := observationWorkingContext(result.Memory.Metadata)
		memories = append(memories, prompts.ContextMemory{
			Definition: provenance.Definition, Data: provenance.Data,
			WorkingState: state, Relations: relations,
			Speaker: provenance.Speaker, MeetingDate: provenance.MeetingDate, SourceTitle: provenance.SourceTitle, CorrectedAt: provenance.CorrectedAt, ObservedAt: provenance.ObservedAt, Evidence: provenance.Evidence, SourceReference: provenance.SourceReference, TimeScope: provenance.TimeScope,
			ID:         result.Memory.ID,
			Rank:       result.Rank,
			Type:       result.Memory.MemoryType,
			Summary:    summary,
			People:     uniqueStrings(result.Memory.People),
			Topics:     uniqueStrings(result.Memory.Topics),
			Confidence: result.Memory.Confidence,
			Scores: prompts.ContextScores{
				Final:         result.Scores.Final,
				Retrieval:     result.Scores.Retrieval,
				Recency:       result.Scores.Recency,
				GoalRelevance: result.Scores.GoalRelevance,
			},
		})
	}

	return memories, omitted
}

func buildPeopleContext(packet *prompts.ContextPacket, modelContext []string, results []retrievalsvc.Result) []string {
	context := make([]string, 0, responseContextPeopleLimit)
	seen := make(map[string]struct{})
	for _, line := range modelContext {
		key := strings.ToLower(strings.TrimSpace(line))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		context = append(context, line)
		if len(context) >= responseContextPeopleLimit {
			return context
		}
	}

	for _, person := range append([]string{}, packet.People...) {
		for _, result := range results {
			if !containsFold(result.Memory.People, person) {
				continue
			}
			line := person + ": " + truncateText(result.Memory.Summary, 120)
			if _, ok := seen[strings.ToLower(line)]; ok {
				continue
			}
			seen[strings.ToLower(line)] = struct{}{}
			context = append(context, line)
			if len(context) >= responseContextPeopleLimit {
				return context
			}
			break
		}
	}
	for _, result := range results {
		for _, person := range result.Memory.People {
			line := person + ": " + truncateText(result.Memory.Summary, 120)
			if _, ok := seen[strings.ToLower(line)]; ok {
				continue
			}
			seen[strings.ToLower(line)] = struct{}{}
			context = append(context, line)
			if len(context) >= responseContextPeopleLimit {
				return context
			}
		}
	}

	return context
}

func collectContextPeople(packet *prompts.ContextPacket, results []retrievalsvc.Result) []string {
	people := append([]string{}, packet.People...)
	for _, result := range results {
		people = append(people, result.Memory.People...)
	}

	return uniqueStrings(people)
}

func collectContextTopics(packet *prompts.ContextPacket, results []retrievalsvc.Result) []string {
	topics := append([]string{}, packet.Topics...)
	for _, result := range results {
		topics = append(topics, result.Memory.Topics...)
	}

	return uniqueStrings(topics)
}

func buildTopicContext(packet *prompts.ContextPacket, results []retrievalsvc.Result) []string {
	context := make([]string, 0, responseContextTopicsLimit)
	seen := make(map[string]struct{})
	for _, topic := range append([]string{}, packet.Topics...) {
		for _, result := range results {
			if !containsFold(result.Memory.Topics, topic) {
				continue
			}
			line := topic + ": " + truncateText(result.Memory.Summary, 120)
			if _, ok := seen[strings.ToLower(line)]; ok {
				continue
			}
			seen[strings.ToLower(line)] = struct{}{}
			context = append(context, line)
			if len(context) >= responseContextTopicsLimit {
				return context
			}
			break
		}
	}
	for _, result := range results {
		for _, topic := range result.Memory.Topics {
			line := topic + ": " + truncateText(result.Memory.Summary, 120)
			if _, ok := seen[strings.ToLower(line)]; ok {
				continue
			}
			seen[strings.ToLower(line)] = struct{}{}
			context = append(context, line)
			if len(context) >= responseContextTopicsLimit {
				return context
			}
		}
	}

	return context
}

func resolveResponseMode(raw string) prompts.ResponseMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "social_strategy", "communication_advice", "communication":
		return prompts.ResponseModeCommunicationAdvice
	case "scenario_generation", "scenario", "scenarios":
		return prompts.ResponseModeScenarioGeneration
	default:
		return prompts.ResponseModeNormalAnswer
	}
}

func collectUserQuery(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" && strings.TrimSpace(messages[i].Content) != "" {
			return knowledge.ClipUTF8(strings.TrimSpace(messages[i].Content), 3000)
		}
	}
	return ""
}

func stringSliceFromMap(values map[string]any, key string) []string {
	if values == nil {
		return nil
	}
	raw, ok := values[key]
	if !ok {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		return uniqueStrings(typed)
	case []any:
		result := make([]string, 0, len(typed))
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				continue
			}
			result = append(result, value)
		}
		return uniqueStrings(result)
	default:
		return nil
	}
}

func uniqueStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{})
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, trimmed)
	}

	return result
}

func truncateText(value string, limit int) string {
	trimmed := strings.TrimSpace(value)
	if limit <= 0 || len(trimmed) <= limit {
		return trimmed
	}
	if limit <= 3 {
		return knowledge.ClipUTF8(trimmed, limit)
	}

	return knowledge.ClipUTF8(trimmed, limit-3) + "..."
}

func containsFold(values []string, target string) bool {
	target = strings.TrimSpace(target)
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}

	return false
}

func minInt(left, right int) int {
	if left < right {
		return left
	}

	return right
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}

	return ""
}

func requestDisablesKnowledge(request createResponseRequest) bool {
	return request.DisableKnowledge || boolFromMap(request.Metadata, "disable_knowledge")
}

func (s *Server) populateKnowledgeContext(ctx context.Context, packet *prompts.ContextPacket, request createResponseRequest) {
	if requestDisablesKnowledge(request) {
		packet.KnowledgeStatus = "disabled"
		return
	}
	if s.knowledge == nil {
		return
	}
	query := firstNonEmpty(packet.Query, packet.Goal)
	if query == "" {
		return
	}
	limit := s.cfg.Knowledge.Limit
	if limit == 0 {
		limit = 4
	}
	evidence, err := s.knowledge.Search(ctx, packet.UserExternalID, query, request.KnowledgeFilters, limit)
	if err != nil {
		packet.KnowledgeStatus = knowledge.ErrorCode(err)
		s.logger.Warn("knowledge retrieval degraded", "code", packet.KnowledgeStatus)
		if packet.KnowledgeStatus == "partial" {
			packet.KnowledgeContext = evidence
		}
		return
	}
	packet.KnowledgeStatus = "ready"
	packet.KnowledgeContext = evidence
}

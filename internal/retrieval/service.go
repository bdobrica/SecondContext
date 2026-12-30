package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/db"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/bdobrica/SecondContext/internal/models"
	"github.com/bdobrica/SecondContext/internal/qdrant"
	"github.com/bdobrica/SecondContext/internal/scoring"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultSearchLimit    = 10
	MaxSearchLimit        = 50
	MaxCandidateLimit     = 200
	MaxPrefetchLimit      = 600
	candidateLimitFactor  = 4
	minimumCandidateLimit = 20
)

type Service struct {
	cfg    config.Config
	pool   *pgxpool.Pool
	llm    llm.Client
	qdrant *qdrant.Client
}

type Error struct {
	StatusCode int
	Message    string
	Type       string
	Code       string
	Param      string
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}

	return e.Message
}

type SearchParams struct {
	ResolvedUserID      string // Internal worker identity; avoids creating a user outside the subject fence.
	Query               string
	Goal                string
	UserExternalID      string
	MemoryType          string
	People              []string
	Topics              []string
	ConfidenceThreshold *float64
	IncludeHistorical   bool // Internal candidate comparison; public recall uses the working view.
	IncludeExpired      bool
	Limit               int
}

type ScoreBreakdown struct {
	Final                       float64
	Hybrid                      float64
	Dense                       float64
	Sparse                      float64
	Retrieval                   float64
	Recency                     float64
	Importance                  float64
	Utility                     float64
	GoalRelevance               float64
	BeliefImpact                float64
	Confidence                  float64
	MaxSimilarityToHigherRanked float64
}

type Result struct {
	Rank   int
	Memory models.MemoryItem
	Scores ScoreBreakdown
}

func NewService(cfg config.Config, pool *pgxpool.Pool, client llm.Client) *Service {
	return &Service{cfg: cfg, pool: pool, llm: client, qdrant: qdrant.NewClient(cfg.Qdrant)}
}

func (s *Service) Search(ctx context.Context, params SearchParams) ([]Result, error) {
	if params.Limit < 0 || params.Limit > MaxSearchLimit {
		return nil, &Error{StatusCode: http.StatusBadRequest, Message: "limit must be between 1 and 50 when provided", Type: "invalid_request_error", Code: "invalid_limit", Param: "limit"}
	}
	if s.pool == nil {
		return nil, &Error{StatusCode: http.StatusInternalServerError, Message: "postgres is not configured", Type: "server_error", Code: "postgres_disabled"}
	}
	if strings.TrimSpace(params.Query) == "" {
		return nil, &Error{StatusCode: http.StatusBadRequest, Message: "query is required", Type: "invalid_request_error", Code: "missing_query", Param: "query"}
	}

	user := models.User{ID: params.ResolvedUserID}
	var err error
	if user.ID == "" {
		var exists bool
		user, exists, err = s.resolveUserReadOnly(ctx, params.UserExternalID)
		if err != nil {
			return nil, err
		}
		if !exists {
			return []Result{}, nil
		}
	}

	dense, err := s.llm.Embed(ctx, llm.EmbedRequest{Model: s.cfg.OpenAI.EmbeddingModel, Input: strings.TrimSpace(params.Query)})
	if err != nil {
		return nil, &Error{StatusCode: http.StatusBadGateway, Message: "failed to generate query embedding", Type: "server_error", Code: "embedding_failed"}
	}
	sparse := BuildSparseVector(params.Query)
	limit := params.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	candidateLimit := expandedLimit(limit)
	prefetchLimit := expandedPrefetchLimit(candidateLimit)
	now := time.Now().UTC()

	filter := buildFilter(user.ID, params)
	denseResults, err := s.qdrant.SearchDense(ctx, s.cfg.Qdrant.Collection, dense.Vector, candidateLimit, filter)
	if err != nil {
		if qdrant.IsCollectionNotFoundError(err) {
			return []Result{}, nil
		}
		return nil, &Error{StatusCode: http.StatusBadGateway, Message: "dense search failed", Type: "server_error", Code: "dense_search_failed"}
	}
	sparseResults, err := s.qdrant.SearchSparse(ctx, s.cfg.Qdrant.Collection, sparse, candidateLimit, filter)
	if err != nil {
		return nil, &Error{StatusCode: http.StatusBadGateway, Message: "sparse search failed", Type: "server_error", Code: "sparse_search_failed"}
	}
	hybridResults, err := s.qdrant.SearchHybrid(ctx, s.cfg.Qdrant.Collection, dense.Vector, sparse, candidateLimit, prefetchLimit, filter)
	if err != nil {
		return nil, &Error{StatusCode: http.StatusBadGateway, Message: "hybrid search failed", Type: "server_error", Code: "hybrid_search_failed"}
	}
	if len(hybridResults) == 0 {
		return []Result{}, nil
	}

	idScores := make(map[string]ScoreBreakdown, len(hybridResults))
	ids := make([]string, 0, len(hybridResults))
	maxHybrid := 0.0
	for _, result := range hybridResults {
		idScores[result.ID] = ScoreBreakdown{Hybrid: result.Score}
		ids = append(ids, result.ID)
		if result.Score > maxHybrid {
			maxHybrid = result.Score
		}
	}
	for _, result := range denseResults {
		if _, ok := idScores[result.ID]; !ok {
			continue
		}
		breakdown := idScores[result.ID]
		breakdown.Dense = result.Score
		idScores[result.ID] = breakdown
	}
	for _, result := range sparseResults {
		if _, ok := idScores[result.ID]; !ok {
			continue
		}
		breakdown := idScores[result.ID]
		breakdown.Sparse = result.Score
		idScores[result.ID] = breakdown
	}

	repo := db.NewMemoryRepository(s.pool)
	if !params.IncludeHistorical {
		expanded, expandErr := repo.ExpandObservationAncestors(ctx, user.ID, ids)
		if expandErr != nil {
			return nil, expandErr
		}
		ids = mergeExpandedScores(ids, idScores, expanded)
	}
	memories, err := repo.ListByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	if err = repo.AnnotateObservations(ctx, memories); err != nil {
		return nil, err
	}
	byID := make(map[string]models.MemoryItem, len(memories))
	for _, memory := range memories {
		byID[memory.ID] = memory
	}

	goal := firstNonEmpty(params.Goal, params.Query)
	candidates := make([]scoring.Candidate, 0, len(ids))
	for _, id := range ids {
		memory, ok := byID[id]
		if !ok || memory.UserID != user.ID {
			continue
		}
		if !params.IncludeHistorical && MetadataMap(memory.Metadata)["working_state"] == "superseded" {
			continue
		}
		// Expansion must respect explicit caller filters, just like index hits.
		if params.MemoryType != "" && memory.MemoryType != params.MemoryType {
			continue
		}
		if shouldRequirePeopleFilter(params) && !overlap(memory.People, params.People) {
			continue
		}
		if len(params.Topics) > 0 && !overlap(memory.Topics, params.Topics) {
			continue
		}
		if !params.IncludeExpired && memory.ExpiresAt != nil && memory.ExpiresAt.Before(now) {
			continue
		}
		if params.ConfidenceThreshold != nil && memory.Confidence < clampScore(params.ConfidenceThreshold) {
			continue
		}
		scores := idScores[id]
		candidates = append(candidates, scoring.Candidate{
			Memory:         memory,
			RetrievalScore: normalizeByMax(scores.Hybrid, maxHybrid),
			DenseScore:     scores.Dense,
			SparseScore:    scores.Sparse,
			HybridScore:    scores.Hybrid,
			Goal:           goal,
		})
	}

	var ranked []scoring.RankedMemory
	if params.IncludeHistorical {
		ranked = scoring.RankMemoriesAll(candidates, now, s.cfg.Scoring, limit)
	} else {
		ranked = scoring.RankMemories(candidates, now, s.cfg.Scoring, limit)
	}
	results := make([]Result, 0, len(ranked))
	for _, rankedItem := range ranked {
		results = append(results, Result{
			Rank:   rankedItem.Rank,
			Memory: rankedItem.Memory,
			Scores: ScoreBreakdown{
				Final:                       rankedItem.Breakdown.Final,
				Hybrid:                      rankedItem.HybridScore,
				Dense:                       rankedItem.DenseScore,
				Sparse:                      rankedItem.SparseScore,
				Retrieval:                   rankedItem.Breakdown.Retrieval,
				Recency:                     rankedItem.Breakdown.Recency,
				Importance:                  rankedItem.Breakdown.Importance,
				Utility:                     rankedItem.Breakdown.Utility,
				GoalRelevance:               rankedItem.Breakdown.GoalRelevance,
				BeliefImpact:                rankedItem.Breakdown.BeliefImpact,
				Confidence:                  rankedItem.Breakdown.Confidence,
				MaxSimilarityToHigherRanked: rankedItem.Breakdown.MaxSimilarityToHigherRanked,
			},
		})
	}

	return results, nil
}

func buildFilter(userID string, params SearchParams) *qdrant.Filter {
	must := []map[string]any{{
		"key":   "user_id",
		"match": map[string]any{"value": userID},
	}}
	if strings.TrimSpace(params.MemoryType) != "" {
		must = append(must, map[string]any{
			"key":   "type",
			"match": map[string]any{"value": strings.TrimSpace(params.MemoryType)},
		})
	}
	if shouldRequirePeopleFilter(params) {
		must = append(must, map[string]any{
			"key":   "people",
			"match": map[string]any{"any": uniqueValues(params.People)},
		})
	}
	if len(params.Topics) > 0 {
		must = append(must, map[string]any{
			"key":   "topics",
			"match": map[string]any{"any": uniqueValues(params.Topics)},
		})
	}
	if params.ConfidenceThreshold != nil {
		must = append(must, map[string]any{
			"key":   "confidence",
			"range": map[string]any{"gte": clampScore(params.ConfidenceThreshold)},
		})
	}

	return &qdrant.Filter{Must: must}
}

func shouldRequirePeopleFilter(params SearchParams) bool {
	if len(uniqueValues(params.People)) == 0 {
		return false
	}
	if len(uniqueValues(params.Topics)) == 0 {
		return true
	}

	return !isMixedProjectStateStakeholderQuery(params)
}

func isMixedProjectStateStakeholderQuery(params SearchParams) bool {
	text := strings.ToLower(strings.Join([]string{params.Query, params.Goal}, " "))
	if strings.TrimSpace(text) == "" {
		return false
	}

	projectStateCues := []string{
		"summarize",
		"summary",
		"status",
		"current",
		"risk",
		"issue",
		"delay",
		"timeline",
		"migration",
		"launch",
		"rollout",
		"incident",
		"approval",
	}
	stakeholderGuidanceCues := []string{
		"steering committee",
		"committee",
		"board",
		"leadership",
		"stakeholder",
		"what to emphasize",
		"emphasize to",
		"tell me what to emphasize",
	}

	return containsAnyCue(text, projectStateCues) && containsAnyCue(text, stakeholderGuidanceCues)
}

func containsAnyCue(text string, cues []string) bool {
	for _, cue := range cues {
		if strings.Contains(text, cue) {
			return true
		}
	}

	return false
}

func (s *Service) resolveUserReadOnly(ctx context.Context, externalID string) (models.User, bool, error) {
	resolvedExternalID := strings.TrimSpace(externalID)
	if resolvedExternalID == "" {
		if s.cfg.Auth.Enabled {
			return models.User{}, false, &Error{StatusCode: http.StatusUnauthorized, Message: "authentication required", Type: "authentication_error", Code: "authentication_required"}
		}
		resolvedExternalID = s.cfg.Dev.UserExternalID
	}

	user, err := db.NewUserRepository(s.pool).GetByExternalID(ctx, resolvedExternalID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return models.User{}, false, nil
		}
		return models.User{}, false, err
	}
	return user, true, nil
}

func uniqueValues(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{})
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, trimmed)
	}

	return result
}

func clampScore(value *float64) float64 {
	if value == nil {
		return 0
	}
	if *value < 0 {
		return 0
	}
	if *value > 1 {
		return 1
	}

	return *value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

func MetadataMap(raw json.RawMessage) map[string]any {
	values := make(map[string]any)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &values)
	}

	return values
}

func expandedLimit(limit int) int {
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxCandidateLimit/candidateLimitFactor {
		return MaxCandidateLimit
	}
	expanded := limit * candidateLimitFactor
	if expanded > minimumCandidateLimit {
		return expanded
	}

	return minimumCandidateLimit
}

func expandedPrefetchLimit(candidateLimit int) int {
	const factor = 3
	if candidateLimit <= 0 {
		return minimumCandidateLimit * factor
	}
	if candidateLimit > MaxPrefetchLimit/factor {
		return MaxPrefetchLimit
	}
	return candidateLimit * factor
}

func normalizeByMax(value, maxValue float64) float64 {
	if value <= 0 || maxValue <= 0 {
		return 0
	}
	if value >= maxValue {
		return 1
	}

	return value / maxValue
}

func mergeExpandedScores(ids []string, idScores map[string]ScoreBreakdown, expanded []db.ExpandedObservation) []string {
	if len(expanded) == 0 {
		return ids
	}
	original := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		original[id] = struct{}{}
	}
	for _, item := range expanded {
		seedScore, ok := idScores[item.SeedID]
		if !ok {
			continue
		}
		if _, isOriginal := original[item.ID]; isOriginal {
			continue
		}
		existing, exists := idScores[item.ID]
		if !exists {
			ids = append(ids, item.ID)
			idScores[item.ID] = seedScore
		} else if seedScore.Hybrid > existing.Hybrid {
			idScores[item.ID] = seedScore
		}
	}
	return ids
}

func overlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if strings.EqualFold(x, y) {
				return true
			}
		}
	}
	return false
}

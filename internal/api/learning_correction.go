package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bdobrica/SecondContext/internal/db"
	"github.com/bdobrica/SecondContext/internal/llm"
	memsvc "github.com/bdobrica/SecondContext/internal/memory"
	"github.com/bdobrica/SecondContext/internal/models"
	"github.com/bdobrica/SecondContext/internal/qdrant"
	"github.com/bdobrica/SecondContext/internal/retrieval"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

type observationPatch struct {
	Summary      string
	People       *[]string
	Topics       *[]string
	SetExpiresAt bool
	ExpiresAt    *time.Time
}

func (s *Server) memoryCaptureSlot(ctx context.Context, memoryID string) (string, int, error) {
	var captureID string
	var rawMeta []byte
	err := s.dbPool.QueryRow(ctx, `SELECT COALESCE(capture_id::text,''), metadata FROM memory_items WHERE id=$1`, memoryID).Scan(&captureID, &rawMeta)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", -1, nil
	}
	if err != nil {
		return "", -1, err
	}
	obsIndex := -1
	if len(rawMeta) > 0 {
		var meta map[string]any
		if json.Unmarshal(rawMeta, &meta) == nil {
			if value, ok := meta["observation_index"].(float64); ok && value >= 0 && float64(int(value)) == value {
				obsIndex = int(value)
			}
		}
	}
	return captureID, obsIndex, nil
}

// Mark a single observation slot as skipped on an unfinished capture so retry
// never recreates a forgotten observation or overwrites a corrected one, while
// surviving sibling observations can still finish indexing.
func recordSkippedCaptureObservation(ctx context.Context, q db.HistoryQueries, captureID string, obsIndex int) error {
	if captureID == "" {
		return nil
	}
	var status string
	var rawObs, rawMeta []byte
	err := q.QueryRow(ctx, `SELECT status, observations, source_metadata FROM learning_captures WHERE id=$1`, captureID).Scan(&status, &rawObs, &rawMeta)
	if errors.Is(err, pgx.ErrNoRows) || (status != "pending" && status != "failed") {
		return nil
	}
	if err != nil {
		return err
	}
	var obs []json.RawMessage
	if len(rawObs) > 0 {
		_ = json.Unmarshal(rawObs, &obs)
	}
	if obsIndex >= 0 && len(obs) > 0 {
		meta := map[string]any{}
		if len(rawMeta) > 0 {
			_ = json.Unmarshal(rawMeta, &meta)
		}
		var skipped []int
		if existing, ok := meta["skip_indices"].([]any); ok {
			for _, item := range existing {
				if v, ok := item.(float64); ok && v >= 0 && float64(int(v)) == v {
					skipped = append(skipped, int(v))
				}
			}
		}
		if !slices.Contains(skipped, obsIndex) {
			skipped = append(skipped, obsIndex)
		}
		remaining := 0
		for i := range obs {
			if !slices.Contains(skipped, i) {
				remaining++
			}
		}
		if remaining > 0 {
			meta["skip_indices"] = skipped
			encoded, _ := json.Marshal(meta)
			_, err = q.Exec(ctx, `UPDATE learning_captures SET source_metadata=$2 WHERE id=$1 AND status IN ('pending','failed')`, captureID, encoded)
			return err
		}
	}
	_, err = q.Exec(ctx, `UPDATE learning_captures SET status='suppressed',source_text='',source_metadata='{}',observations=NULL,error_code='' WHERE id=$1 AND status IN ('pending','failed')`, captureID)
	return err
}

// Derive updated person labels for a summary-only correction: drop stale names
// that no longer appear in the corrected summary and add known names mentioned
// in it so evidence filtering does not drop the corrected memory.
func deriveCorrectedPeople(summary string, existing []string, known []contextPerson) []string {
	result := make([]string, 0, len(existing))
	for _, person := range existing {
		if containsPhrase(summary, person) {
			result = append(result, person)
		}
	}
	for _, person := range known {
		if containsPhrase(summary, person.Name) {
			result = append(result, person.Name)
			continue
		}
		for _, alias := range person.Aliases {
			if containsPhrase(summary, alias) {
				result = append(result, person.Name)
				break
			}
		}
	}
	result = uniqueStrings(result)
	if result == nil {
		return []string{}
	}
	return result
}

func validateLabelSlice(values []string) ([]string, bool) {
	if len(values) > 20 {
		return nil, false
	}
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || len(trimmed) > 120 {
			return nil, false
		}
		cleaned = append(cleaned, trimmed)
	}
	cleaned = uniqueStrings(cleaned)
	if cleaned == nil {
		return []string{}, true
	}
	return cleaned, true
}

func (s *Server) handleCorrectObservation(w http.ResponseWriter, r *http.Request) {
	if authenticatedSubject(r.Context()) == "" {
		s.learningError(w, r, 401, "authentication_required", "authentication required")
		return
	}
	if s.dbPool == nil {
		s.learningError(w, r, 503, "learning_unavailable", "conversational learning is unavailable")
		return
	}
	var body struct {
		Summary   string    `json:"summary"`
		People    *[]string `json:"people,omitempty"`
		Topics    *[]string `json:"topics,omitempty"`
		ExpiresAt *string   `json:"expires_at,omitempty"`
	}
	if !s.decodeJSONRequest(w, r, &body, true) {
		return
	}
	body.Summary = strings.TrimSpace(body.Summary)
	if body.Summary == "" || len(body.Summary) > 2000 {
		s.learningError(w, r, 400, "invalid_observation_summary", "observation summary must be between 1 and 2000 characters")
		return
	}
	patch := observationPatch{Summary: body.Summary}
	if body.People != nil {
		cleaned, ok := validateLabelSlice(*body.People)
		if !ok {
			s.learningError(w, r, 400, "invalid_observation_people", "observation people must contain at most 20 non-empty labels")
			return
		}
		patch.People = &cleaned
	}
	if body.Topics != nil {
		cleaned, ok := validateLabelSlice(*body.Topics)
		if !ok {
			s.learningError(w, r, 400, "invalid_observation_topics", "observation topics must contain at most 20 non-empty labels")
			return
		}
		patch.Topics = &cleaned
	}
	if body.ExpiresAt != nil {
		patch.SetExpiresAt = true
		trimmed := strings.TrimSpace(*body.ExpiresAt)
		if trimmed != "" {
			parsed, err := time.Parse(time.RFC3339, trimmed)
			if err != nil {
				s.learningError(w, r, 400, "invalid_observation_expiry", "observation expires_at must be an RFC3339 timestamp or empty")
				return
			}
			utc := parsed.UTC()
			patch.ExpiresAt = &utc
		}
	}
	record, err := s.correctObservationWithPatch(r.Context(), chi.URLParam(r, "memoryID"), patch)
	if err != nil {
		s.writeMemoryError(w, r, err)
		return
	}
	writeJSON(w, 200, toMemoryResponse(record))
}

func (s *Server) correctObservation(ctx context.Context, id, summary string) (models.MemoryItem, error) {
	return s.correctObservationWithPatch(ctx, id, observationPatch{Summary: summary})
}

func (s *Server) correctObservationWithPatch(ctx context.Context, id string, patch observationPatch) (models.MemoryItem, error) {
	fail := func(status int, code string) (models.MemoryItem, error) {
		return models.MemoryItem{}, &memsvc.Error{StatusCode: status, Message: code, Type: "invalid_request_error", Code: code}
	}
	repo := db.NewMemoryRepository(s.dbPool)
	record, err := repo.GetByID(ctx, id)
	if err != nil {
		return record, err
	}
	if err = s.ensureActorOwnsUserID(ctx, record.UserID, "memory not found", "memory_not_found", "memoryID"); err != nil {
		return fail(404, "memory_not_found")
	}
	captureID, obsIndex, err := s.memoryCaptureSlot(ctx, record.ID)
	if err != nil {
		return record, err
	}
	if captureID == "" {
		return fail(409, "not_conversational_memory")
	}
	people := record.People
	if patch.People != nil {
		people = *patch.People
	} else {
		known, _ := s.contextPeople(ctx, authenticatedSubject(ctx))
		people = deriveCorrectedPeople(patch.Summary, record.People, known)
	}
	if people == nil {
		people = []string{}
	}
	topics := record.Topics
	if patch.Topics != nil {
		topics = *patch.Topics
	}
	if topics == nil {
		topics = []string{}
	}
	expiresAt := record.ExpiresAt
	if patch.SetExpiresAt {
		expiresAt = patch.ExpiresAt
	}
	embedded, err := s.llm.Embed(ctx, llm.EmbedRequest{Model: s.cfg.OpenAI.EmbeddingModel, Input: patch.Summary})
	if err != nil || len(embedded.Vector) == 0 {
		return fail(502, "embedding_failed")
	}
	metadata := map[string]any{}
	_ = json.Unmarshal(record.Metadata, &metadata)
	metadata["corrected_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	metadata["correction_source"] = "user"
	raw, _ := json.Marshal(metadata)

	tx, err := s.dbPool.Begin(ctx)
	if err != nil {
		return record, err
	}
	defer tx.Rollback(ctx)
	if err = recordSkippedCaptureObservation(ctx, tx, captureID, obsIndex); err != nil {
		return record, err
	}
	// The database trigger invalidates dependent aggregates in this same statement.
	// Executing SQL inside the transaction before Qdrant upsert ensures any DB/trigger
	// error aborts cleanly before modifying vectors, and a Qdrant error rolls back SQL.
	_, err = tx.Exec(ctx, `UPDATE memory_items SET summary=$2,people=$3,topics=$4,expires_at=$5,metadata=$6,updated_at=now(),qdrant_point_id=id::text,qdrant_status='completed' WHERE id=$1`, record.ID, patch.Summary, people, topics, expiresAt, raw)
	if err != nil {
		return record, err
	}
	updated, err := db.NewMemoryRepositoryWithQueries(tx).GetByID(ctx, record.ID)
	if err != nil {
		return record, err
	}
	index := qdrant.NewClient(s.cfg.Qdrant)
	err = index.UpsertPoint(ctx, s.cfg.Qdrant.Collection, qdrant.Point{
		ID:           updated.ID,
		DenseVector:  embedded.Vector,
		SparseVector: retrieval.BuildSparseVector(updated.Summary),
		Payload:      memoryQdrantPayload(updated),
	})
	if err != nil {
		return fail(502, "observation_index_failed")
	}
	if err = tx.Commit(ctx); err != nil {
		return record, err
	}
	return updated, nil
}

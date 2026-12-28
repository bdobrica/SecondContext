package db

import (
	"context"
	"encoding/json"

	"github.com/bdobrica/SecondContext/internal/models"
)

const maxExpandedObservationRelations = 200

type ExpandedObservation struct {
	SeedID string
	ID     string
}

// Expand forward from semantic hits so a paraphrased replacement cannot be missed
// merely because the index ranked its obsolete wording more highly. Returns only
// newly reached (seed_id, newer_id) pairs so callers can propagate ancestor scores
// and cap added expansions independently of the seed set size.
func (r *MemoryRepository) ExpandObservationAncestors(ctx context.Context, user string, ids []string) ([]ExpandedObservation, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `WITH RECURSIVE related(seed_id, id, depth) AS (
 SELECT id, id, 0 FROM memory_items WHERE user_id=$1 AND id=ANY($2::uuid[])
 UNION
 SELECT p.seed_id, r.newer_id, p.depth + 1
 FROM ready_observation_relations r
 JOIN related p ON p.id=r.prior_id
 WHERE r.user_id=$1 AND p.depth < 16
 ) SELECT DISTINCT seed_id::text, id::text FROM related WHERE seed_id<>id LIMIT $3`, user, ids, maxExpandedObservationRelations)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]ExpandedObservation, 0)
	for rows.Next() {
		var item ExpandedObservation
		if err = rows.Scan(&item.SeedID, &item.ID); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// ExpandObservationIDs returns existing user-owned seed IDs plus forward-linked
// replacement IDs, bounding newly added relations without failing large seed sets.
func (r *MemoryRepository) ExpandObservationIDs(ctx context.Context, user string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT id::text FROM memory_items WHERE user_id=$1 AND id=ANY($2::uuid[])`, user, ids)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(ids))
	result := make([]string, 0, len(ids))
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	expanded, err := r.ExpandObservationAncestors(ctx, user, result)
	if err != nil {
		return nil, err
	}
	for _, item := range expanded {
		if _, ok := seen[item.ID]; !ok {
			seen[item.ID] = struct{}{}
			result = append(result, item.ID)
		}
	}
	return result, nil
}

// Derived metadata is read from current canonical relations, never persisted in
// a vector payload. Deletion and editing invalidate it immediately.
func (r *MemoryRepository) AnnotateObservations(ctx context.Context, memories []models.MemoryItem) error {
	if len(memories) == 0 {
		return nil
	}
	ids := make([]string, len(memories))
	userSet := make(map[string]struct{}, 1)
	userIDs := make([]string, 0, 1)
	for i, m := range memories {
		ids[i] = m.ID
		if m.UserID != "" {
			if _, ok := userSet[m.UserID]; !ok {
				userSet[m.UserID] = struct{}{}
				userIDs = append(userIDs, m.UserID)
			}
		}
	}
	if len(userIDs) == 0 {
		return nil
	}
	rows, err := r.pool.Query(ctx, `SELECT r.prior_id::text,r.newer_id::text,r.kind,r.prior_quote,r.new_quote,r.reason,r.created_at
 FROM ready_observation_relations r
 WHERE r.user_id=ANY($2::uuid[]) AND (r.prior_id=ANY($1::uuid[]) OR r.newer_id=ANY($1::uuid[]))
 AND (r.kind<>'contradiction' OR NOT EXISTS(SELECT 1 FROM ready_observation_relations x
 WHERE x.user_id=r.user_id AND x.prior_id IN(r.prior_id,r.newer_id) AND x.kind IN ('correction','changed_circumstances')))
 ORDER BY r.created_at,r.prior_id,r.newer_id`, ids, userIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	relations := map[string][]map[string]any{}
	states := map[string]string{}
	for rows.Next() {
		var prior, newer, kind, pq, nq, reason string
		var created any
		if err = rows.Scan(&prior, &newer, &kind, &pq, &nq, &reason, &created); err != nil {
			return err
		}
		relation := map[string]any{"prior_id": prior, "newer_id": newer, "kind": kind, "prior_quote": pq, "new_quote": nq, "reason": reason, "created_at": created}
		relations[prior] = append(relations[prior], relation)
		relations[newer] = append(relations[newer], relation)
		if kind == "correction" || kind == "changed_circumstances" {
			states[prior] = "superseded"
		}
		if kind == "contradiction" {
			if states[prior] != "superseded" {
				states[prior] = "disputed"
			}
			if states[newer] != "superseded" {
				states[newer] = "disputed"
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range memories {
		var meta map[string]any
		_ = json.Unmarshal(memories[i].Metadata, &meta)
		if meta == nil {
			meta = map[string]any{}
		}
		if memories[i].Source != "conversation" && memories[i].Source != "meeting_note" {
			continue
		}
		state := states[memories[i].ID]
		if state == "" {
			state = "current"
		}
		meta["working_state"] = state
		delete(meta, "relations")
		if len(relations[memories[i].ID]) > 0 {
			meta["relations"] = relations[memories[i].ID]
		}
		memories[i].Metadata, _ = json.Marshal(meta)
	}
	return nil
}

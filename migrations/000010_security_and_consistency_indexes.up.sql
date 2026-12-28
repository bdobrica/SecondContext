-- Deduplicate any pre-existing beliefs that share (user_id, topic_id, normalized_claim)
-- before enforcing uniqueness, keeping the most recently updated row.
DELETE FROM beliefs b
USING (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY user_id, COALESCE(topic_id, '00000000-0000-0000-0000-000000000000'::uuid), normalized_claim
               ORDER BY updated_at DESC, created_at DESC, id DESC
           ) AS rn
    FROM beliefs
) dup
WHERE b.id = dup.id AND dup.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS beliefs_user_topic_claim_unique
    ON beliefs (user_id, COALESCE(topic_id, '00000000-0000-0000-0000-000000000000'::uuid), normalized_claim);

CREATE INDEX IF NOT EXISTS memory_items_capture_id_idx
    ON memory_items (capture_id) WHERE capture_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS memory_items_session_id_idx
    ON memory_items (session_id) WHERE session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS memory_items_source_message_id_idx
    ON memory_items (source_message_id) WHERE source_message_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS interaction_outcomes_memory_id_idx
    ON interaction_outcomes (memory_id) WHERE memory_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS interaction_outcomes_message_id_idx
    ON interaction_outcomes (message_id) WHERE message_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS beliefs_evidence_memory_ids_gin_idx
    ON beliefs USING gin (evidence_memory_ids);
CREATE INDEX IF NOT EXISTS graph_edges_evidence_memory_ids_gin_idx
    ON graph_edges USING gin (evidence_memory_ids);

-- Extend derivation invalidation so forgetting or correcting an outcome memory
-- also removes the dependent interaction_outcomes record.
CREATE OR REPLACE FUNCTION invalidate_memory_derivations() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM person_topic_models
      WHERE user_id=OLD.user_id AND metadata->'evidence_memory_ids' ? OLD.id::text;
    DELETE FROM beliefs WHERE user_id=OLD.user_id AND OLD.id=ANY(evidence_memory_ids);
    DELETE FROM graph_edges WHERE user_id=OLD.user_id AND OLD.id=ANY(evidence_memory_ids);
    DELETE FROM interaction_outcomes WHERE user_id=OLD.user_id AND memory_id=OLD.id;
    RETURN OLD;
END;
$$;

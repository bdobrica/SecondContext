CREATE OR REPLACE FUNCTION invalidate_memory_derivations() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM person_topic_models
      WHERE user_id=OLD.user_id AND metadata->'evidence_memory_ids' ? OLD.id::text;
    DELETE FROM beliefs WHERE user_id=OLD.user_id AND OLD.id=ANY(evidence_memory_ids);
    DELETE FROM graph_edges WHERE user_id=OLD.user_id AND OLD.id=ANY(evidence_memory_ids);
    RETURN OLD;
END;
$$;

DROP INDEX IF EXISTS graph_edges_evidence_memory_ids_gin_idx;
DROP INDEX IF EXISTS beliefs_evidence_memory_ids_gin_idx;
DROP INDEX IF EXISTS interaction_outcomes_message_id_idx;
DROP INDEX IF EXISTS interaction_outcomes_memory_id_idx;
DROP INDEX IF EXISTS memory_items_source_message_id_idx;
DROP INDEX IF EXISTS memory_items_session_id_idx;
DROP INDEX IF EXISTS memory_items_capture_id_idx;
DROP INDEX IF EXISTS beliefs_user_topic_claim_unique;

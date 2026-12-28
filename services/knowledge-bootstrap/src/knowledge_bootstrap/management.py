"""Small UI-facing summaries and serialized source deletion; no separate UI data store."""

from sqlalchemy import delete, func, select
from sqlalchemy.orm import load_only

from knowledge_bootstrap.index import IndexError, SearchIndex, owned_filter
from knowledge_bootstrap.models import Candidate, Chunk, Document, IngestionJob, Source
from knowledge_bootstrap.pipeline import lock_owner
from knowledge_bootstrap.schemas import SourceSummaryView, SourceView
from knowledge_bootstrap.service import ServiceError


def source_summaries(session, owner, *, source_id=None, limit=50, offset=0):
    latest = (
        select(IngestionJob)
        .where(IngestionJob.source_id == Source.id, IngestionJob.owner_id == owner)
        .order_by(IngestionJob.created_at.desc(), IngestionJob.id.desc())
        .limit(1)
        .correlate(Source)
    )
    columns = [
        select(func.count(model.id))
        .where(model.source_id == Source.id, model.owner_id == owner)
        .correlate(Source)
        .scalar_subquery()
        for model in (Document, Chunk)
    ]
    columns += [
        latest.with_only_columns(field).scalar_subquery()
        for field in (IngestionJob.stage, IngestionJob.error_code, IngestionJob.error_detail)
    ]
    statement = (
        select(Source, *columns)
        .options(load_only(*(getattr(Source, field) for field in SourceView.model_fields)))
        .where(Source.owner_id == owner)
        .order_by(Source.created_at.desc(), Source.id)
        .offset(offset)
        .limit(limit)
    )
    if source_id is not None:
        statement = statement.where(Source.id == source_id)
    return [
        SourceSummaryView(
            **SourceView.model_validate(source).model_dump(),
            document_count=documents,
            chunk_count=chunks,
            latest_stage=stage,
            last_error_code=code,
            last_error_detail=detail,
        )
        for source, documents, chunks, stage, code, detail in session.execute(statement)
    ]


def delete_source(
    session,
    settings,
    owner,
    source_id,
    *,
    index_factory=None,
    purge_candidates: bool = False,
):
    """Projection first under writer locks, then canonical FK cascades. Missing = success.

    Backend failure leaves canonical data intact for retry. If the PG commit fails after
    cleanup, retry deletion or reindex the surviving source. No embeddings are required.
    """
    index_factory = index_factory or SearchIndex
    with session.begin():
        lock_owner(session, owner)
        source = session.scalar(
            select(Source).where(Source.id == source_id, Source.owner_id == owner).with_for_update()
        )
        if source is None:
            return
        prior_retractions = {}
        if not purge_candidates:
            for candidate in session.scalars(
                select(Candidate)
                .where(
                    Candidate.owner_id == owner,
                    Candidate.source_id == source_id,
                    Candidate.status == "retracted",
                )
                .with_for_update()
            ):
                prior_retractions[candidate.id] = (
                    candidate.retracted_at,
                    candidate.retraction_reason,
                )
        try:
            collections = {settings.qdrant_collection}
            projection = source.metadata_json.get("index")
            if isinstance(projection, dict):
                if projection.get("collection"):
                    collections.add(projection["collection"])
                extra = projection.get("collections")
                if isinstance(extra, list):
                    for item in extra:
                        if item:
                            collections.add(item)
                elif extra is not None:
                    raise ValueError("invalid collections list")
            # Include all previous collections on this endpoint if configuration was rotated.
            for collection in sorted(collections):
                config = settings.model_copy(update={"qdrant_collection": collection})
                # Validate persisted collection names before constructing backend URLs.
                config = type(settings).model_validate(config.model_dump())
                with index_factory(
                    config, timeout_seconds=settings.search_timeout_seconds
                ) as index:
                    index.delete_filter(owned_filter(owner, source_id), allow_missing=True)
        except (IndexError, ValueError, TypeError):
            raise ServiceError(
                "deletion_unavailable",
                "Search cleanup failed; source retained. Retry deletion.",
                503,
            ) from None
        session.delete(source)
        session.flush()
        if purge_candidates:
            session.execute(
                delete(Candidate).where(
                    Candidate.owner_id == owner,
                    Candidate.source_id == source_id,
                )
            )
        else:
            # Retain retracted candidate tombstones for downstream reconciliation,
            # but scrub full verbatim chunk text and preserve earlier retraction reasons.
            for candidate in session.scalars(
                select(Candidate).where(
                    Candidate.owner_id == owner,
                    Candidate.source_id == source_id,
                )
            ):
                evidence = dict(candidate.evidence_json or {})
                if "text" in evidence:
                    evidence.pop("text", None)
                    candidate.evidence_json = evidence
                if candidate.id in prior_retractions:
                    candidate.retracted_at, candidate.retraction_reason = prior_retractions[
                        candidate.id
                    ]

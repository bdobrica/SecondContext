"""Canonical-first chunking and durable, source-serialized projection recovery."""

import hashlib
import json
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from threading import Lock
from uuid import UUID, uuid5

from sqlalchemy import delete, func, select, text
from sqlalchemy.dialects.postgresql import insert

from knowledge_bootstrap.chunking import chunk_blocks, recipe, token_count
from knowledge_bootstrap.index import (
    IndexError,
    SearchIndex,
    index_recipe,
    owned_filter,
    sparse_vector,
)
from knowledge_bootstrap.models import (
    Chunk,
    Document,
    IndexConfiguration,
    IngestionJob,
    Source,
    Stage,
)
from knowledge_bootstrap.parsers import ParseError
from knowledge_bootstrap.representation import Block
from knowledge_bootstrap.schemas import JobTransition
from knowledge_bootstrap.service import ServiceError, apply_transition

_INFLIGHT_INDEX_LOCK = Lock()
_INFLIGHT_INDEX: set[UUID] = set()


@dataclass(frozen=True)
class _ChunkSnapshot:
    chunk_id: UUID
    document_id: UUID
    title: str
    uri: str
    heading_path: list[str]
    text: str
    page_start: int | None
    page_end: int | None
    format: str | None
    content_hash: str
    ordinal: int
    token_count: int
    canonical_url: str | None
    retrieved_at: str | None


@dataclass(frozen=True)
class _IndexClaim:
    source_id: UUID
    job_id: UUID
    owner_id: str
    source_uri: str | None
    rows: list[_ChunkSnapshot]


def _merged_index_metadata(
    existing_metadata: dict | None, collection: str, job_id: UUID, settings
) -> dict:
    prev_index = (existing_metadata or {}).get("index")
    collections: list[str] = []
    if isinstance(prev_index, dict):
        prev_list = prev_index.get("collections")
        if isinstance(prev_list, list):
            collections.extend(item for item in prev_list if isinstance(item, str) and item)
        prev_single = prev_index.get("collection")
        if isinstance(prev_single, str) and prev_single:
            collections.append(prev_single)
    collections.append(collection)
    return {
        "collection": collection,
        "collections": sorted(set(collections)),
        "generation": str(job_id),
        "recipe": index_recipe(settings),
    }


def lock_owner(session, owner, *, wait=True):
    # All projection/rebuild writers take this before source locks. No shared Go locks/tables.
    key = int.from_bytes(
        hashlib.sha256(("knowledge-index:" + owner).encode()).digest()[:8], "big", signed=True
    )
    function = "pg_advisory_xact_lock" if wait else "pg_try_advisory_xact_lock"
    return session.scalar(text(f"SELECT {function}(:key)"), {"key": key})


def chunk_source(session, source, job, settings):
    documents = session.scalars(
        select(Document)
        .where(
            Document.owner_id == source.owner_id,
            Document.source_id == source.id,
        )
        .order_by(Document.uri)
    ).all()
    planned = []
    total = 0
    try:
        for doc in documents:
            fingerprint = hashlib.sha256(
                json.dumps(
                    {"blocks": doc.metadata_json["blocks"], "recipe": recipe(settings)},
                    sort_keys=True,
                ).encode()
            ).hexdigest()
            previous = doc.metadata_json.get("chunk_snapshot", {})
            count = session.scalar(select(func.count(Chunk.id)).where(Chunk.document_id == doc.id))
            if (
                previous.get("fingerprint") == fingerprint
                and count > 0
                and previous.get("count") == count
            ):
                total += count
                continue
            blocks = [Block(**b) for b in doc.metadata_json["blocks"]]
            specs = chunk_blocks(blocks, settings)
            planned.append((doc, specs, fingerprint))
            total += len(specs)
        if not documents or total > settings.max_chunks_per_source:
            raise ParseError(
                "chunk_limit_exceeded", "Source has no documents or exceeds the chunk limit"
            )
    except (KeyError, TypeError, ValueError):
        raise ParseError(
            "invalid_document_blocks", "Canonical semantic blocks are invalid"
        ) from None
    # Plan before mutation so a chunking failure preserves the previous canonical snapshot.
    for doc, specs, fingerprint in planned:
        session.execute(delete(Chunk).where(Chunk.document_id == doc.id))
        occurrences = {}
        for ordinal, spec in enumerate(specs):
            occurrence = occurrences.get(spec.content_hash, 0)
            occurrences[spec.content_hash] = occurrence + 1
            identity = uuid5(doc.id, f"chunk-v1:{spec.content_hash}:{occurrence}")
            session.add(
                Chunk(
                    id=identity,
                    owner_id=source.owner_id,
                    source_id=source.id,
                    document_id=doc.id,
                    ordinal=ordinal,
                    **asdict(spec),
                )
            )
        doc.metadata_json = {
            **doc.metadata_json,
            "chunk_snapshot": {"fingerprint": fingerprint, "count": len(specs)},
        }
    source.metadata_json = {
        **source.metadata_json,
        "chunking": recipe(settings),
        "chunks_current": True,
    }
    apply_transition(source, job, JobTransition(status=Stage.INDEXING, chunks_created=total))


def process_chunk_next(sessions, settings):
    with sessions.begin() as session:
        source = session.scalar(
            select(Source)
            .join(IngestionJob, IngestionJob.source_id == Source.id)
            .where(IngestionJob.status == Stage.CHUNKING, Source.owner_id.in_(settings.auth_tokens))
            .order_by(IngestionJob.created_at, IngestionJob.id)
            .with_for_update(of=Source, skip_locked=True)
            .limit(1)
        )
        if source is None:
            return False
        job = session.scalar(
            select(IngestionJob)
            .where(IngestionJob.source_id == source.id, IngestionJob.status == Stage.CHUNKING)
            .with_for_update()
        )
        if job is None:
            return False
        try:
            chunk_source(session, source, job, settings)
        except ParseError as exc:
            apply_transition(
                source,
                job,
                JobTransition(status=Stage.FAILED, error_code=exc.code, error_detail=exc.detail),
            )
    return True


def verify_recipe(session, settings):
    target = hashlib.sha256(
        (settings.qdrant_url + "/" + settings.qdrant_collection).encode()
    ).hexdigest()
    config = index_recipe(settings)
    session.execute(
        insert(IndexConfiguration)
        .values(target=target, config_json=config)
        .on_conflict_do_nothing(index_elements=["target"])
    )
    if session.get(IndexConfiguration, target).config_json != config:
        raise IndexError(
            "index_configuration_mismatch",
            "Embedding or lexical recipe changed; select a new collection and rebuild",
        )


def _project_rows_external(
    owner_id: str,
    source_id: UUID,
    source_uri: str | None,
    job_id: UUID,
    rows: list[_ChunkSnapshot],
    settings,
    index_factory=SearchIndex,
) -> None:
    if not rows or len(rows) > settings.max_chunks_per_source:
        raise IndexError(
            "index_no_chunks", "Source has no canonical chunks or exceeds the chunk limit"
        )
    with index_factory(settings) as index:
        index.ensure_collection()
        for offset in range(0, len(rows), settings.index_batch_size):
            batch = rows[offset : offset + settings.index_batch_size]
            inputs = [
                "\n\n".join([item.title, " > ".join(item.heading_path), item.text])
                for item in batch
            ]
            if any(len(value) > 32768 or token_count(value) > 8192 for value in inputs):
                raise IndexError(
                    "embedding_input_too_large",
                    "Title, heading and chunk exceed the embedding limit",
                )
            vectors = index.embed(inputs)
            points = []
            for item, value, vector in zip(batch, inputs, vectors, strict=True):
                points.append(
                    {
                        "id": str(item.chunk_id),
                        "vector": {"dense": vector, "sparse": sparse_vector(value)},
                        "payload": {
                            "kind": "knowledge",
                            "owner_id": owner_id,
                            "source_id": str(source_id),
                            "document_id": str(item.document_id),
                            "chunk_id": str(item.chunk_id),
                            "title": item.title,
                            "url": item.uri,
                            "source_uri": source_uri,
                            "heading_path": item.heading_path,
                            "page_start": item.page_start,
                            "page_end": item.page_end,
                            "format": item.format,
                            "content_hash": item.content_hash,
                            "ordinal": item.ordinal,
                            "token_count": item.token_count,
                            "canonical_url": item.canonical_url,
                            "retrieved_at": item.retrieved_at,
                            "projection_generation": str(job_id),
                        },
                    }
                )
            index.upsert(points)
        # Delete only after every current chunk was acknowledged. On partial failure retain
        # the durable indexing job/snapshot; retry replays upserts and this bounded filter.
        stale = owned_filter(owner_id, source_id)
        stale["must_not"] = [{"key": "projection_generation", "match": {"value": str(job_id)}}]
        index.delete_filter(stale)


def project_source(session, source, job, settings, index_factory=SearchIndex):
    rows = session.execute(
        select(Chunk, Document)
        .join(Document, Chunk.document_id == Document.id)
        .where(Chunk.owner_id == source.owner_id, Chunk.source_id == source.id)
        .order_by(Chunk.document_id, Chunk.ordinal)
    ).all()
    snapshots = [
        _ChunkSnapshot(
            chunk_id=chunk.id,
            document_id=doc.id,
            title=doc.title,
            uri=doc.uri,
            heading_path=list(chunk.heading_path),
            text=chunk.text,
            page_start=chunk.page_start,
            page_end=chunk.page_end,
            format=doc.format,
            content_hash=chunk.content_hash,
            ordinal=chunk.ordinal,
            token_count=chunk.token_count,
            canonical_url=(doc.metadata_json or {}).get("canonical_url"),
            retrieved_at=(doc.metadata_json or {}).get("retrieved_at"),
        )
        for chunk, doc in rows
    ]
    verify_recipe(session, settings)
    _project_rows_external(
        source.owner_id,
        source.id,
        source.source_uri,
        job.id,
        snapshots,
        settings,
        index_factory,
    )
    source.metadata_json = {
        **source.metadata_json,
        "index": _merged_index_metadata(
            source.metadata_json, settings.qdrant_collection, job.id, settings
        ),
    }
    apply_transition(source, job, JobTransition(status=Stage.READY))


def _claim_next_index(sessions, settings, *, source_id=None) -> _IndexClaim | None:
    """Select the oldest eligible indexing job fairly across owners and snapshot its chunks."""
    skipped: set[UUID] = set()
    while True:
        with _INFLIGHT_INDEX_LOCK:
            excluded = _INFLIGHT_INDEX | skipped
        with sessions() as session:
            query = (
                select(Source, IngestionJob)
                .join(
                    IngestionJob,
                    (IngestionJob.source_id == Source.id)
                    & (IngestionJob.owner_id == Source.owner_id),
                )
                .where(
                    Source.owner_id.in_(settings.auth_tokens),
                    IngestionJob.status == Stage.INDEXING,
                )
            )
            if source_id is not None:
                query = query.where(Source.id == source_id)
            if excluded:
                query = query.where(Source.id.not_in(excluded))
            pair = session.execute(
                query.order_by(IngestionJob.created_at, IngestionJob.id).limit(1)
            ).first()
            if pair is None:
                return None
            source, job = pair
            rows = session.execute(
                select(Chunk, Document)
                .join(Document, Chunk.document_id == Document.id)
                .where(Chunk.owner_id == source.owner_id, Chunk.source_id == source.id)
                .order_by(Chunk.document_id, Chunk.ordinal)
            ).all()
            snapshots = [
                _ChunkSnapshot(
                    chunk_id=chunk.id,
                    document_id=doc.id,
                    title=doc.title,
                    uri=doc.uri,
                    heading_path=list(chunk.heading_path),
                    text=chunk.text,
                    page_start=chunk.page_start,
                    page_end=chunk.page_end,
                    format=doc.format,
                    content_hash=chunk.content_hash,
                    ordinal=chunk.ordinal,
                    token_count=chunk.token_count,
                    canonical_url=(doc.metadata_json or {}).get("canonical_url"),
                    retrieved_at=(doc.metadata_json or {}).get("retrieved_at"),
                )
                for chunk, doc in rows
            ]
            claim = _IndexClaim(
                source_id=source.id,
                job_id=job.id,
                owner_id=source.owner_id,
                source_uri=source.source_uri,
                rows=snapshots,
            )
        with _INFLIGHT_INDEX_LOCK:
            if claim.source_id in _INFLIGHT_INDEX:
                skipped.add(claim.source_id)
                continue
            _INFLIGHT_INDEX.add(claim.source_id)
            return claim


def process_index_next(sessions, settings, index_factory=SearchIndex, *, source_id=None):
    if not settings.indexing_enabled:
        return False
    # Commit the recipe before claiming a source. This also works with a
    # single-connection pool, and a crash after external success cannot unpin the model.
    recipe_error = None
    with sessions.begin() as manifest_session:
        candidates = select(IngestionJob.id).where(
            IngestionJob.status == Stage.INDEXING,
            IngestionJob.owner_id.in_(settings.auth_tokens),
        )
        if source_id is not None:
            candidates = candidates.where(IngestionJob.source_id == source_id)
        if manifest_session.scalar(candidates.limit(1)) is None:
            return False
        try:
            verify_recipe(manifest_session, settings)
        except IndexError as exc:
            recipe_error = exc

    claim = _claim_next_index(sessions, settings, source_id=source_id)
    if claim is None:
        return False
    try:
        index_error: IndexError | None = recipe_error
        projected = False
        if index_error is None:
            try:
                _project_rows_external(
                    claim.owner_id,
                    claim.source_id,
                    claim.source_uri,
                    claim.job_id,
                    claim.rows,
                    settings,
                    index_factory,
                )
                projected = True
            except IndexError as exc:
                index_error = exc

        deleted_during_projection = False
        # Re-acquire owner + source locks only for the short canonical commit so
        # slow embedding/Qdrant I/O never blocks concurrent deletes or /readyz.
        with sessions.begin() as session:
            lock_owner(session, claim.owner_id, wait=True)
            source = session.scalar(
                select(Source)
                .where(Source.id == claim.source_id, Source.owner_id == claim.owner_id)
                .with_for_update()
            )
            if source is None:
                deleted_during_projection = projected
            else:
                job = session.scalar(
                    select(IngestionJob)
                    .where(
                        IngestionJob.id == claim.job_id,
                        IngestionJob.source_id == source.id,
                        IngestionJob.status == Stage.INDEXING,
                    )
                    .with_for_update()
                )
                if job is not None:
                    if job.started_at is None:
                        job.started_at = datetime.now(UTC)
                    if index_error is not None:
                        apply_transition(
                            source,
                            job,
                            JobTransition(
                                status=Stage.FAILED,
                                error_code=index_error.code,
                                error_detail=index_error.detail,
                            ),
                        )
                    else:
                        source.metadata_json = {
                            **source.metadata_json,
                            "index": _merged_index_metadata(
                                source.metadata_json, settings.qdrant_collection, job.id, settings
                            ),
                        }
                        apply_transition(source, job, JobTransition(status=Stage.READY))
        if deleted_during_projection:
            # Source was deleted while we were projecting; remove the points we wrote.
            try:
                with index_factory(settings) as index:
                    index.delete_filter(owned_filter(claim.owner_id, claim.source_id))
            except IndexError:
                pass
        return True
    finally:
        with _INFLIGHT_INDEX_LOCK:
            _INFLIGHT_INDEX.discard(claim.source_id)


def reindex_source(session, owner, source_id):
    """New durable indexing attempt, without refetching/reparsing/rechunking."""
    with session.begin():
        source = session.scalar(
            select(Source).where(Source.id == source_id, Source.owner_id == owner).with_for_update()
        )
        if source is None:
            raise ServiceError("not_found", "Resource not found", 404)
        active = session.scalar(
            select(IngestionJob).where(
                IngestionJob.source_id == source.id,
                IngestionJob.status.not_in((Stage.READY, Stage.FAILED)),
            )
        )
        if active is not None:
            return source, active
        if source.metadata_json.get("chunks_current") is False:
            raise ServiceError(
                "canonical_chunks_outdated",
                "Canonical documents need chunking; refresh the source before reindexing",
            )
        chunks = session.scalars(
            select(Chunk).where(Chunk.source_id == source.id, Chunk.owner_id == owner)
        ).all()
        if not chunks:
            raise ServiceError("no_canonical_chunks", "Parse/chunk or refresh the source first")
        count = len({c.document_id for c in chunks})
        source.status = Stage.INDEXING
        job = IngestionJob(
            owner_id=owner,
            source_id=source.id,
            status=Stage.INDEXING,
            stage=Stage.INDEXING,
            documents_found=count,
            documents_processed=count,
            chunks_created=len(chunks),
        )
        session.add(job)
        session.flush()
    return source, job


def rebuild_index(sessions, settings, owner, index_factory=SearchIndex):
    """Replay all existing canonical chunks; never wipe another owner's projection."""
    with sessions() as session:
        ids = session.scalars(
            select(Source.id).where(
                Source.owner_id == owner,
                Source.id.in_(select(Chunk.source_id).where(Chunk.owner_id == owner)),
            )
        ).all()
    selected = settings.model_copy(update={"auth_tokens": {owner: settings.auth_tokens[owner]}})
    jobs = []
    for source_id in ids:
        with sessions() as session:
            _, job = reindex_source(session, owner, source_id)
            jobs.append(job.id)
        process_index_next(sessions, selected, index_factory, source_id=source_id)
    # Orphan cleanup takes the same lock as all projection writes. Canonical parsing can
    # continue; no new source can project until this committed snapshot/filter completes.
    with sessions.begin() as session:
        lock_owner(session, owner)
        verify_recipe(session, settings)
        current = session.scalars(select(Source.id).where(Source.owner_id == owner)).all()
        with index_factory(settings) as index:
            index.ensure_collection()
            orphan = owned_filter(owner)
            if current:
                orphan["must_not"] = [
                    {"key": "source_id", "match": {"any": [str(i) for i in current]}}
                ]
            index.delete_filter(orphan)
    with sessions() as session:
        return session.scalars(select(IngestionJob).where(IngestionJob.id.in_(jobs))).all()

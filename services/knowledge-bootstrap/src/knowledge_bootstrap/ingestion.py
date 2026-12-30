"""Durable parser stage plus canonical chunking and search projection polling."""

import hashlib
import json
import logging
from dataclasses import dataclass
from threading import Event, Lock
from uuid import UUID

from sqlalchemy import delete, func, or_, select
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.orm import sessionmaker

from knowledge_bootstrap.binary import MIME_TYPES as BINARY_MIME_TYPES
from knowledge_bootstrap.binary import parse_binary
from knowledge_bootstrap.config import Settings
from knowledge_bootstrap.models import Document, IngestionJob, Source, SourceKind, Stage
from knowledge_bootstrap.parsers import ParseError, detect_format, normalize_input, parse_text
from knowledge_bootstrap.pipeline import process_chunk_next, process_index_next
from knowledge_bootstrap.schemas import JobTransition
from knowledge_bootstrap.service import apply_transition
from knowledge_bootstrap.web import ingest_website

logger = logging.getLogger("knowledge_bootstrap")
PARSE_STATES = (Stage.PENDING, Stage.PARSING)
WEB_STATES = (Stage.PENDING, Stage.FETCHING)
MIME_TYPES = {
    "text": "text/plain",
    "markdown": "text/markdown",
    "json": "application/json",
    "yaml": "application/yaml",
    **BINARY_MIME_TYPES,
}

_INFLIGHT_INGEST_LOCK = Lock()
_INFLIGHT_INGEST: set[UUID] = set()


@dataclass(frozen=True)
class _IngestClaim:
    source_id: UUID
    job_id: UUID
    owner_id: str
    kind: SourceKind
    name: str
    source_uri: str | None
    content_type: str | None
    format: str | None
    config_json: dict
    input_text: str | None
    input_bytes: bytes | None
    existing_fingerprint: str | None


def _claim_next_ingest(sessions: sessionmaker, settings: Settings) -> _IngestClaim | None:
    """Snapshot a claimable source/job without holding DB connections across slow I/O."""
    skipped: set[UUID] = set()
    while True:
        with _INFLIGHT_INGEST_LOCK:
            excluded = _INFLIGHT_INGEST | skipped
        with sessions() as session:
            query = (
                select(Source)
                .join(
                    IngestionJob,
                    (IngestionJob.source_id == Source.id)
                    & (IngestionJob.owner_id == Source.owner_id),
                )
                .where(
                    or_(
                        (Source.kind.in_((SourceKind.TEXT, SourceKind.FILE)))
                        & (or_(Source.input_text.is_not(None), Source.input_bytes.is_not(None)))
                        & (IngestionJob.status.in_(PARSE_STATES))
                        & (IngestionJob.documents_found <= 1)
                        & (IngestionJob.documents_processed <= 1),
                        (Source.kind == SourceKind.URL)
                        & (IngestionJob.status.in_(WEB_STATES))
                        & (IngestionJob.documents_found == 0)
                        & (IngestionJob.documents_processed == 0),
                    ),
                    IngestionJob.chunks_created == 0,
                    Source.owner_id.in_(settings.auth_tokens),
                )
            )
            if excluded:
                query = query.where(Source.id.not_in(excluded))
            source = session.scalar(
                query.order_by(IngestionJob.created_at, IngestionJob.id).limit(1)
            )
            if source is None:
                return None
            job = session.scalar(
                select(IngestionJob)
                .where(
                    IngestionJob.source_id == source.id,
                    IngestionJob.owner_id == source.owner_id,
                    IngestionJob.status.in_(
                        WEB_STATES if source.kind == SourceKind.URL else PARSE_STATES
                    ),
                )
                .order_by(IngestionJob.created_at, IngestionJob.id)
                .limit(1)
            )
            if job is None:
                skipped.add(source.id)
                continue
            existing_fingerprint = None
            if source.kind != SourceKind.URL:
                uri = f"urn:knowledge:source:{source.id}"
                document = session.scalar(
                    select(Document).where(Document.source_id == source.id, Document.uri == uri)
                )
                if document is not None:
                    existing_fingerprint = (document.metadata_json or {}).get("input_fingerprint")
            claim = _IngestClaim(
                source_id=source.id,
                job_id=job.id,
                owner_id=source.owner_id,
                kind=source.kind,
                name=source.name,
                source_uri=source.source_uri,
                content_type=source.content_type,
                format=source.format,
                config_json=dict(source.config_json or {}),
                input_text=source.input_text,
                input_bytes=source.input_bytes,
                existing_fingerprint=existing_fingerprint,
            )
        with _INFLIGHT_INGEST_LOCK:
            if claim.source_id in _INFLIGHT_INGEST:
                skipped.add(claim.source_id)
                continue
            _INFLIGHT_INGEST.add(claim.source_id)
            return claim


def process_next(sessions: sessionmaker, settings: Settings) -> bool:
    """Claim, parse outside DB locks, then commit atomically. A crash leaves jobs claimable.

    Releasing the DB connection during external web crawls and binary parser subprocesses
    prevents slow jobs from exhausting the small SQLAlchemy connection pool or tripping
    Postgres lock_timeout on concurrent deletes, refreshes, and readiness checks.
    """
    claim = _claim_next_ingest(sessions, settings)
    if claim is None:
        return False
    try:
        if claim.kind == SourceKind.URL:
            return _process_website_claim(sessions, claim, settings)
        return _process_document_claim(sessions, claim, settings)
    finally:
        with _INFLIGHT_INGEST_LOCK:
            _INFLIGHT_INGEST.discard(claim.source_id)


def _process_document_claim(
    sessions: sessionmaker, claim: _IngestClaim, settings: Settings
) -> bool:
    selected_format = claim.format
    if claim.input_bytes is None:
        selected_format = selected_format or detect_format(claim.input_text)
    input_hash = hashlib.sha256(
        claim.input_bytes if claim.input_bytes is not None else claim.input_text.encode()
    ).hexdigest()
    fingerprint = hashlib.sha256(
        json.dumps(
            {
                "version": 1,
                "input_hash": input_hash,
                "format": selected_format,
                "name": claim.name,
                "config": claim.config_json,
                "limits": {
                    key: value
                    for key, value in settings.model_dump().items()
                    if key.startswith(("max_", "min_pdf_", "parser_"))
                },
            },
            sort_keys=True,
        ).encode()
    ).hexdigest()

    reused = claim.existing_fingerprint == fingerprint
    parsed = None
    parse_error: ParseError | None = None
    if not reused:
        try:
            if claim.input_bytes is not None:
                parsed = parse_binary(claim.input_bytes, selected_format, settings)
            else:
                text = normalize_input(claim.input_text, settings)
                selected_format = selected_format or detect_format(text)
                parsed = parse_text(text, selected_format, settings)
        except ParseError as exc:
            parse_error = exc

    with sessions.begin() as session:
        source = session.scalar(
            select(Source)
            .where(Source.id == claim.source_id, Source.owner_id == claim.owner_id)
            .with_for_update()
        )
        if source is None:
            return True
        job = session.scalar(
            select(IngestionJob)
            .where(
                IngestionJob.id == claim.job_id,
                IngestionJob.source_id == source.id,
                IngestionJob.owner_id == source.owner_id,
                IngestionJob.status.in_(PARSE_STATES),
            )
            .with_for_update()
        )
        if job is None:
            return True
        apply_transition(source, job, JobTransition(status=Stage.PARSING, documents_found=1))
        if source.input_bytes is None and selected_format:
            source.format = source.format or selected_format
        uri = f"urn:knowledge:source:{source.id}"
        document = session.scalar(
            select(Document).where(Document.source_id == source.id, Document.uri == uri)
        )
        if (
            reused
            and document is not None
            and document.metadata_json.get("input_fingerprint") == fingerprint
        ):
            source.content_hash = input_hash
            apply_transition(
                source,
                job,
                JobTransition(status=Stage.CHUNKING, documents_found=1, documents_processed=1),
            )
            session.flush()
            return True
        if parse_error is not None:
            apply_transition(
                source,
                job,
                JobTransition(
                    status=Stage.FAILED,
                    error_code=parse_error.code,
                    error_detail=parse_error.detail,
                ),
            )
            logger.info(
                "document parsing failed",
                extra={"job_id": str(job.id), "error_code": parse_error.code},
            )
            session.flush()
            return True
        if parsed is None:
            # Rare fallback if the cached document was removed between claim and commit.
            try:
                if source.input_bytes is not None:
                    parsed = parse_binary(source.input_bytes, source.format, settings)
                else:
                    text = normalize_input(source.input_text, settings)
                    source.format = source.format or detect_format(text)
                    parsed = parse_text(text, source.format, settings)
            except ParseError as exc:
                apply_transition(
                    source,
                    job,
                    JobTransition(
                        status=Stage.FAILED, error_code=exc.code, error_detail=exc.detail
                    ),
                )
                session.flush()
                return True
        # The source UUID is the stable document URI; filenames are metadata, never paths.
        if document is None:
            document = Document(owner_id=source.owner_id, source_id=source.id, uri=uri)
            session.add(document)
        document.title = source.name if source.name != "Untitled" else parsed.title or source.name
        document.format = parsed.format
        document.mime_type = MIME_TYPES[parsed.format]
        document.raw_content_or_ref = uri  # Original text/bytes remain on the source.
        document.text_content = parsed.text
        document.content_hash = parsed.content_hash
        parsed.title, parsed.uri = document.title, uri
        document.metadata_json = {
            **(document.metadata_json or {}),
            **parsed.metadata(),
            "input_fingerprint": fingerprint,
            "source_uri": source.source_uri,
            "declared_content_type": source.content_type,
        }
        source.format = parsed.format
        source.content_hash = input_hash
        source.metadata_json = {**source.metadata_json, "chunks_current": False}
        apply_transition(
            source,
            job,
            JobTransition(status=Stage.CHUNKING, documents_found=1, documents_processed=1),
        )
        logger.info("document parsed", extra={"job_id": str(job.id), "format": parsed.format})
        session.flush()
    return True


def _process_website_claim(sessions: sessionmaker, claim: _IngestClaim, settings: Settings) -> bool:
    result = None
    crawl_error: ParseError | None = None
    try:
        result = ingest_website(claim.source_uri, claim.config_json, settings)
    except ParseError as exc:
        crawl_error = exc

    with sessions.begin() as session:
        source = session.scalar(
            select(Source)
            .where(Source.id == claim.source_id, Source.owner_id == claim.owner_id)
            .with_for_update()
        )
        if source is None:
            return True
        job = session.scalar(
            select(IngestionJob)
            .where(
                IngestionJob.id == claim.job_id,
                IngestionJob.source_id == source.id,
                IngestionJob.owner_id == source.owner_id,
                IngestionJob.status.in_(WEB_STATES),
            )
            .with_for_update()
        )
        if job is None:
            return True
        _commit_website_result(session, source, job, settings, result, crawl_error)
        session.flush()
    return True


def _commit_website_result(
    session,
    source: Source,
    job: IngestionJob,
    settings: Settings,
    result,
    crawl_error: ParseError | None,
) -> None:
    apply_transition(source, job, JobTransition(status=Stage.FETCHING))
    try:
        if crawl_error is not None:
            raise crawl_error
        observed = {doc.extra_metadata["final_url"] for doc in result.documents}
        complete = (
            result.metadata.get("frontier_complete") is True
            and not result.metadata.get("skipped_pages")
            and not result.metadata.get("frontier_truncated")
            and not result.metadata.get("page_limit_reached")
        )
        missing = set(result.metadata.get("missing_pages", [])) - observed
        retained = (
            0
            if complete
            else session.scalar(
                select(func.count(Document.id)).where(
                    Document.source_id == source.id,
                    Document.owner_id == source.owner_id,
                    Document.uri.not_in(observed | missing),
                )
            )
        )
        if retained + len(observed) > settings.web_max_pages:
            raise ParseError(
                "crawl_limit_exceeded",
                "Refresh exceeds the retained website page limit; retry with a complete crawl",
            )
    except ParseError as exc:
        apply_transition(
            source,
            job,
            JobTransition(status=Stage.FAILED, error_code=exc.code, error_detail=exc.detail),
        )
        logger.info(
            "website ingestion failed", extra={"job_id": str(job.id), "error_code": exc.code}
        )
        return
    apply_transition(
        source, job, JobTransition(status=Stage.PARSING, documents_found=len(result.documents))
    )
    for parsed in result.documents:
        # The observed final URL is authoritative; an HTML canonical hint is metadata.
        uri = parsed.extra_metadata["final_url"]
        document = session.scalar(
            select(Document).where(
                Document.owner_id == source.owner_id,
                Document.source_id == source.id,
                Document.uri == uri,
            )
        )
        if document is None:
            document = Document(owner_id=source.owner_id, source_id=source.id, uri=uri)
            session.add(document)
        document.title = parsed.title or source.name
        document.format = "html"
        document.mime_type = parsed.extra_metadata["content_type"].split(";", 1)[0].strip().lower()
        document.raw_content_or_ref = uri  # Refetchable; raw HTML is deliberately not retained.
        document.text_content = parsed.text
        document.content_hash = parsed.content_hash
        parsed.title, parsed.uri = document.title, uri
        document.metadata_json = {
            **(document.metadata_json or {}),
            **parsed.metadata(),
            "source_uri": source.source_uri,
        }
    # Only an exhausted, successful frontier is authoritative for absence. A capped
    # or partially failed crawl updates observed pages and retains all unvisited ones.
    if complete:
        session.execute(
            delete(Document).where(
                Document.source_id == source.id,
                Document.owner_id == source.owner_id,
                Document.uri.not_in(observed),
            )
        )
    else:
        # Explicit 404/410 responses can remove previously observed URLs even when
        # unrelated targets failed. Never remove a URL that this crawl did observe.
        if missing:
            session.execute(
                delete(Document).where(
                    Document.source_id == source.id,
                    Document.owner_id == source.owner_id,
                    Document.uri.in_(missing),
                )
            )
    session.flush()
    canonical = session.scalars(
        select(Document).where(
            Document.source_id == source.id, Document.owner_id == source.owner_id
        )
    ).all()
    source.format = "html"
    source.content_type = result.documents[0].extra_metadata["content_type"]
    source.content_hash = hashlib.sha256(
        "\n".join(sorted(doc.uri + " " + doc.content_hash for doc in canonical)).encode()
    ).hexdigest()
    source.metadata_json = {
        **source.metadata_json,
        "chunks_current": False,
        "crawl": {
            **result.metadata,
            "absence_cleanup": complete,
            "canonical_documents": len(canonical),
        },
    }
    apply_transition(
        source,
        job,
        JobTransition(
            status=Stage.CHUNKING,
            documents_found=len(result.documents),
            documents_processed=len(result.documents),
        ),
    )
    logger.info(
        "website parsed",
        extra={"job_id": str(job.id), "documents_processed": len(result.documents)},
    )


def process_website(session, source: Source, job: IngestionJob, settings: Settings) -> None:
    result = None
    crawl_error: ParseError | None = None
    try:
        result = ingest_website(source.source_uri, source.config_json, settings)
    except ParseError as exc:
        crawl_error = exc
    _commit_website_result(session, source, job, settings, result, crawl_error)


def run_worker(sessions: sessionmaker, settings: Settings, stop: Event) -> None:
    while not stop.is_set():
        try:
            # Round-robin across all three stages so queued parses/crawls cannot
            # starve chunking or indexing of already-parsed sources.
            worked = False
            for step in (process_next, process_chunk_next, process_index_next):
                if stop.is_set():
                    break
                if step(sessions, settings):
                    worked = True
            if worked:
                continue
        except SQLAlchemyError as exc:
            # The transaction rolled back. Retry durably on the next poll, without logging input.
            logger.error(
                "ingestion worker database failure", extra={"error_type": type(exc).__name__}
            )
        except Exception as exc:
            logger.error("ingestion worker failure", extra={"error_type": type(exc).__name__})
        stop.wait(settings.worker_poll_seconds)

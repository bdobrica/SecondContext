import argparse
import hashlib
import json
import mimetypes
import os
import sys
import time
from pathlib import Path
from uuid import UUID

import httpx
from pydantic import ValidationError
from sqlalchemy.exc import SQLAlchemyError

from knowledge_bootstrap.config import Settings
from knowledge_bootstrap.database import make_engine, make_sessions
from knowledge_bootstrap.index import IndexError
from knowledge_bootstrap.models import Stage
from knowledge_bootstrap.pipeline import rebuild_index, reindex_source
from knowledge_bootstrap.schemas import JobTransition, JobView
from knowledge_bootstrap.service import ServiceError, transition_job

BOOK_EXTENSIONS = {".pdf", ".epub", ".docx", ".md", ".markdown", ".txt", ".json", ".yaml", ".yml"}
HTTP_COMMANDS = {"ingest", "ingest-dir", "list", "status", "delete", "search"}


def _api_client(url: str, token: str, timeout: float, transport=None) -> httpx.Client:
    if not token:
        raise ValueError(
            "A bearer token is required (pass --token or set "
            "KNOWLEDGE_SHARED_TOKEN / KNOWLEDGE_TOKEN)"
        )
    return httpx.Client(
        base_url=url.rstrip("/"),
        headers={"Authorization": f"Bearer {token}"},
        timeout=timeout,
        follow_redirects=False,
        transport=transport,
    )


def _check_response(response: httpx.Response):
    try:
        payload = response.json()
    except ValueError:
        payload = {"detail": response.text[:300]}
    if response.status_code >= 400:
        err = payload.get("error") if isinstance(payload, dict) else None
        if isinstance(err, dict):
            code = err.get("code", f"http_{response.status_code}")
            detail = err.get("detail", "request failed")
            raise RuntimeError(f"{code}: {detail}")
        raise RuntimeError(f"http_{response.status_code}: {payload}")
    return payload


def _as_items(payload) -> list[dict]:
    if isinstance(payload, list):
        return payload
    if isinstance(payload, dict) and isinstance(payload.get("items"), list):
        return payload["items"]
    return []


def _wait_for_job(
    client: httpx.Client,
    source_id: str,
    job_id: str | None,
    poll_seconds: float,
    max_wait_seconds: float,
    *,
    quiet: bool = False,
) -> dict:
    deadline = time.monotonic() + max_wait_seconds
    last_line = None
    while True:
        jobs_payload = _check_response(client.get(f"/v1/sources/{source_id}/jobs?limit=5"))
        items = _as_items(jobs_payload)
        job = None
        if job_id:
            for item in items:
                if item.get("id") == job_id:
                    job = item
                    break
        if job is None and items:
            job = items[0]
        if job is None:
            raise RuntimeError(f"no ingestion job found for source {source_id}")
        status = job.get("status", "unknown")
        docs = f"{job.get('documents_processed', 0)}/{job.get('documents_found', 0)}"
        line = f"  [{status}] docs={docs} chunks={job.get('chunks_created', 0)}"
        if not quiet and line != last_line:
            print(line, file=sys.stderr)
            last_line = line
        if status in {"ready", "failed"}:
            return job
        if time.monotonic() >= deadline:
            raise RuntimeError(f"timed out waiting for source {source_id} (last status: {status})")
        time.sleep(poll_seconds)


def _ingest_file(
    client: httpx.Client,
    path: Path,
    *,
    name: str | None = None,
    fmt: str = "auto",
    idempotent: bool = True,
) -> dict:
    if not path.is_file():
        raise RuntimeError(f"file not found: {path}")
    data = path.read_bytes()
    content_type = mimetypes.guess_type(path.name)[0] or "application/octet-stream"
    if path.suffix.lower() == ".epub":
        content_type = "application/epub+zip"
    headers = {}
    if idempotent:
        digest = hashlib.sha256(data).hexdigest()[:32]
        headers["Idempotency-Key"] = f"cli-{digest}-{path.name[:64]}"
    form = {"format": fmt}
    if name:
        form["name"] = name
    else:
        form["name"] = path.stem.replace("_", " ").replace("-", " ").strip() or path.name
    response = client.post(
        "/v1/sources/upload",
        data=form,
        files={"file": (path.name, data, content_type)},
        headers=headers,
    )
    return _check_response(response)


def _ingest_url(
    client: httpx.Client,
    url: str,
    *,
    name: str | None = None,
    crawl_scope: str = "page",
    max_pages: int = 1,
) -> dict:
    payload = {
        "kind": "url",
        "name": name or url,
        "source_uri": url,
        "config_json": {"scope": crawl_scope, "max_pages": max_pages},
    }
    response = client.post("/v1/sources", json=payload)
    return _check_response(response)


def _run_http_command(args: argparse.Namespace, transport=None) -> int:
    url = args.url or os.environ.get("KNOWLEDGE_URL") or "http://localhost:8090"
    token = (
        args.token
        or os.environ.get("KNOWLEDGE_SHARED_TOKEN")
        or os.environ.get("KNOWLEDGE_TOKEN")
        or ""
    )
    with _api_client(url, token, args.timeout, transport=transport) as client:
        if args.command == "ingest":
            target = args.target
            if target.startswith(("http://", "https://")):
                accepted = _ingest_url(
                    client,
                    target,
                    name=args.name,
                    crawl_scope=args.crawl_scope,
                    max_pages=args.max_pages,
                )
            else:
                accepted = _ingest_file(
                    client,
                    Path(target),
                    name=args.name,
                    fmt=args.format,
                    idempotent=not args.no_idempotency,
                )
            source = accepted["source"]
            job = accepted["job"]
            final_job = job
            if args.wait:
                final_job = _wait_for_job(
                    client,
                    source["id"],
                    job["id"],
                    args.poll_seconds,
                    args.max_wait,
                    quiet=args.json,
                )
            if args.json:
                print(json.dumps({"source": source, "job": final_job}, indent=2))
            else:
                print(
                    f"Source {source['id']} ({source['name']}): status={final_job['status']} "
                    f"chunks={final_job.get('chunks_created', 0)}"
                )
                if final_job.get("status") == "failed":
                    print(
                        f"Error: {final_job.get('error_code')}: {final_job.get('error_detail')}",
                        file=sys.stderr,
                    )
            return 1 if final_job.get("status") == "failed" else 0

        if args.command == "ingest-dir":
            root = Path(args.directory)
            if not root.is_dir():
                raise RuntimeError(f"directory not found: {root}")
            allowed_exts = (
                {
                    e.strip().lower() if e.strip().startswith(".") else "." + e.strip().lower()
                    for e in args.extensions.split(",")
                    if e.strip()
                }
                if args.extensions
                else BOOK_EXTENSIONS
            )
            iterator = root.rglob("*") if args.recursive else root.iterdir()
            files = sorted(p for p in iterator if p.is_file() and p.suffix.lower() in allowed_exts)
            if not files:
                print(f"No matching files found in {root}", file=sys.stderr)
                return 0
            results = []
            failures = 0
            for path in files:
                if not args.json:
                    print(f"Uploading {path.name}...", file=sys.stderr)
                accepted = _ingest_file(client, path, fmt="auto", idempotent=True)
                source = accepted["source"]
                job = accepted["job"]
                if args.wait:
                    job = _wait_for_job(
                        client,
                        source["id"],
                        job["id"],
                        args.poll_seconds,
                        args.max_wait,
                        quiet=args.json,
                    )
                if job.get("status") == "failed":
                    failures += 1
                results.append({"file": str(path), "source": source, "job": job})
                if not args.json:
                    chunks = job.get("chunks_created", 0)
                    print(f"  -> {source['id']} [{job.get('status')}] chunks={chunks}")
            if args.json:
                print(json.dumps({"items": results, "failures": failures}, indent=2))
            return 1 if failures else 0

        if args.command == "list":
            payload = _check_response(
                client.get("/v1/sources", params={"limit": args.limit, "offset": args.offset})
            )
            if args.json:
                print(json.dumps(payload, indent=2))
                return 0
            items = _as_items(payload)
            if not items:
                print("No sources found.")
                return 0
            print(f"{'ID':<36}  {'STATUS':<10}  {'FORMAT':<8}  {'CHUNKS':>6}  NAME")
            for item in items:
                fmt = item.get("format") or "-"
                chunks = item.get("chunk_count", 0)
                print(
                    f"{item['id']:<36}  {item['status']:<10}  {fmt:<8}  {chunks:>6}  {item['name']}"
                )
            return 0

        if args.command == "status":
            source = _check_response(client.get(f"/v1/sources/{args.source_id}"))
            jobs = _check_response(client.get(f"/v1/sources/{args.source_id}/jobs?limit=5"))
            job_items = _as_items(jobs)
            if args.json:
                print(json.dumps({"source": source, "jobs": job_items}, indent=2))
                return 0
            print(f"Source: {source['id']}  ({source['name']})")
            fmt = source.get("format") or "-"
            print(f"Kind: {source['kind']}  Format: {fmt}  Status: {source['status']}")
            for job in job_items:
                err = (
                    f"  error={job['error_code']}: {job['error_detail']}"
                    if job.get("error_code")
                    else ""
                )
                print(
                    f"  Job {job['id']}: status={job['status']} "
                    f"docs={job.get('documents_processed', 0)}/{job.get('documents_found', 0)} "
                    f"chunks={job.get('chunks_created', 0)}{err}"
                )
            return 0

        if args.command == "delete":
            if not args.yes:
                confirm = input(f"Delete source {args.source_id}? [y/N]: ").strip().lower()
                if confirm not in {"y", "yes"}:
                    print("Canceled.")
                    return 0
            response = client.delete(f"/v1/sources/{args.source_id}")
            if response.status_code >= 400:
                _check_response(response)
            if args.json:
                print(json.dumps({"deleted": str(args.source_id)}))
            else:
                print(f"Deleted source {args.source_id}.")
            return 0

        if args.command == "search":
            payload = _check_response(
                client.post(
                    "/v1/search",
                    json={"query": args.query, "limit": args.limit, "mode": args.mode},
                )
            )
            if args.json:
                print(json.dumps(payload, indent=2))
                return 0
            results = payload.get("results", [])
            if not results:
                print("No matching passages found.")
                return 0
            for idx, item in enumerate(results, start=1):
                loc = " > ".join(item.get("heading_path") or [])
                if item.get("page_start"):
                    page = (
                        f"p.{item['page_start']}"
                        if item["page_start"] == item.get("page_end")
                        else f"pp.{item['page_start']}-{item['page_end']}"
                    )
                    loc = f"{loc} ({page})" if loc else page
                snippet = " ".join(item.get("text", "").split())[:260]
                print(
                    f"[{idx}] {item.get('title', 'Untitled')} | score={item.get('score', 0):.3f}"
                    + (f" | {loc}" if loc else "")
                )
                print(f"    {snippet}")
            return 0
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="SecondContext knowledge service management & operator CLI"
    )
    parser.add_argument("--url", default=None, help="Knowledge service URL (env: KNOWLEDGE_URL)")
    parser.add_argument(
        "--token",
        default=None,
        help="Bearer token (env: KNOWLEDGE_SHARED_TOKEN or KNOWLEDGE_TOKEN)",
    )
    parser.add_argument("--timeout", type=float, default=120.0, help="HTTP request timeout seconds")
    parser.add_argument("--json", action="store_true", help="Emit machine-readable JSON output")
    commands = parser.add_subparsers(dest="command", required=True)

    # HTTP management commands (books, documents, URLs, shared knowledge corpus)
    ingest = commands.add_parser("ingest", help="Ingest a book/document file or website URL")
    ingest.add_argument("target", help="Local file path (PDF, EPUB, DOCX, MD, TXT) or http(s) URL")
    ingest.add_argument("--name", default=None, help="Display title for this source")
    ingest.add_argument(
        "--format",
        default="auto",
        choices=["auto", "pdf", "epub", "docx", "markdown", "text", "json", "yaml"],
        help="Format override for file uploads (default: auto)",
    )
    ingest.add_argument(
        "--crawl-scope",
        default="page",
        choices=["page", "path", "host"],
        help="Crawl scope for URL sources",
    )
    ingest.add_argument("--max-pages", type=int, default=1, help="Max pages for URL sources")
    ingest.add_argument(
        "--wait", action="store_true", help="Wait for ingestion & indexing to finish"
    )
    ingest.add_argument("--poll-seconds", type=float, default=2.0, help="Job poll interval")
    ingest.add_argument("--max-wait", type=float, default=1800.0, help="Max seconds to wait")
    ingest.add_argument(
        "--no-idempotency",
        action="store_true",
        help="Disable SHA-256 idempotency header on file upload",
    )

    ingest_dir = commands.add_parser(
        "ingest-dir", help="Batch-ingest a directory of books/reference documents"
    )
    ingest_dir.add_argument("directory", help="Directory containing PDF/EPUB/DOCX/MD/TXT files")
    ingest_dir.add_argument("--recursive", action="store_true", help="Scan subdirectories")
    ingest_dir.add_argument(
        "--extensions",
        default=None,
        help="Comma-separated extensions (default: .pdf,.epub,.docx,.md,.txt,.json,.yaml)",
    )
    ingest_dir.add_argument(
        "--wait", action="store_true", help="Wait for each book to finish indexing"
    )
    ingest_dir.add_argument("--poll-seconds", type=float, default=2.0, help="Job poll interval")
    ingest_dir.add_argument("--max-wait", type=float, default=1800.0, help="Max wait per file")

    list_cmd = commands.add_parser("list", help="List ingested knowledge sources")
    list_cmd.add_argument("--limit", type=int, default=50)
    list_cmd.add_argument("--offset", type=int, default=0)

    status_cmd = commands.add_parser(
        "status", help="Show source details and ingestion job progress"
    )
    status_cmd.add_argument("source_id", type=UUID)

    delete_cmd = commands.add_parser(
        "delete", help="Delete a knowledge source and its indexed chunks"
    )
    delete_cmd.add_argument("source_id", type=UUID)
    delete_cmd.add_argument("--yes", "-y", action="store_true", help="Skip confirmation prompt")

    search_cmd = commands.add_parser(
        "search", help="Test hybrid search against the knowledge corpus"
    )
    search_cmd.add_argument("query", help="Search query text")
    search_cmd.add_argument("--limit", type=int, default=5)
    search_cmd.add_argument("--mode", default="hybrid", choices=["hybrid", "dense", "sparse"])

    # Direct-DB operator maintenance commands
    transition = commands.add_parser(
        "transition-job", help="Exercise K1 or update a job as an operator"
    )
    transition.add_argument("job_id", type=UUID)
    transition.add_argument("status", choices=list(Stage))
    transition.add_argument("--owner", required=True)
    transition.add_argument("--documents-found", type=int)
    transition.add_argument("--documents-processed", type=int)
    transition.add_argument("--chunks-created", type=int)
    transition.add_argument("--error-code")
    transition.add_argument("--error-detail")
    reindex = commands.add_parser("reindex-source", help="Queue a durable projection-only retry")
    reindex.add_argument("source_id", type=UUID)
    reindex.add_argument("--owner", required=True)
    for name in ("rebuild-index", "reconcile-index"):
        rebuild = commands.add_parser(
            name, help="Replay canonical owner chunks and remove orphan points"
        )
        rebuild.add_argument("--owner", required=True)
    return parser


def main(argv: list[str] | None = None, *, transport=None) -> None:
    parser = build_parser()
    args = parser.parse_args(argv)
    if args.command in HTTP_COMMANDS:
        try:
            code = _run_http_command(args, transport=transport)
        except (ValueError, RuntimeError, httpx.HTTPError) as exc:
            print(f"error: {exc}", file=sys.stderr)
            sys.exit(1)
        if code:
            sys.exit(code)
        return

    engine = None
    try:
        settings = Settings()
        if args.owner not in settings.auth_tokens:
            parser.error("--owner must be a configured knowledge owner")
        engine = make_engine(settings)
        sessions = make_sessions(engine)
        if args.command == "reindex-source":
            with sessions() as session:
                _, job = reindex_source(session, args.owner, args.source_id)
                print(JobView.model_validate(job).model_dump_json(indent=2))
            return
        if args.command in {"rebuild-index", "reconcile-index"}:
            if not settings.indexing_enabled:
                parser.error("indexing must be enabled for rebuild/reconciliation")
            jobs = rebuild_index(sessions, settings, args.owner)
            print("\n".join(JobView.model_validate(job).model_dump_json() for job in jobs))
            if any(job.status != Stage.READY for job in jobs):
                sys.exit(1)
            return
        change = JobTransition(
            status=args.status,
            documents_found=args.documents_found,
            documents_processed=args.documents_processed,
            chunks_created=args.chunks_created,
            error_code=args.error_code,
            error_detail=args.error_detail,
        )
        with make_sessions(engine)() as session:
            job = transition_job(session, args.owner, args.job_id, change)
            print(JobView.model_validate(job).model_dump_json(indent=2))
    except (ServiceError, IndexError) as exc:
        print(f"{exc.code}: {exc.detail}", file=sys.stderr)
        sys.exit(1)
    except (ValidationError, SQLAlchemyError) as exc:
        # Avoid printing URLs, credentials or submitted input from exception messages.
        print(f"{type(exc).__name__}: check configuration, arguments and database", file=sys.stderr)
        sys.exit(1)
    finally:
        if engine is not None:
            engine.dispose()


if __name__ == "__main__":
    main()

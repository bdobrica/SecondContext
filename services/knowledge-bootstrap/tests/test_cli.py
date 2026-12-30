import json
from uuid import uuid4

import httpx
import pytest

from knowledge_bootstrap.cli import main


def test_cli_ingest_list_status_search_delete(tmp_path, capsys):
    book = tmp_path / "Designing-Data-Intensive-Applications.epub"
    book.write_bytes(b"PK\x03\x04fake-epub-bytes")
    source_id = str(uuid4())
    job_id = str(uuid4())
    polls = {"count": 0}
    seen_requests = []

    def handler(request: httpx.Request) -> httpx.Response:
        assert request.headers.get("Authorization") == "Bearer shared-secret-token"
        seen_requests.append((request.method, request.url.path))
        if request.method == "POST" and request.url.path == "/v1/sources/upload":
            assert request.headers.get("Idempotency-Key", "").startswith("cli-")
            return httpx.Response(
                202,
                json={
                    "source": {
                        "id": source_id,
                        "name": "Designing Data Intensive Applications",
                        "status": "pending",
                    },
                    "job": {
                        "id": job_id,
                        "status": "pending",
                        "documents_found": 0,
                        "documents_processed": 0,
                        "chunks_created": 0,
                    },
                },
            )
        if request.method == "GET" and request.url.path == f"/v1/sources/{source_id}/jobs":
            polls["count"] += 1
            status = "indexing" if polls["count"] == 1 else "ready"
            return httpx.Response(
                200,
                json=[
                    {
                        "id": job_id,
                        "status": status,
                        "documents_found": 1,
                        "documents_processed": 1,
                        "chunks_created": 420 if status == "ready" else 0,
                    }
                ],
            )
        if request.method == "GET" and request.url.path == "/v1/sources":
            return httpx.Response(
                200,
                json=[
                    {
                        "id": source_id,
                        "name": "Designing Data Intensive Applications",
                        "status": "ready",
                        "format": "epub",
                        "chunk_count": 420,
                    }
                ],
            )
        if request.method == "GET" and request.url.path == f"/v1/sources/{source_id}":
            return httpx.Response(
                200,
                json={
                    "id": source_id,
                    "name": "Designing Data Intensive Applications",
                    "kind": "file",
                    "format": "epub",
                    "status": "ready",
                },
            )
        if request.method == "POST" and request.url.path == "/v1/search":
            return httpx.Response(
                200,
                json={
                    "results": [
                        {
                            "title": "Designing Data Intensive Applications",
                            "score": 0.91,
                            "heading_path": ["Chapter 5", "Replication"],
                            "page_start": 151,
                            "page_end": 152,
                            "text": (
                                "Leader-based replication keeps replicas in sync "
                                "via write-ahead logs."
                            ),
                        }
                    ]
                },
            )
        if request.method == "DELETE" and request.url.path == f"/v1/sources/{source_id}":
            return httpx.Response(204)
        return httpx.Response(404, json={"error": {"code": "not_found", "detail": "missing"}})

    transport = httpx.MockTransport(handler)
    base = ["--url", "http://knowledge.local:8090", "--token", "shared-secret-token"]

    main(
        [*base, "--json", "ingest", str(book), "--wait", "--poll-seconds", "0.01"],
        transport=transport,
    )
    out = json.loads(capsys.readouterr().out)
    assert out["source"]["id"] == source_id
    assert out["job"]["status"] == "ready"
    assert out["job"]["chunks_created"] == 420

    main([*base, "list"], transport=transport)
    assert "Designing Data Intensive Applications" in capsys.readouterr().out

    main([*base, "status", source_id], transport=transport)
    assert "chunks=420" in capsys.readouterr().out

    main([*base, "search", "leader-based replication"], transport=transport)
    search_out = capsys.readouterr().out
    assert "Chapter 5 > Replication (pp.151-152)" in search_out
    assert "write-ahead logs" in search_out

    main([*base, "delete", source_id, "--yes"], transport=transport)
    assert f"Deleted source {source_id}." in capsys.readouterr().out


def test_cli_ingest_dir_and_error_handling(tmp_path, capsys):
    (tmp_path / "book1.pdf").write_bytes(b"%PDF-1.7\n")
    (tmp_path / "book2.md").write_text("# MLOps Guide\n\nFeature stores.", encoding="utf-8")
    (tmp_path / "ignore.png").write_bytes(b"\x89PNG")
    uploaded = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/v1/sources/upload":
            uploaded.append(request.headers.get("Idempotency-Key"))
            sid = str(uuid4())
            jid = str(uuid4())
            return httpx.Response(
                202,
                json={
                    "source": {"id": sid, "name": "book", "status": "ready"},
                    "job": {"id": jid, "status": "ready", "chunks_created": 10},
                },
            )
        return httpx.Response(404)

    transport = httpx.MockTransport(handler)
    main(
        [
            "--url",
            "http://knowledge.local:8090",
            "--token",
            "shared-secret-token",
            "--json",
            "ingest-dir",
            str(tmp_path),
        ],
        transport=transport,
    )
    out = json.loads(capsys.readouterr().out)
    assert len(out["items"]) == 2
    assert out["failures"] == 0
    assert len(uploaded) == 2

    with pytest.raises(SystemExit) as exc:
        main(["--url", "http://knowledge.local:8090", "list"], transport=transport)
    assert exc.value.code == 1
    assert "bearer token is required" in capsys.readouterr().err

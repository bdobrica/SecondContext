from knowledge_bootstrap.config import BOOK_PROFILE_OVERRIDES, Settings


def test_books_profile_and_token_synthesis(monkeypatch):
    monkeypatch.setenv(
        "KNOWLEDGE_DATABASE_URL", "postgresql+psycopg://user:pass@localhost:5432/kb_test"
    )
    monkeypatch.delenv("KNOWLEDGE_AUTH_TOKENS", raising=False)
    monkeypatch.setenv("KNOWLEDGE_SHARED_TOKEN", "shared-token-1234567890")
    monkeypatch.setenv("KNOWLEDGE_PRIVATE_TOKEN", "private-token-abcdefghij")
    monkeypatch.setenv("KNOWLEDGE_INGEST_PROFILE", "books")

    s = Settings()
    assert set(s.auth_tokens.keys()) == {"local", "shared"}
    assert s.auth_tokens["shared"].get_secret_value() == "shared-token-1234567890"
    assert s.auth_tokens["local"].get_secret_value() == "private-token-abcdefghij"
    assert s.max_file_bytes == BOOK_PROFILE_OVERRIDES["max_file_bytes"]
    assert s.max_pdf_pages == BOOK_PROFILE_OVERRIDES["max_pdf_pages"]
    assert s.max_chunks_per_source == BOOK_PROFILE_OVERRIDES["max_chunks_per_source"]

    # Explicit override still wins over books preset.
    monkeypatch.setenv("KNOWLEDGE_MAX_PDF_PAGES", "4200")
    s2 = Settings()
    assert s2.max_pdf_pages == 4200
    assert s2.max_file_bytes == BOOK_PROFILE_OVERRIDES["max_file_bytes"]

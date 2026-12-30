#!/usr/bin/env python3
"""Validate SecondContext root .env configuration and print a safe summary."""

import json
import sys
from pathlib import Path


def parse_env(path: Path) -> tuple[dict[str, str], list[str]]:
    values: dict[str, str] = {}
    errors: list[str] = []
    seen: dict[str, int] = {}
    for lineno, raw in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if "=" not in line:
            errors.append(f"{path}:{lineno}: invalid line (missing '='): {line[:60]!r}")
            continue
        key, val = line.split("=", 1)
        key = key.strip()
        val = val.strip()
        if not key or any(c.isspace() for c in key):
            errors.append(f"{path}:{lineno}: invalid variable name {key!r}")
            continue
        if len(val) >= 2 and val[0] == val[-1] and val[0] in {"'", '"'}:
            val = val[1:-1]
        if key in seen:
            errors.append(f"{path}:{lineno}: duplicate key {key} (first seen on line {seen[key]})")
        seen[key] = lineno
        values[key] = val
    return values, errors


def mask(val: str) -> str:
    if not val:
        return "(unset)"
    if len(val) <= 8:
        return "****"
    return f"{val[:4]}...{val[-4:]} ({len(val)} chars)"


def main() -> int:
    env_path = Path(sys.argv[1]) if len(sys.argv) > 1 else Path(".env")
    if not env_path.is_file():
        print(f"ERROR: {env_path} not found. Copy .env.example to .env first.", file=sys.stderr)
        return 1

    env, errors = parse_env(env_path)
    warnings: list[str] = []

    if not env.get("OPENAI_API_KEY"):
        warnings.append("OPENAI_API_KEY is empty (live LLM/embedding calls will fail).")

    learning_mode = (env.get("LEARNING_MODE") or "opt_in").lower()
    if learning_mode not in {"opt_in", "enabled", "disabled"}:
        errors.append(f"LEARNING_MODE={learning_mode!r} must be one of: opt_in, enabled, disabled")

    auth_enabled = (env.get("AUTH_ENABLED") or "false").lower() in {"1", "true", "t"}
    if learning_mode == "enabled" and not auth_enabled:
        warnings.append(
            "LEARNING_MODE=enabled with AUTH_ENABLED=false: personal conversational learning and "
            "/memory/inspector require an authenticated identity. Set AUTH_ENABLED=true and "
            "AUTH_BEARER_TOKENS=dev-user=<token> when ready."
        )
    if auth_enabled and not (env.get("AUTH_BEARER_TOKENS") or env.get("AUTH_SERVICE_TOKENS")):
        errors.append("AUTH_ENABLED=true requires AUTH_BEARER_TOKENS or AUTH_SERVICE_TOKENS.")

    examples_file = env.get("LEARNING_EXAMPLES_FILE", "")
    if examples_file:
        p = Path(examples_file)
        if not p.is_file():
            errors.append(f"LEARNING_EXAMPLES_FILE not found: {examples_file}")
        else:
            try:
                parsed = json.loads(p.read_text(encoding="utf-8"))
                if not isinstance(parsed, list):
                    errors.append("LEARNING_EXAMPLES_FILE must contain a JSON array.")
            except json.JSONDecodeError as exc:
                errors.append(f"LEARNING_EXAMPLES_FILE invalid JSON: {exc}")

    knowledge_enabled = (env.get("KNOWLEDGE_ENABLED") or "false").lower() in {"1", "true", "t"}
    if knowledge_enabled:
        shared = env.get("KNOWLEDGE_SHARED_TOKEN", "")
        private = env.get("KNOWLEDGE_PRIVATE_TOKEN", "")
        subject_tokens = env.get("KNOWLEDGE_SUBJECT_TOKENS", "")
        if not shared and not private and not subject_tokens:
            errors.append(
                "KNOWLEDGE_ENABLED=true requires KNOWLEDGE_SHARED_TOKEN, KNOWLEDGE_PRIVATE_TOKEN, "
                "or KNOWLEDGE_SUBJECT_TOKENS."
            )
        if shared and len(shared) < 16:
            errors.append("KNOWLEDGE_SHARED_TOKEN must be at least 16 characters.")
        if private and len(private) < 16:
            errors.append("KNOWLEDGE_PRIVATE_TOKEN must be at least 16 characters.")
        if shared and private and shared == private:
            errors.append("KNOWLEDGE_SHARED_TOKEN and KNOWLEDGE_PRIVATE_TOKEN must be different.")
        profile = (env.get("KNOWLEDGE_INGEST_PROFILE") or "standard").lower()
        if profile not in {"standard", "books"}:
            errors.append(f"KNOWLEDGE_INGEST_PROFILE={profile!r} must be 'standard' or 'books'.")

    print(f"SecondContext configuration check ({env_path})")
    print("-" * 56)
    print(f"  LLM model:         {env.get('OPENAI_CHAT_MODEL', 'gpt-4.1-mini')} ({env.get('OPENAI_BASE_URL', 'https://api.openai.com/v1')})")
    print(f"  OpenAI key:        {mask(env.get('OPENAI_API_KEY', ''))}")
    print(f"  Embedding model:   {env.get('OPENAI_EMBEDDING_MODEL', 'text-embedding-3-small')}")
    print(f"  Learning mode:     {learning_mode} (model={env.get('LEARNING_MODEL') or env.get('OPENAI_CHAT_MODEL', 'gpt-4.1-mini')})")
    print(f"  Examples file:     {examples_file or '(built-in defaults)'}")
    print(f"  Knowledge enabled: {knowledge_enabled} (profile={env.get('KNOWLEDGE_INGEST_PROFILE', 'standard')})")
    if knowledge_enabled:
        print(f"  Shared token:      {mask(env.get('KNOWLEDGE_SHARED_TOKEN', ''))}")
        print(f"  Private token:     {mask(env.get('KNOWLEDGE_PRIVATE_TOKEN', ''))}")
    print(f"  Auth enabled:      {auth_enabled}")
    print("-" * 56)

    for w in warnings:
        print(f"WARNING: {w}")
    for e in errors:
        print(f"ERROR:   {e}", file=sys.stderr)

    if errors:
        print(f"\nFAIL: {len(errors)} error(s) found.", file=sys.stderr)
        return 1
    print("\nOK: configuration is valid.")
    return 0


if __name__ == "__main__":
    sys.exit(main())

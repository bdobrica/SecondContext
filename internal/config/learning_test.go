package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadLearningConfigDefaultsAndOverrides(t *testing.T) {
	keys := []string{
		"LEARNING_MODE",
		"LEARNING_BASE_URL",
		"LEARNING_API_KEY",
		"LEARNING_MODEL",
		"LEARNING_REQUEST_TIMEOUT",
		"LEARNING_EXAMPLES_FILE",
		"LEARNING_EXAMPLES_JSON",
		"OPENAI_BASE_URL",
		"OPENAI_API_KEY",
		"OPENAI_CHAT_MODEL",
		"OPENAI_REQUEST_TIMEOUT",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
	t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")
	t.Setenv("OPENAI_API_KEY", "sk-main")
	t.Setenv("OPENAI_CHAT_MODEL", "gpt-4.1")
	t.Setenv("OPENAI_REQUEST_TIMEOUT", "30s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.Learning.Mode != LearningModeOptIn {
		t.Fatalf("expected opt_in default, got %q", cfg.Learning.Mode)
	}
	if cfg.Learning.Model != "gpt-4.1" || cfg.Learning.APIKey != "sk-main" || cfg.Learning.UsesSeparateClient(cfg.OpenAI) {
		t.Fatalf("expected learning config to inherit OpenAI defaults: %+v", cfg.Learning)
	}

	examplesPath := filepath.Join(t.TempDir(), "examples.json")
	examplesJSON := `[
		{
			"input": "My birthday is on April 6th.",
			"observations": [
				{
					"definition": "birthday",
					"data": {"date": "April 6th"},
					"summary": "The user's birthday is on April 6th.",
					"type": "personal_fact",
					"quote": "My birthday is on April 6th.",
					"topics": ["birthday"]
				}
			]
		},
		{
			"input": "Hey, how are you?",
			"observations": []
		}
	]`
	if err := os.WriteFile(examplesPath, []byte(examplesJSON), 0o600); err != nil {
		t.Fatalf("write examples: %v", err)
	}

	t.Setenv("LEARNING_MODE", "enabled")
	t.Setenv("LEARNING_BASE_URL", "https://cheap.example.com/v1")
	t.Setenv("LEARNING_API_KEY", "sk-cheap")
	t.Setenv("LEARNING_MODEL", "gpt-6-luna")
	t.Setenv("LEARNING_REQUEST_TIMEOUT", "12s")
	t.Setenv("LEARNING_EXAMPLES_FILE", examplesPath)

	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load override: %v", err)
	}
	if cfg.Learning.Mode != LearningModeEnabled {
		t.Fatalf("expected enabled, got %q", cfg.Learning.Mode)
	}
	if cfg.Learning.Model != "gpt-6-luna" || cfg.Learning.RequestTimeout != 12*time.Second || !cfg.Learning.UsesSeparateClient(cfg.OpenAI) {
		t.Fatalf("unexpected learning override: %+v", cfg.Learning)
	}
	if len(cfg.Learning.Examples) != 2 || cfg.Learning.Examples[0].Observations[0].Definition != "birthday" || len(cfg.Learning.Examples[1].Observations) != 0 {
		t.Fatalf("unexpected parsed examples: %+v", cfg.Learning.Examples)
	}

	// Reject conflicting file + inline examples
	t.Setenv("LEARNING_EXAMPLES_JSON", `[]`)
	if _, err := Load(); err == nil {
		t.Fatalf("expected conflict error when both file and json are set")
	}

	// Reject invalid mode
	t.Setenv("LEARNING_EXAMPLES_FILE", "")
	t.Setenv("LEARNING_EXAMPLES_JSON", "")
	t.Setenv("LEARNING_MODE", "invalid")
	if _, err := Load(); err == nil {
		t.Fatalf("expected error for invalid LEARNING_MODE")
	}

	// Reject invalid URL with credentials
	t.Setenv("LEARNING_MODE", "disabled")
	t.Setenv("LEARNING_BASE_URL", "https://user:pass@cheap.example.com/v1")
	if _, err := Load(); err == nil {
		t.Fatalf("expected error for LEARNING_BASE_URL with credentials")
	}
}

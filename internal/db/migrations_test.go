package db

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateDownMigrationTarget(t *testing.T) {
	t.Run("blocks crossing migration 5", func(t *testing.T) {
		err := validateDownMigrationTarget(10, 6, func() (bool, error) {
			t.Fatal("should reject migration 5 before querying meeting notes")
			return false, nil
		})
		if err == nil || !strings.Contains(err.Error(), "migration 5") {
			t.Fatalf("expected migration 5 refusal, got %v", err)
		}
	})

	t.Run("blocks crossing migration 9 when meeting notes exist", func(t *testing.T) {
		err := validateDownMigrationTarget(10, 2, func() (bool, error) {
			return true, nil
		})
		if err == nil || !strings.Contains(err.Error(), "meeting-note captures") {
			t.Fatalf("expected migration 9 refusal, got %v", err)
		}
	})

	t.Run("propagates meeting note lookup error", func(t *testing.T) {
		err := validateDownMigrationTarget(9, 1, func() (bool, error) {
			return false, errors.New("db unavailable")
		})
		if err == nil || !strings.Contains(err.Error(), "db unavailable") {
			t.Fatalf("expected wrapped lookup error, got %v", err)
		}
	})

	t.Run("allows crossing migration 9 when no meeting notes exist", func(t *testing.T) {
		if err := validateDownMigrationTarget(9, 1, func() (bool, error) { return false, nil }); err != nil {
			t.Fatalf("expected clean rollback across 9, got %v", err)
		}
	})

	t.Run("allows rolling back migration 10 without touching migration 9", func(t *testing.T) {
		err := validateDownMigrationTarget(10, 1, func() (bool, error) {
			t.Fatal("should not check meeting notes when staying at version 9")
			return false, nil
		})
		if err != nil {
			t.Fatalf("expected rollback from 10 to 9 to pass, got %v", err)
		}
	})
}

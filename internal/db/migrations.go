package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"

	"github.com/bdobrica/SecondContext/internal/config"
)

func RunMigrationsUp(cfg config.PostgresConfig, migrationsDir string) error {
	m, err := newMigrator(cfg, migrationsDir)
	if err != nil {
		return err
	}
	defer closeMigrator(m)

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}

	return nil
}

func RunMigrationsDown(cfg config.PostgresConfig, migrationsDir string, steps int) error {
	m, err := newMigrator(cfg, migrationsDir)
	if err != nil {
		return err
	}
	defer closeMigrator(m)

	if steps <= 0 {
		steps = 1
	}

	version, dirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		return nil
	}
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("database schema version %d is dirty; inspect schema state and resolve with migrate force before rolling back", version)
	}
	if err := validateDownMigrationTarget(version, steps, func() (bool, error) {
		return hasMeetingNoteCaptures(cfg)
	}); err != nil {
		return err
	}

	if err := m.Steps(-steps); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}

	return nil
}

func validateDownMigrationTarget(version uint, steps int, checkMeetingNotes func() (bool, error)) error {
	target := int(version) - steps
	if version >= 5 && target < 5 {
		return errors.New("conversation history fences require migration 5; roll back the application without dropping this schema")
	}
	if version >= 9 && target < 9 && checkMeetingNotes != nil {
		hasNotes, err := checkMeetingNotes()
		if err != nil {
			return fmt.Errorf("check meeting-note captures before downgrading schema 9: %w", err)
		}
		if hasNotes {
			return errors.New("remove meeting-note captures explicitly before downgrading schema 9")
		}
	}
	return nil
}

func hasMeetingNoteCaptures(cfg config.PostgresConfig) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, cfg.ConnectionString())
	if err != nil {
		return false, config.SanitizeError(err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	}()
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM learning_captures WHERE source_kind = 'meeting_note')`).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func ForceMigrationVersion(cfg config.PostgresConfig, migrationsDir string, version int) error {
	if version < 0 {
		return fmt.Errorf("invalid migration version %d", version)
	}
	m, err := newMigrator(cfg, migrationsDir)
	if err != nil {
		return err
	}
	defer closeMigrator(m)

	return m.Force(version)
}

func MigrationVersion(cfg config.PostgresConfig, migrationsDir string) (uint, bool, error) {
	m, err := newMigrator(cfg, migrationsDir)
	if err != nil {
		return 0, false, err
	}
	defer closeMigrator(m)

	return m.Version()
}

func newMigrator(cfg config.PostgresConfig, migrationsDir string) (*migrate.Migrate, error) {
	resolvedDir, err := filepath.Abs(migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("resolve migrations dir: %w", err)
	}

	m, err := migrate.New("file://"+resolvedDir, cfg.ConnectionString())
	if err != nil {
		return nil, config.SanitizeError(err)
	}

	return m, nil
}

func closeMigrator(m *migrate.Migrate) {
	if m == nil {
		return
	}

	_, _ = m.Close()
}

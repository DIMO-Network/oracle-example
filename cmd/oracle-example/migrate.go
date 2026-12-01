package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"github.com/DIMO-Network/oracle-example/internal/config"
	"github.com/google/subcommands"
	_ "github.com/lib/pq" // required for this to work
	"github.com/pressly/goose/v3"
	"github.com/rs/zerolog"
)

type migrateDBCmd struct {
	logger   zerolog.Logger
	settings config.Settings

	up   bool
	down bool
}

func (*migrateDBCmd) Name() string     { return "migrate" }
func (*migrateDBCmd) Synopsis() string { return "migrate database to latest version" }
func (*migrateDBCmd) Usage() string {
	return `migrate [-up | -down]:
	migrates database up or down accordingly. No argument default is up.
  `
}

func (p *migrateDBCmd) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&p.up, "up", false, "up database")
	f.BoolVar(&p.down, "down", false, "down database")
}

const migrationsDir = "internal/db/migrations"

// migrationLockTimeout is how long a migration waits for a table lock, in
// milliseconds. Postgres queues every later query on the table behind a waiting
// ALTER TABLE, so without a limit one long transaction stops all job traffic. On
// timeout the migration rolls back and the init container retries.
const migrationLockTimeout = 5000

func (p *migrateDBCmd) Execute(ctx context.Context, _ *flag.FlagSet, _ ...interface{}) subcommands.ExitStatus {
	// set default
	command := "up"
	if p.down {
		command = "down"
	}
	fmt.Printf("migrate command received is: %s \n", command)

	if err := migrateDatabase(ctx, &p.settings, command, migrationsDir); err != nil {
		p.logger.Fatal().Err(err).Msg("failed to migrate database")
	}
	// if we add any code migrations import _ "github.com/DIMO-Network/oracle-example/migrations" // migrations won't work without this

	return subcommands.ExitSuccess
}

// migrateDatabase runs the goose migrations in dir. It uses its own connection, so
// it can set a lock timeout that the app's queries don't get.
func migrateDatabase(ctx context.Context, settings *config.Settings, command, dir string) error {
	dsn := fmt.Sprintf("%s lock_timeout=%d", settings.DB.BuildConnectionString(true), migrationLockTimeout)
	dbInst, err := sql.Open("postgres", dsn)
	if err != nil {
		return fmt.Errorf("failed to open db connection: %w", err)
	}
	defer dbInst.Close() //nolint:errcheck

	if err := dbInst.PingContext(ctx); err != nil {
		return fmt.Errorf("failed to ping db: %w", err)
	}

	// manually run sql to create schema
	if _, err := dbInst.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", settings.DB.Name)); err != nil {
		return fmt.Errorf("could not create schema: %w", err)
	}
	// set the table to use the same schema
	goose.SetTableName(settings.DB.Name + ".migrations")
	if err := goose.RunContext(ctx, command, dbInst, dir); err != nil {
		return fmt.Errorf("failed to apply go code migrations: %w", err)
	}

	return nil
}

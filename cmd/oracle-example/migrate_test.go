package main

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/DIMO-Network/oracle-example/internal/config"
	"github.com/DIMO-Network/oracle-example/internal/test"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
)

const testMigrationsDir = "../../internal/db/migrations"

// versionBeforeRiverUpgrade is the last migration before River v0.51's schema
// (River migrations 007 and 008): the schema River v0.20 ran on.
const versionBeforeRiverUpgrade = 20250625163045

// startDatabaseBeforeRiverUpgrade starts an empty Postgres and migrates it to the
// schema River v0.20 ran on.
func startDatabaseBeforeRiverUpgrade(t *testing.T) (*config.Settings, *sql.DB) {
	t.Helper()
	ctx := context.Background()

	container, settings := test.StartEmptyContainerDatabase(ctx, t)
	t.Cleanup(func() { _ = container.Terminate(ctx) })

	dbConn, err := sql.Open("postgres", settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dbConn.Close() })

	_, err = dbConn.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", settings.DB.Name))
	require.NoError(t, err)
	goose.SetTableName(settings.DB.Name + ".migrations")
	require.NoError(t, goose.UpToContext(ctx, dbConn, testMigrationsDir, versionBeforeRiverUpgrade))

	return &settings, dbConn
}

// insertRiverJob writes a job row the way River v0.20 did: max_attempts is given,
// since the column has no default before migration 007.
func insertRiverJob(t *testing.T, dbConn *sql.DB, state, kind, args string) int64 {
	t.Helper()
	var id int64
	err := dbConn.QueryRow(`
		INSERT INTO river_job (state, attempt, max_attempts, attempted_at, kind, args, queue)
		VALUES ($1::river_job_state, CASE WHEN $1 = 'available' THEN 0 ELSE 1 END, 25,
		        CASE WHEN $1 = 'available' THEN NULL ELSE now() END, $2, $3::jsonb, 'default')
		RETURNING id`, state, kind, args).Scan(&id)
	require.NoError(t, err)
	return id
}

func riverJobSnapshot(t *testing.T, dbConn *sql.DB) []string {
	t.Helper()
	rows, err := dbConn.Query(`SELECT id || ' ' || state || ' ' || attempt || ' ' || max_attempts || ' ' || kind || ' ' || args::text FROM river_job ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck
	var out []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

func requireTableExists(t *testing.T, dbConn *sql.DB, table string, exists bool) {
	t.Helper()
	var found bool
	require.NoError(t, dbConn.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, "oracle_example."+table).Scan(&found))
	require.Equal(t, exists, found, "table %s", table)
}

type upgradeProbeArgs struct{}

func (upgradeProbeArgs) Kind() string { return "upgrade_probe" }

type upgradeProbeWorker struct {
	river.WorkerDefaults[upgradeProbeArgs]
}

func (upgradeProbeWorker) Work(context.Context, *river.Job[upgradeProbeArgs]) error { return nil }

// TestMigrateDatabaseUpgradesRiverWithJobsInFlight starts from the schema River
// v0.20 ran on, with jobs queued and in flight, and runs the migrate step the init
// container runs. No job may be touched, and a job queued before the upgrade must
// complete on River v0.51 after it.
func TestMigrateDatabaseUpgradesRiverWithJobsInFlight(t *testing.T) {
	ctx := context.Background()
	settings, dbConn := startDatabaseBeforeRiverUpgrade(t)

	queued := insertRiverJob(t, dbConn, "available", upgradeProbeArgs{}.Kind(), `{}`)
	insertRiverJob(t, dbConn, "running", "onboard", `{"vin": "running"}`)
	insertRiverJob(t, dbConn, "retryable", "verify", `{"vin": "retryable"}`)
	before := riverJobSnapshot(t, dbConn)

	require.NoError(t, migrateDatabase(ctx, settings, "up", testMigrationsDir))

	require.Equal(t, before, riverJobSnapshot(t, dbConn), "migrating must not change queued or in-flight jobs")
	requireTableExists(t, dbConn, "river_client", false)
	requireTableExists(t, dbConn, "river_client_queue", false)
	requireTableExists(t, dbConn, "river_notification", true)
	var maxAttemptsDefault string
	require.NoError(t, dbConn.QueryRow(`SELECT column_default FROM information_schema.columns
		WHERE table_schema = 'oracle_example' AND table_name = 'river_job' AND column_name = 'max_attempts'`).Scan(&maxAttemptsDefault))
	require.Equal(t, "25", maxAttemptsDefault)

	// River v0.51 works the job queued before the upgrade.
	pool, err := pgxpool.New(ctx, settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	workers := river.NewWorkers()
	river.AddWorker(workers, upgradeProbeWorker{})
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:            map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}},
		Workers:           workers,
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 50 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })

	require.Eventually(t, func() bool {
		job, err := client.JobGet(ctx, queued)
		return err == nil && job.FinalizedAt != nil
	}, 30*time.Second, 20*time.Millisecond, "job %d queued before the upgrade never completed", queued)

	// The rollback path, and back up.
	require.NoError(t, migrateDatabase(ctx, settings, "down", testMigrationsDir))
	require.NoError(t, migrateDatabase(ctx, settings, "down", testMigrationsDir))
	requireTableExists(t, dbConn, "river_client", true)
	requireTableExists(t, dbConn, "river_notification", false)
	require.NoError(t, migrateDatabase(ctx, settings, "up", testMigrationsDir))
	requireTableExists(t, dbConn, "river_notification", true)
}

// TestMigrateDatabaseGivesUpOnBlockedLock holds a lock the River upgrade needs, as
// a long transaction would, and checks the migrate step fails on its own and leaves
// the schema as it was, rather than waiting and stopping all job traffic behind it.
func TestMigrateDatabaseGivesUpOnBlockedLock(t *testing.T) {
	ctx := context.Background()
	settings, dbConn := startDatabaseBeforeRiverUpgrade(t)

	blocker, err := dbConn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.Exec(`LOCK TABLE oracle_example.river_job IN ACCESS SHARE MODE`)
	require.NoError(t, err)

	err = migrateDatabase(ctx, settings, "up", testMigrationsDir)
	require.ErrorContains(t, err, "lock timeout")
	requireTableExists(t, dbConn, "river_client", true)
	requireTableExists(t, dbConn, "river_notification", false)

	// A retry works once the lock has gone, which is what the init container does.
	require.NoError(t, blocker.Rollback())
	require.NoError(t, migrateDatabase(ctx, settings, "up", testMigrationsDir))
	requireTableExists(t, dbConn, "river_notification", true)
}

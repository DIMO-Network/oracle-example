package onboarding

import (
	"context"
	"database/sql"
	"testing"
	"time"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

// TestNextSDWalletIndexUsesTheWriter: the next SD wallet index was taken on the
// reader. nextval writes, and a read replica refuses it.
func TestNextSDWalletIndexUsesTheWriter(t *testing.T) {
	pdb, settings := startTestDatabase(t)

	// The reader is a read-only connection, as a replica is.
	readOnly, err := sql.Open("postgres", settings.DB.BuildConnectionString(true)+" default_transaction_read_only=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = readOnly.Close() })
	pdb.DBS().Reader = &db.DB{DB: readOnly}

	w := &OnboardingWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb}
	first, err := w.GetNextSDWalletIndex(context.Background())
	require.NoError(t, err)
	second, err := w.GetNextSDWalletIndex(context.Background())
	require.NoError(t, err)
	require.Greater(t, second.NextVal, first.NextVal)
}

// TestMintRecoveryWorkerTimeout: the recovery job had River's default timeout of a
// minute, too short for a run that looks many mints up on chain. It runs up to
// the next period's run now.
func TestMintRecoveryWorkerTimeout(t *testing.T) {
	require.Equal(t, MintRecoveryInterval, NewMintRecoveryWorker(nil).Timeout(nil))

	// A run that times out while it recovers a record leaves the rest to the next.
	k := newMintTest(t)
	for _, vin := range []string{"ABCDEFG1234500801", "ABCDEFG1234500802"} {
		record := k.record(k.insert(vin, null.Int64{}).VIN)
		record.OnboardingStatus = OnboardingStatusConnectSuccess
		k.restore(record)
	}
	ctx, cancel := context.WithCancel(k.ctx)
	jobs := timeoutJobs{cancel: cancel}

	require.ErrorIs(t, k.recoveryOn(newFakeChain()).RecoverAll(ctx, &jobs), context.Canceled)
	require.Equal(t, 1, jobs.calls, "the second record is left to the next run")
}

// timeoutJobs lists no jobs, and times the run out as it's first asked.
type timeoutJobs struct {
	cancel context.CancelFunc
	calls  int
}

func (j *timeoutJobs) JobList(context.Context, *river.JobListParams) (*river.JobListResult, error) {
	j.calls++
	j.cancel()
	return &river.JobListResult{}, nil
}

// TestWalletIndexIsUnique: an SD wallet index is a mint's idempotency key, since
// the registry mints its SD address once. Nothing stopped two VINs from holding the
// same index, and only one of them could have minted.
func TestWalletIndexIsUnique(t *testing.T) {
	pdb, _ := startTestDatabase(t)
	ctx := context.Background()

	insertRecord(t, pdb, &dbmodels.Vin{Vin: "ABCDEFG1234500901", WalletIndex: null.Int64From(7)})
	second := &dbmodels.Vin{Vin: "ABCDEFG1234500902", WalletIndex: null.Int64From(7)}
	require.ErrorContains(t, second.Insert(ctx, pdb.DBS().Writer, boil.Infer()), "vins_wallet_index_unique")

	// Records without an index are many.
	insertRecord(t, pdb, &dbmodels.Vin{Vin: "ABCDEFG1234500903"})
	insertRecord(t, pdb, &dbmodels.Vin{Vin: "ABCDEFG1234500904"})
}

// TestWalletIndexHeldWhileAMintJobRuns: a failed mint's SD wallet index was let go
// once the VIN's last mint job started more than the cool-down ago, even while that
// job was still marked running. A send can hang that long, and a takeover then
// minted a second vehicle. The index is held while any mint job for the VIN runs.
func TestWalletIndexHeldWhileAMintJobRuns(t *testing.T) {
	k := newMintTest(t)
	pool, err := pgxpool.New(k.ctx, k.settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{SkipUnknownJobCheck: true})
	require.NoError(t, err)

	args := k.insert("ABCDEFG1234501001", null.Int64{})
	record := k.record(args.VIN)
	record.OnboardingStatus = OnboardingStatusMintFailure
	record.WalletIndex = null.Int64From(9800)
	k.restore(record)

	// A mint job for the VIN started two hours ago, and is still marked running.
	job, err := client.Insert(k.ctx, args, nil)
	require.NoError(t, err)
	_, err = k.pdb.DBS().Writer.ExecContext(k.ctx, `UPDATE river_job SET state = 'running', attempt = 1, created_at = $1, attempted_at = $1 WHERE id = $2`,
		time.Now().Add(-2*time.Hour), job.Job.ID)
	require.NoError(t, err)

	released, err := k.recoveryOn(newFakeChain()).ReleasableWalletIndex(k.ctx, client, record)
	require.NoError(t, err)
	require.False(t, released)

	// Once the job ended, longer than the cool-down ago, the index can go.
	_, err = k.pdb.DBS().Writer.ExecContext(k.ctx, `UPDATE river_job SET state = 'discarded', finalized_at = $1 WHERE id = $2`,
		time.Now().Add(-2*time.Hour), job.Job.ID)
	require.NoError(t, err)
	released, err = k.recoveryOn(newFakeChain()).ReleasableWalletIndex(k.ctx, client, record)
	require.NoError(t, err)
	require.True(t, released)
}

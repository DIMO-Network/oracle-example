package onboarding

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/oracle-example/internal/test"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

const migrationsDirRelPath = "../db/migrations"

var (
	walletA = common.HexToAddress("0x00000000000000000000000000000000000000A1")
	walletB = common.HexToAddress("0x00000000000000000000000000000000000000B2")
)

// startTestDatabase starts a migrated Postgres for the length of the test.
func startTestDatabase(t *testing.T) (*db.Store, config.Settings) {
	t.Helper()
	ctx := context.Background()
	pdb, container, settings := test.StartContainerDatabase(ctx, t, migrationsDirRelPath)
	t.Cleanup(func() { _ = container.Terminate(ctx) })
	return &pdb, settings
}

// fakeVendor records whom it was asked to validate and connect for, and answers
// every VIN with the status. onConnect, if set, runs as a VIN is connected, which
// then fails with connectErr if that's set; onDisconnect runs as a VIN is
// disconnected.
type fakeVendor struct {
	status          string
	validatedFor    []common.Address
	connectedVINs   []string
	disconnectedVIN []string
	onConnect       func()
	connectErr      error
	onDisconnect    func()
}

func (f *fakeVendor) Validate(owner common.Address, vins []string) ([]VendorCapabilityStatus, error) {
	f.validatedFor = append(f.validatedFor, owner)
	result := make([]VendorCapabilityStatus, 0, len(vins))
	for _, vin := range vins {
		result = append(result, VendorCapabilityStatus{VIN: vin, Status: f.status})
	}
	return result, nil
}

func (f *fakeVendor) Connect(vins []string) ([]VendorConnectionStatus, error) {
	f.connectedVINs = append(f.connectedVINs, vins...)
	if f.onConnect != nil {
		f.onConnect()
	}
	return nil, f.connectErr
}

func (f *fakeVendor) Disconnect(vins []string) ([]VendorConnectionStatus, error) {
	f.disconnectedVIN = append(f.disconnectedVIN, vins...)
	if f.onDisconnect != nil {
		f.onDisconnect()
	}
	return nil, nil
}

func insertRecord(t *testing.T, pdb *db.Store, record *dbmodels.Vin) {
	t.Helper()
	require.NoError(t, record.Insert(context.Background(), pdb.DBS().Writer, boil.Infer()))
}

func findRecord(t *testing.T, pdb *db.Store, vin string) *dbmodels.Vin {
	t.Helper()
	record, err := dbmodels.FindVin(context.Background(), pdb.DBS().Reader, vin)
	require.NoError(t, err)
	return record
}

func TestVerifyIsBoundToTheOnboardingOwner(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	settings.EnableVendorCapabilityCheck = true

	newWorker := func(vendor VendorOnboardingAPI) *VerifyWorker {
		return &VerifyWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, vendor: vendor}
	}
	// A record whose VIN is decoded, so verify goes straight to the vendor.
	decoded := func(vin string, owner common.Address) *dbmodels.Vin {
		return &dbmodels.Vin{
			Vin:                vin,
			OnboardingStatus:   OnboardingStatusDecodingSuccess,
			DeviceDefinitionID: null.StringFrom("ford_bronco_2025"),
			OwnerAddress:       null.StringFrom(owner.Hex()),
		}
	}

	t.Run("a job queued before another wallet took the onboarding over is cancelled", func(t *testing.T) {
		insertRecord(t, pdb, decoded("ABCDEFG1234567890", walletB))
		vendor := &fakeVendor{status: "capable"}

		err := newWorker(vendor).Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: "ABCDEFG1234567890", Owner: walletA}})

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		require.Empty(t, vendor.validatedFor, "the vendor isn't asked for another wallet's onboarding")
		require.Equal(t, OnboardingStatusDecodingSuccess, findRecord(t, pdb, "ABCDEFG1234567890").OnboardingStatus)
	})

	t.Run("the vendor validates the VIN for the owner", func(t *testing.T) {
		insertRecord(t, pdb, decoded("ABCDEFG1234567891", walletA))
		vendor := &fakeVendor{status: "capable"}

		require.NoError(t, newWorker(vendor).Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: "ABCDEFG1234567891", Owner: walletA}}))

		require.Equal(t, []common.Address{walletA}, vendor.validatedFor)
		require.Equal(t, OnboardingStatusVendorValidationSuccess, findRecord(t, pdb, "ABCDEFG1234567891").OnboardingStatus)
	})

	t.Run("a VIN the vendor refuses for the owner fails verification", func(t *testing.T) {
		insertRecord(t, pdb, decoded("ABCDEFG1234567892", walletA))
		vendor := &fakeVendor{status: "notCapable"}

		err := newWorker(vendor).Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: "ABCDEFG1234567892", Owner: walletA}})

		require.Error(t, err)
		require.Equal(t, OnboardingStatusVendorValidationFailure, findRecord(t, pdb, "ABCDEFG1234567892").OnboardingStatus)
	})
}

// failingDecoder is a VIN decoder that is down.
type failingDecoder struct{}

func (failingDecoder) DecodeVin(string, string) (*service.DecodeVinResponse, error) {
	return nil, errors.New("decoder unavailable")
}

// retryNow retries a failed job right away.
type retryNow struct{}

func (retryNow) NextRetry(*rivertype.JobRow) time.Time { return time.Now() }

// TestFailingVerifyGivesUp: a verification that kept failing stayed retryable for
// about 18 days with River's default of 25 attempts. All that time it counted as
// a job working on the VIN, so no other wallet could take the VIN over. It gives
// up after VerifyMaxAttempts now.
func TestFailingVerifyGivesUp(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	insertRecord(t, pdb, &dbmodels.Vin{
		Vin:              "ABCDEFG1234567890",
		OnboardingStatus: OnboardingStatusSubmitUnknown,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
	})

	workers := river.NewWorkers()
	river.AddWorker(workers, &VerifyWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, dd: failingDecoder{}})
	pool, err := pgxpool.New(ctx, settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:            map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}},
		Workers:           workers,
		RetryPolicy:       retryNow{},
		FetchCooldown:     10 * time.Millisecond,
		FetchPollInterval: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() { _ = client.Stop(ctx) })

	inserted, err := client.Insert(ctx, VerifyArgs{VIN: "ABCDEFG1234567890", CountryCode: "USA", Owner: walletA}, nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		job, err := client.JobGet(ctx, inserted.Job.ID)
		return err == nil && job.State == rivertype.JobStateDiscarded
	}, 30*time.Second, 50*time.Millisecond)
	job, err := client.JobGet(ctx, inserted.Job.ID)
	require.NoError(t, err)
	require.Equal(t, VerifyMaxAttempts, job.Attempt)

	live, err := HasLiveJob(ctx, client, "ABCDEFG1234567890")
	require.NoError(t, err)
	require.False(t, live, "the VIN can be taken over")
	require.Equal(t, OnboardingStatusDecodingFailure, findRecord(t, pdb, "ABCDEFG1234567890").OnboardingStatus)
}

func TestMintJobIsBoundToTheOnboardingOwner(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	settings.EnableVendorConnection = true

	insertRecord(t, pdb, &dbmodels.Vin{
		Vin:              "ABCDEFG1234567890",
		OnboardingStatus: OnboardingStatusVendorValidationSuccess,
		OwnerAddress:     null.StringFrom(walletB.Hex()),
	})
	vendor := &fakeVendor{}
	w := &OnboardingWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, vendor: vendor}

	err := w.Work(ctx, &river.Job[OnboardingArgs]{Args: OnboardingArgs{VIN: "ABCDEFG1234567890", Owner: walletA}})

	var cancelled *river.JobCancelError
	require.ErrorAs(t, err, &cancelled)
	require.Empty(t, vendor.connectedVINs, "nothing is connected for another wallet's onboarding")
	require.Equal(t, OnboardingStatusVendorValidationSuccess, findRecord(t, pdb, "ABCDEFG1234567890").OnboardingStatus)
}

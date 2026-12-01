package onboarding

import (
	"context"
	"testing"
	"time"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

// decoder decodes every VIN to testDeviceDefinitionID. onDecode, if set, runs as
// a VIN is decoded.
type decoder struct{ onDecode func() }

func (d decoder) DecodeVin(string, string) (*service.DecodeVinResponse, error) {
	if d.onDecode != nil {
		d.onDecode()
	}
	return &service.DecodeVinResponse{DeviceDefinitionID: testDeviceDefinitionID}, nil
}

// TestVerifyLeavesRecordsPastVerificationAlone: a verify job skipped only a record
// at exactly VendorValidationSuccess, and saved the whole record it read when it
// started, unchecked. On a minted record it set the status back to verified, which
// stranded the VIN; on a record minted while it decoded, it wrote the record's
// empty SD wallet index over the mint's, and the next mint got a new SD address.
// It leaves a record verified or past it alone now, and saves only its own
// columns, on a record it's still verifying.
func TestVerifyLeavesRecordsPastVerificationAlone(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	newWorker := func(dd service.DeviceDefinitionsAPI) *VerifyWorker {
		return &VerifyWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, identity: fakeIdentity{}, dd: dd, vendor: &fakeVendor{status: "capable"}}
	}

	t.Run("a minted record", func(t *testing.T) {
		minted := connectedRecord("ABCDEFG1234561001", 111)
		insertRecord(t, pdb, minted)

		require.NoError(t, newWorker(decoder{}).Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: minted.Vin, Owner: walletA}}))

		record := findRecord(t, pdb, minted.Vin)
		require.Equal(t, OnboardingStatusMintSuccess, record.OnboardingStatus)
		require.Equal(t, minted.VehicleTokenID, record.VehicleTokenID)
		require.Equal(t, minted.SyntheticTokenID, record.SyntheticTokenID)
		require.Equal(t, minted.WalletIndex, record.WalletIndex)
	})

	t.Run("a record that moved past verification while it was verified", func(t *testing.T) {
		const vin = "ABCDEFG1234561002"
		insertRecord(t, pdb, &dbmodels.Vin{Vin: vin, OnboardingStatus: OnboardingStatusSubmitUnknown, OwnerAddress: null.StringFrom(walletA.Hex())})
		// The VIN is verified and its mint sent while this job decodes it.
		moved := func() {
			record := findRecord(t, pdb, vin)
			record.OnboardingStatus = OnboardingStatusMintPending
			record.DeviceDefinitionID = null.StringFrom(testDeviceDefinitionID)
			record.WalletIndex = null.Int64From(9900)
			_, err := record.Update(ctx, pdb.DBS().Writer, boil.Infer())
			require.NoError(t, err)
		}

		err := newWorker(decoder{onDecode: moved}).Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: vin, Owner: walletA}})

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		record := findRecord(t, pdb, vin)
		require.Equal(t, OnboardingStatusMintPending, record.OnboardingStatus)
		require.Equal(t, null.Int64From(9900), record.WalletIndex)
	})
}

// TestVerifySaveFailureFailsTheJob: a verify job's saves logged their errors and
// returned nil, so a verification whose result wasn't saved succeeded, and left
// the record short of verified for good.
func TestVerifySaveFailureFailsTheJob(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	refuseStatus(t, pdb, OnboardingStatusVendorValidationSuccess)
	const vin = "ABCDEFG1234561003"
	insertRecord(t, pdb, &dbmodels.Vin{Vin: vin, OnboardingStatus: OnboardingStatusSubmitUnknown, OwnerAddress: null.StringFrom(walletA.Hex())})
	w := &VerifyWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, identity: fakeIdentity{}, dd: decoder{}, vendor: &fakeVendor{status: "capable"}}

	err := w.Work(ctx, &river.Job[VerifyArgs]{Args: VerifyArgs{VIN: vin, Owner: walletA}})

	require.ErrorContains(t, err, "status refused")
	require.Equal(t, OnboardingStatusDecodingSuccess, findRecord(t, pdb, vin).OnboardingStatus)
}

// TestVerifyTimeoutCoversItsWait: verify jobs had River's default timeout of a
// minute, though waiting for a decoded VIN's device definition alone pauses for up
// to a minute, before the decoder, identity-api and vendor calls around it. A
// verification that took the wait was cancelled midway. Its timeout covers the
// wait with room to spare now, and the wait stops when River cancels the job.
func TestVerifyTimeoutCoversItsWait(t *testing.T) {
	w := &VerifyWorker{logger: zerolog.Nop(), identity: fakeIdentity{}}
	require.GreaterOrEqual(t, w.Timeout(nil), deviceDefinitionWaitAttempts*deviceDefinitionWaitInterval+time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err := w.getOrWaitForDeviceDefinition(ctx, "unknown_definition")
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), deviceDefinitionWaitInterval, "a cancelled job stops waiting")
}

package onboarding

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"github.com/DIMO-Network/go-transactions"
	registry "github.com/DIMO-Network/go-transactions/contracts"
	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

// errNoBurnResult is the transactions client's answer for a burn whose receipt has
// no burn event.
var errNoBurnResult = errors.New("no result found")

// burnTransactor sends burns. onSend, if set, runs as a burn is sent, which then
// fails with sendErr if that's set. Their results can't be read if resultErr is
// set.
type burnTransactor struct {
	onSend    func()
	sendErr   error
	resultErr error
	sent      int
}

func (b *burnTransactor) SendSignedUserOperation(*zerodev.UserOperation, bool) (*zerodev.UserOperationResult, error) {
	b.sent++
	if b.onSend != nil {
		b.onSend()
	}
	if b.sendErr != nil {
		return nil, b.sendErr
	}
	return &zerodev.UserOperationResult{}, nil
}

func (b *burnTransactor) GetBurnSDByOwnerResult(*zerodev.UserOperationResult) (*transactions.BurnSDByOwnerResult, error) {
	if b.resultErr != nil {
		return nil, b.resultErr
	}
	return &transactions.BurnSDByOwnerResult{RegistrySyntheticDeviceNodeBurned: registry.RegistrySyntheticDeviceNodeBurned{SyntheticDeviceNode: big.NewInt(1)}}, nil
}

func (b *burnTransactor) GetBurnVehicleByOwnerResult(*zerodev.UserOperationResult) (*transactions.BurnVehicleByOwnerResult, error) {
	if b.resultErr != nil {
		return nil, b.resultErr
	}
	return &transactions.BurnVehicleByOwnerResult{RegistryVehicleNodeBurned: registry.RegistryVehicleNodeBurned{VehicleNode: big.NewInt(1)}}, nil
}

// connectedRecord is a VIN onboarded and connected: its vehicle and SD minted.
func connectedRecord(vin string, vehicle int64) *dbmodels.Vin {
	return &dbmodels.Vin{
		Vin:              vin,
		OnboardingStatus: OnboardingStatusMintSuccess,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(vehicle),
		SyntheticTokenID: null.Int64From(vehicle + 1000),
		WalletIndex:      null.Int64From(vehicle),
		ConnectionStatus: null.StringFrom("succeeded"),
	}
}

// TestBurnWithUnreadableResult: a burn was sent, but its result couldn't be read.
// The workers unlocked their mutex a second time, a fatal error that took the
// whole process down; past that, they recorded the burn as succeeded and read the
// missing result. Now the job fails, and the record keeps what the burn may not
// have burned, so it can be submitted again.
func TestBurnWithUnreadableResult(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)

	t.Run("disconnect", func(t *testing.T) {
		insertRecord(t, pdb, connectedRecord("ABCDEFG1234560001", 101))
		w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{resultErr: errNoBurnResult}, vendor: &fakeVendor{}}

		err := w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: "ABCDEFG1234560001"}})

		require.ErrorIs(t, err, errNoBurnResult)
		record := findRecord(t, pdb, "ABCDEFG1234560001")
		require.Equal(t, OnboardingStatusBurnSDFailure, record.OnboardingStatus)
		require.Equal(t, null.Int64From(1101), record.SyntheticTokenID)
		require.Equal(t, null.Int64From(101), record.WalletIndex)
	})

	t.Run("delete", func(t *testing.T) {
		record := connectedRecord("ABCDEFG1234560002", 102)
		record.OnboardingStatus = OnboardingStatusBurnSDSuccess
		record.SyntheticTokenID = null.Int64{}
		record.WalletIndex = null.Int64{}
		insertRecord(t, pdb, record)
		w := &DeleteWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{resultErr: errNoBurnResult}, vendor: &fakeVendor{}}

		err := w.Work(ctx, &river.Job[DeleteArgs]{Args: DeleteArgs{VIN: "ABCDEFG1234560002"}})

		require.ErrorIs(t, err, errNoBurnResult)
		record = findRecord(t, pdb, "ABCDEFG1234560002")
		require.Equal(t, OnboardingStatusBurnVehicleFailure, record.OnboardingStatus)
		require.Equal(t, null.Int64From(102), record.VehicleTokenID)
	})
}

// TestDisconnectSavesItsFailures: the disconnect and delete workers' saves wrote
// outside the transaction they opened and returned the commit's error instead of
// the write's, so a failed save went unnoticed: the disconnect went on to burn the
// SD of a record that still said it was connected. And a disconnect that failed
// to save marked the record ConnectFailure, which no disconnect is submitted for.
func TestDisconnectSavesItsFailures(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)

	// The database refuses to record a disconnection.
	_, err := pdb.DBS().Writer.ExecContext(ctx, `
		CREATE FUNCTION refuse_disconnection() RETURNS trigger AS $$
		BEGIN
			IF NEW.disconnection_status = 'succeeded' THEN
				RAISE EXCEPTION 'disconnection refused';
			END IF;
			RETURN NEW;
		END
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER refuse_disconnection BEFORE UPDATE ON vins FOR EACH ROW EXECUTE FUNCTION refuse_disconnection();`)
	require.NoError(t, err)

	insertRecord(t, pdb, connectedRecord("ABCDEFG1234560003", 103))
	tr := &burnTransactor{}
	w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: tr, vendor: &fakeVendor{}}

	err = w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: "ABCDEFG1234560003"}})

	require.ErrorContains(t, err, "disconnection refused")
	require.Zero(t, tr.sent, "the SD isn't burned")
	record := findRecord(t, pdb, "ABCDEFG1234560003")
	require.Equal(t, OnboardingStatusDisconnectFailure, record.OnboardingStatus)
	require.True(t, IsDisconnectFailed(record.OnboardingStatus), "the disconnect can be submitted again")
	require.Equal(t, null.Int64From(1103), record.SyntheticTokenID)

	t.Run("delete", func(t *testing.T) {
		// A vehicle another record has already can't be saved.
		insertRecord(t, pdb, &dbmodels.Vin{Vin: "ABCDEFG1234560004", VehicleTokenID: null.Int64From(300)})
		record := &dbmodels.Vin{Vin: "ABCDEFG1234560005"}
		require.NoError(t, record.Insert(ctx, pdb.DBS().Writer, boil.Infer()))
		record.VehicleTokenID = null.Int64From(300)

		w := &DeleteWorker{logger: zerolog.Nop(), dbs: pdb}
		require.Error(t, w.update(ctx, record, record.OnboardingStatus, boil.Whitelist(dbmodels.VinColumns.VehicleTokenID)))
	})
}

// refuseStatus makes the database refuse to save any of the statuses on any
// record, as a failing save would.
func refuseStatus(t *testing.T, pdb *db.Store, statuses ...int) {
	t.Helper()
	refused := make([]string, 0, len(statuses))
	for _, status := range statuses {
		refused = append(refused, strconv.Itoa(status))
	}
	_, err := pdb.DBS().Writer.ExecContext(context.Background(), fmt.Sprintf(`
		CREATE FUNCTION refuse_status() RETURNS trigger AS $$
		BEGIN
			IF NEW.onboarding_status IN (%s) THEN
				RAISE EXCEPTION 'status refused';
			END IF;
			RETURN NEW;
		END
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER refuse_status BEFORE UPDATE ON vins FOR EACH ROW EXECUTE FUNCTION refuse_status();`, strings.Join(refused, ", ")))
	require.NoError(t, err)
}

// TestBurnSaveFailureFailsTheJob: a disconnect or delete whose burn landed but
// whose final save failed dropped the save's error and succeeded: the record
// stayed short of burned for good, with nothing to say so.
func TestBurnSaveFailureFailsTheJob(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	refuseStatus(t, pdb, OnboardingStatusBurnSDSuccess, OnboardingStatusBurnVehicleSuccess)

	t.Run("disconnect", func(t *testing.T) {
		insertRecord(t, pdb, connectedRecord("ABCDEFG1234560011", 121))
		w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{}, vendor: &fakeVendor{}}

		err := w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: "ABCDEFG1234560011"}})

		require.ErrorContains(t, err, "status refused")
		require.Equal(t, OnboardingStatusDisconnectSuccess, findRecord(t, pdb, "ABCDEFG1234560011").OnboardingStatus)
	})

	t.Run("delete", func(t *testing.T) {
		record := connectedRecord("ABCDEFG1234560012", 122)
		record.OnboardingStatus = OnboardingStatusBurnSDSuccess
		record.SyntheticTokenID = null.Int64{}
		record.WalletIndex = null.Int64{}
		insertRecord(t, pdb, record)
		w := &DeleteWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{}, vendor: &fakeVendor{}}

		err := w.Work(ctx, &river.Job[DeleteArgs]{Args: DeleteArgs{VIN: "ABCDEFG1234560012"}})

		require.ErrorContains(t, err, "status refused")
		require.Equal(t, OnboardingStatusBurnSDSuccess, findRecord(t, pdb, "ABCDEFG1234560012").OnboardingStatus)
	})
}

// burned saves the record as a finished disconnect leaves it: its SD burned.
func burned(t *testing.T, pdb *db.Store, vin string) {
	t.Helper()
	record := findRecord(t, pdb, vin)
	record.OnboardingStatus = OnboardingStatusBurnSDSuccess
	record.SyntheticTokenID = null.Int64{}
	record.WalletIndex = null.Int64{}
	record.DisconnectionStatus = null.StringFrom("succeeded")
	_, err := record.Update(context.Background(), pdb.DBS().Writer, boil.Infer())
	require.NoError(t, err)
}

// TestStaleBurnJobKeepsTheBurn: a disconnect or delete job read the record before
// another job for the VIN burned it, and wrote what it had read back over the
// burn: a failed status with the burned SD or vehicle. Their saves happen only
// while the record is still at the status the job read or last saved now, and
// the job is cancelled otherwise.
func TestStaleBurnJobKeepsTheBurn(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	settings.EnableVendorConnection = true
	errBurned := errors.New("ERC721: invalid token ID")

	t.Run("disconnect", func(t *testing.T) {
		const vin = "ABCDEFG1234560021"
		insertRecord(t, pdb, connectedRecord(vin, 141))
		// Another disconnect finishes while this one disconnects the vendor.
		vendor := &fakeVendor{onDisconnect: func() { burned(t, pdb, vin) }}
		tr := &burnTransactor{sendErr: errBurned}
		w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: tr, vendor: vendor}

		err := w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: vin}})

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		require.Zero(t, tr.sent)
		record := findRecord(t, pdb, vin)
		require.Equal(t, OnboardingStatusBurnSDSuccess, record.OnboardingStatus)
		require.False(t, record.SyntheticTokenID.Valid, "the burned SD isn't written back")
		require.False(t, record.WalletIndex.Valid)
	})

	t.Run("delete", func(t *testing.T) {
		const vin = "ABCDEFG1234560022"
		record := connectedRecord(vin, 142)
		record.OnboardingStatus = OnboardingStatusBurnSDSuccess
		record.SyntheticTokenID = null.Int64{}
		record.WalletIndex = null.Int64{}
		insertRecord(t, pdb, record)
		// Another deletion burns the vehicle as this one sends its burn.
		tr := &burnTransactor{sendErr: errBurned, onSend: func() {
			deleted := findRecord(t, pdb, vin)
			deleted.OnboardingStatus = OnboardingStatusBurnVehicleSuccess
			deleted.VehicleTokenID = null.Int64{}
			_, err := deleted.Update(ctx, pdb.DBS().Writer, boil.Infer())
			require.NoError(t, err)
		}}
		w := &DeleteWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: tr, vendor: &fakeVendor{}}

		err := w.Work(ctx, &river.Job[DeleteArgs]{Args: DeleteArgs{VIN: vin}})

		require.ErrorIs(t, err, errBurned, "the burn's error, not masked by the refused save")
		record = findRecord(t, pdb, vin)
		require.Equal(t, OnboardingStatusBurnVehicleSuccess, record.OnboardingStatus)
		require.False(t, record.VehicleTokenID.Valid, "the burned vehicle isn't written back")
	})
}

// sdChain is the chain as an SD lookup sees it: the SDs in sds are minted, and the
// registry has the SDs in addresses by their address.
type sdChain struct {
	sds       map[int64]bool
	addresses map[common.Address]int64
}

func (c sdChain) SyntheticDeviceIDByAddress(_ context.Context, sdAddress common.Address) (int64, error) {
	return c.addresses[sdAddress], nil
}

func (c sdChain) SyntheticDeviceExists(_ context.Context, sdTokenID int64) (bool, error) {
	return c.sds[sdTokenID], nil
}

// TestFailedBurnSettlesAgainstTheChain: a disconnect whose SD burn landed, but
// whose result couldn't be read, left the record at BurnSDFailure with the burned
// SD. Once identity-api indexed the burn, the VIN's disconnect data no longer
// matched, and nothing moved the record on. A failed burn is settled against the
// chain now: an SD gone from chain is recorded burned.
func TestFailedBurnSettlesAgainstTheChain(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)

	testCases := []struct {
		name       string
		vin        string
		vehicle    int64
		tr         *burnTransactor
		sdOnChain  bool
		wantStatus int
	}{
		{name: "an unreadable burn that landed", vin: "ABCDEFG1234560031", vehicle: 151, tr: &burnTransactor{resultErr: errNoBurnResult}, wantStatus: OnboardingStatusBurnSDSuccess},
		{name: "an unreadable burn that didn't land", vin: "ABCDEFG1234560032", vehicle: 152, tr: &burnTransactor{resultErr: errNoBurnResult}, sdOnChain: true, wantStatus: OnboardingStatusBurnSDFailure},
		{name: "a burn of an SD burned already", vin: "ABCDEFG1234560033", vehicle: 153, tr: &burnTransactor{sendErr: errors.New("ERC721: invalid token ID")}, wantStatus: OnboardingStatusBurnSDSuccess},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			insertRecord(t, pdb, connectedRecord(tc.vin, tc.vehicle))
			sd := tc.vehicle + 1000
			w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: tc.tr, chain: sdChain{sds: map[int64]bool{sd: tc.sdOnChain}}, vendor: &fakeVendor{}}

			err := w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: tc.vin}})

			record := findRecord(t, pdb, tc.vin)
			require.Equal(t, tc.wantStatus, record.OnboardingStatus)
			if tc.wantStatus == OnboardingStatusBurnSDSuccess {
				require.NoError(t, err)
				require.False(t, record.SyntheticTokenID.Valid)
				require.False(t, record.WalletIndex.Valid)
			} else {
				require.Error(t, err)
				require.Equal(t, null.Int64From(sd), record.SyntheticTokenID, "the disconnect can be submitted again")
			}
		})
	}
}

// TestInterruptedDisconnectRunsAgain: a disconnect submitted again after its job
// died between the vendor disconnect and the burn repeats every step: the vendor
// disconnect of a VIN disconnected already, then the burn.
func TestInterruptedDisconnectRunsAgain(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	settings.EnableVendorConnection = true
	record := connectedRecord("ABCDEFG1234560041", 161)
	record.OnboardingStatus = OnboardingStatusDisconnectSuccess
	record.ConnectionStatus = null.String{}
	record.DisconnectionStatus = null.StringFrom("succeeded")
	insertRecord(t, pdb, record)
	vendor := &fakeVendor{}
	tr := &burnTransactor{}
	w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: tr, vendor: vendor}

	require.NoError(t, w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: record.Vin}}))

	require.Equal(t, []string{record.Vin}, vendor.disconnectedVIN)
	require.Equal(t, 1, tr.sent)
	saved := findRecord(t, pdb, record.Vin)
	require.Equal(t, OnboardingStatusBurnSDSuccess, saved.OnboardingStatus)
	require.False(t, saved.SyntheticTokenID.Valid)
	require.False(t, saved.WalletIndex.Valid)
}

// TestSDBurnedReadsTheAddressThenTheNFT: whether a record's SD was burned was read
// from the registry's SD for its wallet index's address, which reported the SD
// burned when the address had none, and failed when the address had another SD,
// though the index may not be the SD's: one minted elsewhere, say. Only an address
// with the record's SD settles it now; otherwise the SD's NFT does.
func TestSDBurnedReadsTheAddressThenTheNFT(t *testing.T) {
	ctx := context.Background()
	wallets := service.NewSDWalletsService(ctx, zerolog.Nop(), config.Settings{SDWalletsSeed: sdWalletsSeed})
	sdAddress, err := wallets.GetAddress(5)
	require.NoError(t, err)
	record := &dbmodels.Vin{Vin: "ABCDEFG1234560051", SyntheticTokenID: null.Int64From(700), WalletIndex: null.Int64From(5)}

	testCases := []struct {
		name      string
		addressSD int64
		nftExists bool
		burned    bool
	}{
		{name: "the address has the record's SD", addressSD: 700, burned: false},
		{name: "the address has no SD, and the NFT exists", addressSD: 0, nftExists: true, burned: false},
		{name: "the address has no SD, and the NFT is gone", addressSD: 0, burned: true},
		{name: "the address has another SD, and the NFT exists", addressSD: 701, nftExists: true, burned: false},
		{name: "the address has another SD, and the NFT is gone", addressSD: 701, burned: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			chain := sdChain{sds: map[int64]bool{700: tc.nftExists}, addresses: map[common.Address]int64{sdAddress: tc.addressSD}}
			burned, err := SDBurned(ctx, chain, wallets, record)
			require.NoError(t, err)
			require.Equal(t, tc.burned, burned)
		})
	}
}

// TestBurnJobsReadTheWriter: disconnect and delete jobs read their record from the
// reader, a replica that may lag the writer their saves compare against.
func TestBurnJobsReadTheWriter(t *testing.T) {
	ctx := context.Background()
	pdb, settings := startTestDatabase(t)
	insertRecord(t, pdb, connectedRecord("ABCDEFG1234560061", 171))
	deleted := connectedRecord("ABCDEFG1234560062", 172)
	deleted.OnboardingStatus = OnboardingStatusBurnSDSuccess
	deleted.SyntheticTokenID = null.Int64{}
	deleted.WalletIndex = null.Int64{}
	insertRecord(t, pdb, deleted)

	// The reader is down.
	reader, err := sql.Open("postgres", settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	pdb.DBS().Reader = &db.DB{DB: reader}

	disconnect := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{}, vendor: &fakeVendor{}}
	require.NoError(t, disconnect.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: "ABCDEFG1234560061"}}))
	require.Equal(t, OnboardingStatusBurnSDSuccess, findRecordFromWriter(t, pdb, "ABCDEFG1234560061").OnboardingStatus)

	del := &DeleteWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{}, vendor: &fakeVendor{}}
	require.NoError(t, del.Work(ctx, &river.Job[DeleteArgs]{Args: DeleteArgs{VIN: "ABCDEFG1234560062"}}))
	require.Equal(t, OnboardingStatusBurnVehicleSuccess, findRecordFromWriter(t, pdb, "ABCDEFG1234560062").OnboardingStatus)
}

func findRecordFromWriter(t *testing.T, pdb *db.Store, vin string) *dbmodels.Vin {
	t.Helper()
	record, err := dbmodels.FindVin(context.Background(), pdb.DBS().Writer, vin)
	require.NoError(t, err)
	return record
}

// TestDisconnectSavesItsStatusPastItsTimeout: a disconnect cancelled by River at
// its timeout, once the vendor disconnected the VIN, saved its status with the
// cancelled context, which failed: the record kept saying the VIN was connected.
func TestDisconnectSavesItsStatusPastItsTimeout(t *testing.T) {
	pdb, settings := startTestDatabase(t)
	settings.EnableVendorConnection = true
	insertRecord(t, pdb, connectedRecord("ABCDEFG1234560071", 181))
	ctx, cancel := context.WithCancel(context.Background())
	vendor := &fakeVendor{onDisconnect: cancel}
	w := &DisconnectWorker{settings: &settings, logger: zerolog.Nop(), dbs: pdb, tr: &burnTransactor{}, vendor: vendor}

	require.Error(t, w.Work(ctx, &river.Job[DisconnectArgs]{Args: DisconnectArgs{VIN: "ABCDEFG1234560071"}}))

	require.Equal(t, OnboardingStatusDisconnectFailure, findRecord(t, pdb, "ABCDEFG1234560071").OnboardingStatus)
}

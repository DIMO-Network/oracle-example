package onboarding

import (
	"context"
	"fmt"
	"github.com/DIMO-Network/go-transactions"
	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"sync"
	"time"
)

type DisconnectArgs struct {
	VIN           string                 `json:"vin" river:"unique"`
	UserOperation *zerodev.UserOperation `json:"userOperation"`
}

func (a DisconnectArgs) Kind() string {
	return "disconnect"
}

// InsertOpts: a burn runs once, and a VIN has one disconnect job queued or
// working at a time. A second one, from a double submit say, is skipped as a
// duplicate: it would read the record before the first burned, and write it back.
func (a DisconnectArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: liveJobStates,
		},
	}
}

// sdBurnTransactor is the part of the transactions client the disconnect worker uses.
type sdBurnTransactor interface {
	SendSignedUserOperation(op *zerodev.UserOperation, waitForReceipt bool) (*zerodev.UserOperationResult, error)
	GetBurnSDByOwnerResult(result *zerodev.UserOperationResult) (*transactions.BurnSDByOwnerResult, error)
}

type DisconnectWorker struct {
	settings *config.Settings
	logger   zerolog.Logger
	identity service.IdentityAPI
	dbs      *db.Store
	tr       sdBurnTransactor
	chain    SDLookup
	ws       service.SDWalletsAPI
	m        sync.RWMutex
	vendor   VendorOnboardingAPI

	river.WorkerDefaults[DisconnectArgs]
}

func NewDisconnectWorker(settings *config.Settings, logger zerolog.Logger, identity service.IdentityAPI, dbs *db.Store, tr *transactions.Client, ws service.SDWalletsAPI, vendor VendorOnboardingAPI) *DisconnectWorker {
	return &DisconnectWorker{
		settings: settings,
		logger:   logger,
		identity: identity,
		dbs:      dbs,
		tr:       tr,
		chain:    NewRegistrySDLookup(tr),
		ws:       ws,
		vendor:   vendor,
	}
}

func (w *DisconnectWorker) Timeout(*river.Job[DisconnectArgs]) time.Duration { return BurnJobTimeout }

func (w *DisconnectWorker) Work(ctx context.Context, job *river.Job[DisconnectArgs]) error {
	w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("Disconnection VIN")

	// Check if the VIN record exists
	record, err := w.GetVinRecord(ctx, job.Args.VIN)
	if err != nil {
		return err
	}

	if record.OnboardingStatus < OnboardingStatusMintSuccess {
		return fmt.Errorf("insufficient verification status")
	}

	// Check already burned SD, just return
	if record.OnboardingStatus == OnboardingStatusBurnSDSuccess {
		return nil
	}

	// Disconnect to external vendor
	record, err = w.DisconnectFromVendorAndUpdate(ctx, record, job.Args)
	if err != nil {
		return err
	}

	// If SD is valid - burn
	if record.SyntheticTokenID.Valid {
		w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("Burning SD")
		_, err = w.BurnSDAndUpdate(ctx, record, job.Args)
		if err != nil {
			return err
		}
	}

	return nil
}

// GetVinRecord reads the VIN's record from the writer: the job's saves compare
// against its status, which a replica may not have yet.
func (w *DisconnectWorker) GetVinRecord(ctx context.Context, vinToSearch string) (*dbmodels.Vin, error) {
	vin, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vinToSearch)).One(ctx, w.dbs.DBS().Writer)

	if err != nil {
		return nil, err
	}

	return vin, nil
}

func (w *DisconnectWorker) DisconnectFromVendorAndUpdate(ctx context.Context, record *dbmodels.Vin, args DisconnectArgs) (_ *dbmodels.Vin, err error) {
	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Disconnecting from vendor")

	// The record is saved only while it's still at the status the job read.
	from := record.OnboardingStatus

	// make sure we save status update, even once River has cancelled the job: the
	// vendor may have disconnected the VIN. A failed save fails the job, unless it
	// failed already.
	defer (func() {
		saveCtx, cancel := saveContext(ctx)
		defer cancel()
		if saveErr := w.update(saveCtx, record, from, boil.Whitelist(dbmodels.VinColumns.OnboardingStatus)); err == nil {
			err = saveErr
		}
	})()

	record.OnboardingStatus = OnboardingStatusDisconnectUnknown

	if w.settings.EnableVendorConnection {
		connection, err := w.vendor.Disconnect([]string{args.VIN})
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to disconnect from vendor")
			record.OnboardingStatus = OnboardingStatusDisconnectFailure
			return nil, err
		}

		record.DisconnectionStatus = null.String{String: "succeeded", Valid: true}
		record.ConnectionStatus = null.String{String: "", Valid: false}
		err = w.update(ctx, record, from, boil.Whitelist(dbmodels.VinColumns.ConnectionStatus, dbmodels.VinColumns.DisconnectionStatus))
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to update disconnection status")
			record.OnboardingStatus = OnboardingStatusDisconnectFailure
			return nil, err
		}

		w.logger.Debug().Str(logfields.VIN, args.VIN).Interface("disconnection-result", connection).Msg("Vendor disconnected")
	} else {
		w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Vendor connection is disabled, skipping")
		record.DisconnectionStatus = null.String{String: "succeeded", Valid: true}
		record.ConnectionStatus = null.String{String: "", Valid: false}
		err := w.update(ctx, record, from, boil.Whitelist(dbmodels.VinColumns.ConnectionStatus, dbmodels.VinColumns.DisconnectionStatus))
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to update disconnection status")
			record.OnboardingStatus = OnboardingStatusDisconnectFailure
			return nil, err
		}
	}

	record.OnboardingStatus = OnboardingStatusDisconnectSuccess

	return record, nil
}

func (w *DisconnectWorker) BurnSDAndUpdate(ctx context.Context, record *dbmodels.Vin, args DisconnectArgs) (_ *dbmodels.Vin, err error) {
	// The record is saved only while it's still at the status the job last saved.
	from := record.OnboardingStatus

	// make sure we save status update, even once River has cancelled the job: a
	// burn it sent must be recorded. A failed save fails the job, unless it failed
	// already.
	defer (func() {
		saveCtx, cancel := saveContext(ctx)
		defer cancel()
		if saveErr := w.update(saveCtx, record, from, boil.Whitelist(dbmodels.VinColumns.OnboardingStatus, dbmodels.VinColumns.SyntheticTokenID, dbmodels.VinColumns.WalletIndex)); err == nil {
			err = saveErr
		}
	})()

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Burning SD")

	w.m.Lock()
	opResult, err := w.tr.SendSignedUserOperation(args.UserOperation, true)
	if err != nil {
		w.m.Unlock()
		w.logger.Error().Err(err).Msg("Failed to Burn SD")
		return w.settleFailedBurn(ctx, record, args, err)
	}

	result, err := w.tr.GetBurnSDByOwnerResult(opResult)
	w.m.Unlock()
	if err != nil {
		// The burn was sent, but its result can't be read: it may have landed.
		w.logger.Error().Err(err).Msg("Failed to get burn SD result")
		return w.settleFailedBurn(ctx, record, args, err)
	}

	record.WalletIndex = null.NewInt64(0, false)
	record.SyntheticTokenID = null.NewInt64(0, false)
	record.OnboardingStatus = OnboardingStatusBurnSDSuccess

	w.logger.Debug().Str(logfields.VIN, args.VIN).Int64("syntheticDeviceTokenId", result.SyntheticDeviceNode.Int64()).Msg("SD burned")

	return record, nil
}

// settleFailedBurn settles a burn that failed, or whose result couldn't be read,
// against the chain. An SD the chain no longer has was burned, by this burn or an
// earlier one: the record is marked burned, with its SD and SD wallet index
// cleared. Left at BurnSDFailure, it would be stuck: once identity-api indexes
// the burn, the disconnect data for it no longer matches. An SD still on chain,
// or a lookup that fails, leaves the record at BurnSDFailure, with its SD, so the
// disconnect can be submitted again.
func (w *DisconnectWorker) settleFailedBurn(ctx context.Context, record *dbmodels.Vin, args DisconnectArgs, burnErr error) (*dbmodels.Vin, error) {
	record.OnboardingStatus = OnboardingStatusBurnSDFailure
	if w.chain == nil {
		return nil, burnErr
	}
	lookupCtx, cancel := saveContext(ctx)
	defer cancel()
	burned, err := SDBurned(lookupCtx, w.chain, w.ws, record)
	if err != nil {
		w.logger.Error().Err(err).Str(logfields.VIN, args.VIN).Msg("Failed to look the SD up on chain; left the burn failed.")
		return nil, burnErr
	}
	if !burned {
		return nil, burnErr
	}

	w.logger.Warn().AnErr("burnError", burnErr).Str(logfields.VIN, args.VIN).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
		Msg("Burn didn't report its result, but the SD is gone from chain; recorded it burned.")
	record.WalletIndex = null.Int64{}
	record.SyntheticTokenID = null.Int64{}
	record.OnboardingStatus = OnboardingStatusBurnSDSuccess
	return record, nil
}

// update saves the record's columns if its status in the database is still from,
// the status the job read or last saved.
func (w *DisconnectWorker) update(ctx context.Context, record *dbmodels.Vin, from int, columns boil.Columns) error {
	return updateIfStatus(ctx, w.dbs, w.logger, record, from, columns)
}

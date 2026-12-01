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
	"github.com/friendsofgo/errors"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"sync"
	"time"
)

type DeleteArgs struct {
	VIN           string                 `json:"vin" river:"unique"`
	UserOperation *zerodev.UserOperation `json:"userOperation"`
}

func (a DeleteArgs) Kind() string {
	return "delete"
}

// InsertOpts: a burn runs once, and a VIN has one delete job queued or working at
// a time. A second one, from a double submit say, is skipped as a duplicate: it
// would read the record before the first burned, and write it back.
func (a DeleteArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: liveJobStates,
		},
	}
}

// vehicleBurnTransactor is the part of the transactions client the delete worker uses.
type vehicleBurnTransactor interface {
	SendSignedUserOperation(op *zerodev.UserOperation, waitForReceipt bool) (*zerodev.UserOperationResult, error)
	GetBurnVehicleByOwnerResult(result *zerodev.UserOperationResult) (*transactions.BurnVehicleByOwnerResult, error)
}

type DeleteWorker struct {
	settings *config.Settings
	logger   zerolog.Logger
	identity service.IdentityAPI
	dbs      *db.Store
	tr       vehicleBurnTransactor
	ws       service.SDWalletsAPI
	m        sync.RWMutex
	vendor   VendorOnboardingAPI

	river.WorkerDefaults[DeleteArgs]
}

func NewDeleteWorker(settings *config.Settings, logger zerolog.Logger, identity service.IdentityAPI, dbs *db.Store, tr *transactions.Client, ws service.SDWalletsAPI, vendor VendorOnboardingAPI) *DeleteWorker {
	return &DeleteWorker{
		settings: settings,
		logger:   logger,
		identity: identity,
		dbs:      dbs,
		tr:       tr,
		ws:       ws,
		vendor:   vendor,
	}
}

func (w *DeleteWorker) Timeout(*river.Job[DeleteArgs]) time.Duration { return BurnJobTimeout }

func (w *DeleteWorker) Work(ctx context.Context, job *river.Job[DeleteArgs]) error {
	w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("Delete VIN")

	// Check if the VIN record exists
	record, err := w.GetVinRecord(ctx, job.Args.VIN)
	if err != nil {
		return err
	}

	if record.OnboardingStatus < OnboardingStatusBurnSDSuccess {
		return fmt.Errorf("insufficient disconnect status")
	}

	// Check already burned Vehicle, just return
	if record.OnboardingStatus == OnboardingStatusBurnVehicleSuccess {
		return nil
	}

	// If SD Token ID is valid - fail, can't burn
	if record.SyntheticTokenID.Valid {
		w.logger.Error().Str(logfields.VIN, job.Args.VIN).Msg("SD defined, can't burn")
		return errors.New("sd not empty")
	}

	// If Vehicle Token ID is valid - burn
	if record.VehicleTokenID.Valid {
		w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("Burning Vehicle")
		_, err = w.BurnVehicleAndUpdate(ctx, record, job.Args)
		if err != nil {
			return err
		}
	}

	return nil
}

// GetVinRecord reads the VIN's record from the writer: the job's saves compare
// against its status, which a replica may not have yet.
func (w *DeleteWorker) GetVinRecord(ctx context.Context, vinToSearch string) (*dbmodels.Vin, error) {
	vin, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vinToSearch)).One(ctx, w.dbs.DBS().Writer)

	if err != nil {
		return nil, err
	}

	return vin, nil
}

func (w *DeleteWorker) BurnVehicleAndUpdate(ctx context.Context, record *dbmodels.Vin, args DeleteArgs) (_ *dbmodels.Vin, err error) {
	// The record is saved only while it's still at the status the job read.
	from := record.OnboardingStatus

	// make sure we save status update, even once River has cancelled the job: a
	// burn it sent must be recorded. A failed save fails the job, unless it failed
	// already.
	defer (func() {
		saveCtx, cancel := saveContext(ctx)
		defer cancel()
		if saveErr := w.update(saveCtx, record, from, boil.Whitelist(dbmodels.VinColumns.OnboardingStatus, dbmodels.VinColumns.VehicleTokenID)); err == nil {
			err = saveErr
		}
	})()

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Burning Vehicle")

	w.m.Lock()
	opResult, err := w.tr.SendSignedUserOperation(args.UserOperation, true)
	if err != nil {
		w.m.Unlock()
		w.logger.Error().Err(err).Msg("Failed to Burn Vehicle")
		record.OnboardingStatus = OnboardingStatusBurnVehicleFailure
		return nil, err
	}

	result, err := w.tr.GetBurnVehicleByOwnerResult(opResult)
	w.m.Unlock()
	if err != nil {
		// The burn was sent, but its result can't be read. The record keeps its
		// vehicle, so the deletion can be submitted again.
		w.logger.Error().Err(err).Msg("Failed to get burn Vehicle result")
		record.OnboardingStatus = OnboardingStatusBurnVehicleFailure
		return nil, err
	}

	record.VehicleTokenID = null.NewInt64(0, false)
	record.OnboardingStatus = OnboardingStatusBurnVehicleSuccess

	w.logger.Debug().Str(logfields.VIN, args.VIN).Int64(logfields.VehicleTokenID, result.VehicleNode.Int64()).Msg("Vehicle burned")

	return record, nil
}

// update saves the record's columns if its status in the database is still from,
// the status the job read or last saved.
func (w *DeleteWorker) update(ctx context.Context, record *dbmodels.Vin, from int, columns boil.Columns) error {
	return updateIfStatus(ctx, w.dbs, w.logger, record, from, columns)
}

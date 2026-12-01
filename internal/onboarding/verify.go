package onboarding

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/ethereum/go-ethereum/common"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"time"
)

type VerifyArgs struct {
	VIN         string `json:"vin" river:"unique"`
	CountryCode string `json:"countryCode"`
	// Owner is the wallet that submitted the VIN for verification.
	Owner common.Address `json:"owner"`
}

func (a VerifyArgs) Kind() string {
	return "verify"
}

// VerifyMaxAttempts: a failing verification is retried twice, for a vendor or
// decoder outage, then given up. With River's default of 25 attempts it stayed
// retryable for about 18 days: a queued job, which blocked any other wallet from
// taking the VIN over, and which raced the owner's own resubmissions.
const VerifyMaxAttempts = 3

// InsertOpts: a VIN has one verify job queued or working at a time. A second
// one, from a resubmit say, is skipped as a duplicate: two would race each other's
// saves.
func (VerifyArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: VerifyMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: liveJobStates,
		},
	}
}

type VerifyWorker struct {
	settings *config.Settings
	logger   zerolog.Logger
	identity service.IdentityAPI
	os       *service.OracleService
	dd       service.DeviceDefinitionsAPI
	dbs      *db.Store
	vendor   VendorOnboardingAPI

	river.WorkerDefaults[VerifyArgs]
}

func NewVerifyWorker(settings *config.Settings, logger zerolog.Logger, identity service.IdentityAPI, dd service.DeviceDefinitionsAPI, os *service.OracleService, dbs *db.Store, vendor VendorOnboardingAPI) *VerifyWorker {
	return &VerifyWorker{
		settings: settings,
		logger:   logger,
		identity: identity,
		os:       os,
		dd:       dd,
		dbs:      dbs,
		vendor:   vendor,
	}
}

// The wait for a decoded VIN's device definition to reach identity-api: up to 12
// lookups, 5 seconds apart.
const (
	deviceDefinitionWaitAttempts = 12
	deviceDefinitionWaitInterval = 5 * time.Second
)

// VerifyJobTimeout is how long River lets a verify job run before cancelling it.
// River's default of a minute was shorter than the device definition wait alone;
// this covers the wait's minute of pauses and two more for the decoder, identity-api
// and vendor calls around it.
const VerifyJobTimeout = 3 * time.Minute

func (w *VerifyWorker) Timeout(*river.Job[VerifyArgs]) time.Duration { return VerifyJobTimeout }

func (w *VerifyWorker) Work(ctx context.Context, job *river.Job[VerifyArgs]) error {
	w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Str(logfields.CountryCode, job.Args.CountryCode).Msg("Verifying VIN")

	// Check if the VIN already exists, create the record if not
	record, err := w.GetOrCreateVinRecord(ctx, job.Args)
	if err != nil {
		return err
	}

	// The VIN's onboarding may have been taken over since this job was queued.
	if err := checkJobOwner(record, job.Args.Owner); err != nil {
		return err
	}

	w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Str(logfields.CountryCode, job.Args.CountryCode).Msgf("Onboarding status: %d", record.OnboardingStatus)
	// A record verified already, or past verification, is left alone: verifying it
	// again would move a minted record back to verified.
	if IsVerified(record.OnboardingStatus) || record.VehicleTokenID.Valid {
		w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Str(logfields.CountryCode, job.Args.CountryCode).Msg("Verification already done, skipping")
		return nil
	}

	err = w.DecodeVinAndUpdate(ctx, record, job.Args)
	if err != nil {
		return err
	}

	// Validate with external Vendor
	err = w.ValidateWithExternalVendorAndUpdate(ctx, record, job.Args)
	if err != nil {
		return err
	}

	return nil
}

func (w *VerifyWorker) GetOrCreateVinRecord(ctx context.Context, args VerifyArgs) (*dbmodels.Vin, error) {
	vin, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(args.VIN)).One(ctx, w.dbs.DBS().Reader)

	if err != nil {
		// fail only in case of an actual error, no rows are still ok
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	if vin != nil {
		return vin, nil
	}

	vin = &dbmodels.Vin{
		Vin:              args.VIN,
		OnboardingStatus: OnboardingStatusDecodingUnknown,
		OwnerAddress:     null.StringFrom(args.Owner.Hex()),
	}

	err = vin.Insert(ctx, w.dbs.DBS().Writer, boil.Infer())
	if err != nil {
		return nil, err
	}

	return vin, nil
}

func (w *VerifyWorker) DecodeVinAndUpdate(ctx context.Context, record *dbmodels.Vin, args VerifyArgs) (err error) {
	// make sure we save status update (and possible new DD); a failed save fails
	// the job, unless it failed already
	defer (func() {
		if saveErr := w.save(ctx, record, args); err == nil {
			err = saveErr
		}
	})()

	if record.OnboardingStatus < OnboardingStatusDecodingSuccess || record.DeviceDefinitionID.IsZero() || len(record.DeviceDefinitionID.String) == 0 {
		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.CountryCode, args.CountryCode).Msg("Decoding VIN")
		record.OnboardingStatus = OnboardingStatusDecodingPending
		if err := w.save(ctx, record, args); err != nil {
			return err
		}

		decoded, err := w.dd.DecodeVin(args.VIN, args.CountryCode)
		if err != nil {
			record.OnboardingStatus = OnboardingStatusDecodingFailure
			return err
		}
		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.CountryCode, args.CountryCode).Str(logfields.DefinitionID, decoded.DeviceDefinitionID).Msg("VIN decoded")

		dd, err := w.getOrWaitForDeviceDefinition(ctx, decoded.DeviceDefinitionID)
		if err != nil {
			record.OnboardingStatus = OnboardingStatusDecodingFailure
			return err
		}
		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.CountryCode, args.CountryCode).Str(logfields.DefinitionID, dd.DeviceDefinitionID).Interface("dd", dd).Msg("DD fetched from identity")

		record.DeviceDefinitionID.SetValid(dd.DeviceDefinitionID)
	} else {
		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.CountryCode, args.CountryCode).Str(logfields.DefinitionID, record.DeviceDefinitionID.String).Msg("VIN already decoded")
	}

	record.OnboardingStatus = OnboardingStatusDecodingSuccess

	return nil
}

func (w *VerifyWorker) ValidateWithExternalVendorAndUpdate(ctx context.Context, record *dbmodels.Vin, args VerifyArgs) (err error) {
	// make sure we save status update; a failed save fails the job, unless it
	// failed already
	defer (func() {
		if saveErr := w.save(ctx, record, args); err == nil {
			err = saveErr
		}
	})()

	w.logger.Debug().Str(logfields.VIN, record.Vin).Msg("Validating with external vendor")

	record.OnboardingStatus = OnboardingStatusVendorValidationUnknown

	if w.settings.EnableVendorCapabilityCheck {
		validation, err := w.vendor.Validate(args.Owner, []string{args.VIN})
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to validate VIN")
			record.OnboardingStatus = OnboardingStatusVendorValidationFailure
			return err
		}

		w.logger.Debug().Str(logfields.VIN, record.Vin).Interface("validation", validation).Msg("VIN validated")

		// The vendor refuses a VIN it can't connect, or that the owner's account doesn't have.
		if len(validation) == 0 || validation[0].Status == "notCapable" || validation[0].Status == "noDataFound" {
			w.logger.Error().Str("vin", args.VIN).Interface("validation", validation).Msg("VIN validation failed")
			record.OnboardingStatus = OnboardingStatusVendorValidationFailure
			return errors.New("vin validation failed")
		}

		w.logger.Debug().Str(logfields.VIN, record.Vin).Interface("verification", validation[0]).Msg("VIN validation successful")
		w.logger.Debug().Str(logfields.VIN, record.Vin).Msg("VIN validation successful")
	} else {
		w.logger.Debug().Str(logfields.VIN, record.Vin).Msg("Vendor capability check disabled, skipping validation")
	}

	record.OnboardingStatus = OnboardingStatusVendorValidationSuccess

	return nil
}

// getOrWaitForDeviceDefinition waits for the device definition to reach
// identity-api, until the job is cancelled at its timeout.
func (w *VerifyWorker) getOrWaitForDeviceDefinition(ctx context.Context, deviceDefinitionID string) (*models.DeviceDefinition, error) {
	w.logger.Debug().Str(logfields.DefinitionID, deviceDefinitionID).Msg("Waiting for device definition")
	for i := 0; i < deviceDefinitionWaitAttempts; i++ {
		definition, err := w.identity.FetchDeviceDefinitionByID(deviceDefinitionID)
		if err != nil || definition == nil || definition.DeviceDefinitionID == "" {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("stopped waiting for device definition %s: %w", deviceDefinitionID, ctx.Err())
			case <-time.After(deviceDefinitionWaitInterval):
			}
			w.logger.Debug().Str(logfields.DefinitionID, deviceDefinitionID).Msgf("Still waiting, retry %d", i+1)
			continue
		}
		return definition, nil
	}

	return nil, errors.New("device definition not found")
}

// save saves the columns verification sets, the status and device definition,
// with the record locked, if the record is still being verified by the job's
// owner: another wallet may have taken the onboarding over, or the record may
// have moved past verification since the job read it. Either cancels the job,
// with nothing saved.
func (w *VerifyWorker) save(ctx context.Context, record *dbmodels.Vin, args VerifyArgs) error {
	saveCtx, cancel := saveContext(ctx)
	defer cancel()

	err := withLockedRecord(saveCtx, w.dbs, w.logger, record.Vin, func(tx *sql.Tx, current *dbmodels.Vin) error {
		if err := checkJobOwner(current, args.Owner); err != nil {
			return err
		}
		if IsVerified(current.OnboardingStatus) || current.VehicleTokenID.Valid {
			return river.JobCancel(fmt.Errorf("VIN %s moved past verification while it was verified", record.Vin))
		}
		_, err := record.Update(saveCtx, tx, boil.Whitelist(dbmodels.VinColumns.OnboardingStatus, dbmodels.VinColumns.DeviceDefinitionID))
		return err
	})
	if err != nil {
		w.logger.Error().Err(err).Str(logfields.VIN, args.VIN).Msg("Failed to update VIN record")
		return fmt.Errorf("failed to update VIN record: %w", err)
	}

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("VIN record updated")

	return nil
}

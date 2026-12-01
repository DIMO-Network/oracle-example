package service

import (
	"context"
	"database/sql"
	"fmt"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/friendsofgo/errors"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"github.com/volatiletech/sqlboiler/v4/queries/qm"
)

type Vehicle struct {
	pdb    *db.Store
	logger *zerolog.Logger
}

var ErrVehicleNotFound = errors.New("vehicle not found")

// NewVehicleService creates a new instance of Vehicle.
func NewVehicleService(pdb *db.Store, logger *zerolog.Logger) *Vehicle {
	return &Vehicle{
		pdb:    pdb,
		logger: logger,
	}
}

// GetVehicleByVin retrieves a vehicle by its VIN.
func (ds *Vehicle) GetVehicleByVin(ctx context.Context, vehicleID string) (*dbmodels.Vin, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to begin transaction for vehicle %s", vehicleID)
		return nil, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("GetVehicleByVin: Failed to rollback transaction for vehicle %s", vehicleID)
			}
		} else {
			if cmErr := tx.Commit(); cmErr != nil {
				ds.logger.Error().Err(cmErr).Msgf("GetVehicleByVin: Failed to commit transaction for vehicle %s", vehicleID)
			}
		}
	}()

	vin, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vehicleID)).One(ctx, tx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrVehicleNotFound
		}
		ds.logger.Error().Err(err).Msgf("Failed to check if vehicle %s has been processed", vehicleID)
		return nil, err
	}

	return vin, nil
}

// GetVehiclesByVins retrieves vehicles by their VINs.
func (ds *Vehicle) GetVehiclesByVins(ctx context.Context, vehicleIDs []string) (dbmodels.VinSlice, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msg("GetVehiclesByVins: Failed to begin transaction for vehicles")
		return nil, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("GetVehiclesByVins: Failed to rollback transaction for vehicles")
			}
		} else {
			if cmErr := tx.Commit(); cmErr != nil {
				ds.logger.Error().Err(cmErr).Msgf("GetVehiclesByVins: Failed to commit transaction for vehicles")
			}
		}
	}()

	vins, err := dbmodels.Vins(dbmodels.VinWhere.Vin.IN(vehicleIDs)).All(ctx, tx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrVehicleNotFound
		}
		ds.logger.Error().Err(err).Msgf("GetVehiclesByVins: Failed to check if vehicles have been processed")
		return nil, err
	}

	return vins, nil
}

// GetMintableVehiclesByVins retrieves vehicles available for minting SD (or vehicle + SD) by their VINs.
func (ds *Vehicle) GetVehiclesByVinsAndOnboardingStatus(ctx context.Context, vehicleIDs []string, status int) (dbmodels.VinSlice, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msg("GetVehiclesByVinsAndOnboardingStatus: Failed to begin transaction for vehicles")
		return nil, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("GetVehiclesByVinsAndOnboardingStatus: Failed to rollback transaction for vehicles")
			}
		} else {
			if cmErr := tx.Commit(); cmErr != nil {
				ds.logger.Error().Err(cmErr).Msgf("GetVehiclesByVinsAndOnboardingStatus: Failed to commit transaction for vehicles")
			}
		}
	}()

	vins, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.IN(vehicleIDs),
		dbmodels.VinWhere.OnboardingStatus.EQ(status),
	).All(ctx, tx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrVehicleNotFound
		}
		ds.logger.Error().Err(err).Msgf("GetVehiclesByVinsAndOnboardingStatus: Failed to fetch vehicles")
		return nil, err
	}

	return vins, nil
}

func (ds *Vehicle) GetVehiclesByVinsAndOnboardingStatusRange(ctx context.Context, vehicleIDs []string, minStatus, maxStatus int, additionalStatuses []int) (dbmodels.VinSlice, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msg("GetVehiclesByVinsAndOnboardingStatusRange: Failed to begin transaction for vehicles")
		return nil, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("GetVehiclesByVinsAndOnboardingStatusRange: Failed to rollback transaction for vehicles")
			}
		} else {
			if cmErr := tx.Commit(); cmErr != nil {
				ds.logger.Error().Err(cmErr).Msgf("GetVehiclesByVinsAndOnboardingStatusRange: Failed to commit transaction for vehicles")
			}
		}
	}()

	var vins dbmodels.VinSlice

	if len(additionalStatuses) > 0 {
		vinInRange := dbmodels.VinWhere.Vin.IN(vehicleIDs)
		statusInRange := qm.Expr(dbmodels.VinWhere.OnboardingStatus.GTE(minStatus), dbmodels.VinWhere.OnboardingStatus.LTE(maxStatus))
		statusInRangeOrAdditional := qm.Expr(statusInRange, qm.Or2(dbmodels.VinWhere.OnboardingStatus.IN(additionalStatuses)))

		vins, err = dbmodels.Vins(
			vinInRange,
			statusInRangeOrAdditional,
		).All(ctx, tx)
	} else {
		vins, err = dbmodels.Vins(
			dbmodels.VinWhere.Vin.IN(vehicleIDs),
			dbmodels.VinWhere.OnboardingStatus.GTE(minStatus),
			dbmodels.VinWhere.OnboardingStatus.LTE(maxStatus),
		).All(ctx, tx)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrVehicleNotFound
		}
		ds.logger.Error().Err(err).Msgf("GetVehiclesByVinsAndOnboardingStatusRange: Failed to fetch vehicles")
		return nil, err
	}

	return vins, nil
}

// GetVehicleByExternalID retrieves a vehicle by its external ID.
func (ds *Vehicle) GetVehicleByExternalID(ctx context.Context, externalID string) (*dbmodels.Vin, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to begin transaction for external ID %s", externalID)
		return nil, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("Failed to rollback transaction for external ID %s", externalID)
			}
		}
	}()

	externalIDNull := null.StringFrom(externalID)
	vin, err := dbmodels.Vins(dbmodels.VinWhere.ExternalID.EQ(externalIDNull)).One(ctx, tx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("vehicle not found")
		}
		ds.logger.Error().Err(err).Msgf("Failed to check if vehicle with external ID %s has been processed", externalID)
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to commit transaction for external ID %s", externalID)
		return nil, err
	}

	return vin, nil
}

// InsertVinToDB inserts a new VIN record into the database.
func (ds *Vehicle) InsertVinToDB(ctx context.Context, vin *dbmodels.Vin) error {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to begin transaction for vehicle %s", vin.Vin)
		return err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("InsertVinToDB: Failed to rollback transaction for vehicle %s", vin.Vin)
			}
		}
	}()

	err = vin.Insert(ctx, tx, boil.Infer())
	if err != nil {
		return fmt.Errorf("failed to insert VIN record: %v", err)
	}

	if err := tx.Commit(); err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to commit transaction for vehicle %s", vin.Vin)
		return err
	}

	return nil
}

// AttachVehicle records a vehicle minted elsewhere for the VIN: its token ID, and
// the SD and device definition given, if the record is still as the caller read
// it (its owner and status) and has no vehicle and no SD wallet index, so nothing
// is minted or held for a mint for it. It reports whether it did.
func (ds *Vehicle) AttachVehicle(ctx context.Context, vin *dbmodels.Vin, vehicleTokenID int64, syntheticTokenID null.Int64, deviceDefinitionID null.String) (bool, error) {
	attached, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin.Vin),
		dbmodels.VinWhere.OwnerAddress.EQ(vin.OwnerAddress),
		dbmodels.VinWhere.OnboardingStatus.EQ(vin.OnboardingStatus),
		dbmodels.VinWhere.VehicleTokenID.IsNull(),
		dbmodels.VinWhere.WalletIndex.IsNull(),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.VehicleTokenID:     null.Int64From(vehicleTokenID),
		dbmodels.VinColumns.SyntheticTokenID:   syntheticTokenID,
		dbmodels.VinColumns.DeviceDefinitionID: deviceDefinitionID,
	})
	if err != nil {
		return false, fmt.Errorf("failed to attach vehicle to VIN record: %w", err)
	}
	if attached != 1 {
		return false, nil
	}

	vin.VehicleTokenID = null.Int64From(vehicleTokenID)
	vin.SyntheticTokenID = syntheticTokenID
	vin.DeviceDefinitionID = deviceDefinitionID
	return true, nil
}

// UpdateVehicleIdentity saves the SD and device definition of the record's vehicle,
// if the record is still minted as the caller read it: at MintSuccess, with its
// owner and vehicle. It reports whether it did.
func (ds *Vehicle) UpdateVehicleIdentity(ctx context.Context, vin *dbmodels.Vin) (bool, error) {
	updated, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin.Vin),
		dbmodels.VinWhere.OnboardingStatus.EQ(vin.OnboardingStatus),
		dbmodels.VinWhere.OwnerAddress.EQ(vin.OwnerAddress),
		dbmodels.VinWhere.VehicleTokenID.EQ(vin.VehicleTokenID),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.SyntheticTokenID:   vin.SyntheticTokenID,
		dbmodels.VinColumns.DeviceDefinitionID: vin.DeviceDefinitionID,
	})
	if err != nil {
		return false, fmt.Errorf("failed to update VIN record: %w", err)
	}
	return updated == 1, nil
}

// GetVinsByOnboardingStatusRange retrieves the VIN records whose onboarding status
// is in the range.
func (ds *Vehicle) GetVinsByOnboardingStatusRange(ctx context.Context, minStatus, maxStatus int) (dbmodels.VinSlice, error) {
	vins, err := dbmodels.Vins(
		dbmodels.VinWhere.OnboardingStatus.GTE(minStatus),
		dbmodels.VinWhere.OnboardingStatus.LTE(maxStatus),
	).All(ctx, ds.pdb.DBS().Writer)
	if err != nil {
		return nil, fmt.Errorf("failed to get VINs by onboarding status: %w", err)
	}
	return vins, nil
}

// UpdateVinIfStatus saves the record's onboarding status and token IDs if its status
// in the database is still the given one, and reports whether it did. Its SD wallet
// index is left alone: a mint job may be setting it.
func (ds *Vehicle) UpdateVinIfStatus(ctx context.Context, vin *dbmodels.Vin, status int) (bool, error) {
	updated, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin.Vin),
		dbmodels.VinWhere.OnboardingStatus.EQ(status),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.OnboardingStatus: vin.OnboardingStatus,
		dbmodels.VinColumns.VehicleTokenID:   vin.VehicleTokenID,
		dbmodels.VinColumns.SyntheticTokenID: vin.SyntheticTokenID,
	})
	if err != nil {
		return false, fmt.Errorf("failed to update VIN record: %w", err)
	}
	return updated == 1, nil
}

// RestartVinIfStatus moves the VIN's record to toStatus with its vehicle and SD
// token IDs and its SD wallet index cleared, so the next mint makes a new vehicle
// and SD, if its status in the database is still fromStatus. It reports whether it
// did.
func (ds *Vehicle) RestartVinIfStatus(ctx context.Context, vin string, fromStatus, toStatus int) (bool, error) {
	updated, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin),
		dbmodels.VinWhere.OnboardingStatus.EQ(fromStatus),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.OnboardingStatus: toStatus,
		dbmodels.VinColumns.VehicleTokenID:   null.Int64{},
		dbmodels.VinColumns.SyntheticTokenID: null.Int64{},
		dbmodels.VinColumns.WalletIndex:      null.Int64{},
	})
	if err != nil {
		return false, fmt.Errorf("failed to restart VIN record: %w", err)
	}
	return updated == 1, nil
}

// ClaimVin binds the VIN's onboarding to the owner and moves it to status, so the
// owner verifies it again, if the record is still as the caller read it (its
// owner, status and SD wallet index) and no vehicle is minted for it. An SD wallet
// index the record held for a failed mint is let go: the caller checked that no
// mint sent with it is going to land. It reports whether it did.
//
// It's one conditional update of the record's row, so it's atomic with a mint
// job's saves, which lock the row and check its owner: whichever lands second
// finds the record changed.
func (ds *Vehicle) ClaimVin(ctx context.Context, vin *dbmodels.Vin, owner common.Address, status int) (bool, error) {
	claimed, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin.Vin),
		dbmodels.VinWhere.OwnerAddress.EQ(vin.OwnerAddress),
		dbmodels.VinWhere.OnboardingStatus.EQ(vin.OnboardingStatus),
		dbmodels.VinWhere.VehicleTokenID.IsNull(),
		dbmodels.VinWhere.WalletIndex.EQ(vin.WalletIndex),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.OwnerAddress:     null.StringFrom(owner.Hex()),
		dbmodels.VinColumns.OnboardingStatus: status,
		dbmodels.VinColumns.WalletIndex:      null.Int64{},
	})
	if err != nil {
		return false, fmt.Errorf("failed to claim VIN record: %w", err)
	}
	if claimed != 1 {
		return false, nil
	}

	vin.OwnerAddress = null.StringFrom(owner.Hex())
	vin.OnboardingStatus = status
	vin.WalletIndex = null.Int64{}
	return true, nil
}

// SettleBurnedSD records the VIN's SD as burned: BurnSDSuccess, with its SD and SD
// wallet index cleared, if its status in the database is still fromStatus. It
// reports whether it did.
func (ds *Vehicle) SettleBurnedSD(ctx context.Context, vin string, fromStatus, burnedStatus int) (bool, error) {
	settled, err := dbmodels.Vins(
		dbmodels.VinWhere.Vin.EQ(vin),
		dbmodels.VinWhere.OnboardingStatus.EQ(fromStatus),
	).UpdateAll(ctx, ds.pdb.DBS().Writer, dbmodels.M{
		dbmodels.VinColumns.OnboardingStatus: burnedStatus,
		dbmodels.VinColumns.SyntheticTokenID: null.Int64{},
		dbmodels.VinColumns.WalletIndex:      null.Int64{},
	})
	if err != nil {
		return false, fmt.Errorf("failed to settle the burned SD of VIN %s: %w", vin, err)
	}
	return settled == 1, nil
}

// UpdateEnrollmentStatus updates the enrollment status and external ID of a VIN record.
func (ds *Vehicle) UpdateEnrollmentStatus(ctx context.Context, vin, status, externalID string, error *models.OperationError) error {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("UpdateEnrollmentStatus: Failed to rollback transaction for vehicle %s", vin)
			}
		}
	}()

	vinRecord, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vin)).One(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to fetch VIN record: %w", err)
	}

	vinRecord.ConnectionStatus = null.StringFrom(status)
	vinRecord.ExternalID = null.StringFrom(externalID)
	if status == "succeeded" {
		vinRecord.DisconnectionStatus = null.String{String: "", Valid: false}
	}

	if error != nil {
		vinRecord.OperationErrorType = null.StringFrom(error.Type)
		vinRecord.OperationErrorCode = null.StringFrom(error.Code)
		vinRecord.OperationErrorDescription = null.StringFrom(error.Description)
	} else {
		vinRecord.OperationErrorType = null.String{String: "", Valid: false}
		vinRecord.OperationErrorCode = null.String{String: "", Valid: false}
		vinRecord.OperationErrorDescription = null.String{String: "", Valid: false}
	}

	if _, err := vinRecord.Update(ctx, tx, boil.Whitelist(
		dbmodels.VinColumns.ConnectionStatus,
		dbmodels.VinColumns.DisconnectionStatus,
		dbmodels.VinColumns.ExternalID,
		dbmodels.VinColumns.OperationErrorType,
		dbmodels.VinColumns.OperationErrorCode,
		dbmodels.VinColumns.OperationErrorDescription,
	)); err != nil {
		return fmt.Errorf("failed to update VIN record: %w", err)
	}

	if err := tx.Commit(); err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to commit transaction for vehicle %s", vin)
		return err
	}

	return nil
}

// UpdateUnenrollmentStatus updates the unenrollment status of a VIN record.
func (ds *Vehicle) UpdateUnenrollmentStatus(ctx context.Context, vin, status string, error *models.OperationError) error {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				ds.logger.Error().Err(rbErr).Msgf("UpdateUnenrollmentStatus: Failed to rollback transaction for vehicle %s", vin)
			}
		}
	}()

	vinRecord, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vin)).One(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to fetch VIN record: %w", err)
	}

	vinRecord.DisconnectionStatus = null.StringFrom(status)
	if status == "succeeded" {
		vinRecord.ConnectionStatus = null.String{String: "", Valid: false}
		vinRecord.ExternalID = null.String{String: "", Valid: false}
	}

	if error != nil {
		vinRecord.OperationErrorType = null.StringFrom(error.Type)
		vinRecord.OperationErrorCode = null.StringFrom(error.Code)
		vinRecord.OperationErrorDescription = null.StringFrom(error.Description)
	} else {
		vinRecord.OperationErrorType = null.String{String: "", Valid: false}
		vinRecord.OperationErrorCode = null.String{String: "", Valid: false}
		vinRecord.OperationErrorDescription = null.String{String: "", Valid: false}
	}

	if _, err := vinRecord.Update(ctx, tx, boil.Whitelist(
		dbmodels.VinColumns.ConnectionStatus,
		dbmodels.VinColumns.DisconnectionStatus,
		dbmodels.VinColumns.ExternalID,
		dbmodels.VinColumns.OperationErrorType,
		dbmodels.VinColumns.OperationErrorCode,
		dbmodels.VinColumns.OperationErrorDescription,
	)); err != nil {
		return fmt.Errorf("failed to update VIN record: %w", err)
	}

	if err := tx.Commit(); err != nil {
		ds.logger.Error().Err(err).Msgf("Failed to commit transaction for vehicle %s", vin)
		return err
	}

	return nil
}

// GetVinsByTokenIDs retrieves VINs where VehicleTokenID is in the provided token IDs.
func (ds *Vehicle) GetVinsByTokenIDs(ctx context.Context, tokenIDsToCheck []int64) (dbmodels.VinSlice, error) {
	vins, err := dbmodels.Vins(dbmodels.VinWhere.VehicleTokenID.IN(tokenIDsToCheck)).All(ctx, ds.pdb.DBS().Reader)
	if err != nil {
		ds.logger.Error().Err(err).Msg("Failed to get VINs by token IDs")
		return nil, fmt.Errorf("failed to get VINs by token IDs: %w", err)
	}
	return vins, nil
}

// GetVehiclesFromDB retrieves all VINs from the database.
func (ds *Vehicle) GetVehiclesFromDB(ctx context.Context) (dbmodels.VinSlice, error) {
	tx, err := ds.pdb.DBS().Writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		ds.logger.Error().Err(err).Msg("Failed to begin transaction")
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil && err == nil {
				ds.logger.Error().Err(rbErr).Msg("Failed to rollback transaction")
			}
		}
	}()

	vins, err := dbmodels.Vins().All(ctx, tx)
	if err != nil {
		ds.logger.Error().Err(err).Msg("Failed to get VINs")
		return nil, fmt.Errorf("failed to get VINs: %w", err)
	}

	if err := tx.Commit(); err != nil {
		ds.logger.Error().Err(err).Msg("Failed to commit transaction")
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return vins, nil
}

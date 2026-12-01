package onboarding

import (
	"context"
	"database/sql"
	"fmt"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"github.com/volatiletech/sqlboiler/v4/queries/qm"
)

// withLockedRecord runs fn in a transaction with the VIN's record as the database
// has it, locked against other writes until fn returns. An error from fn rolls
// the transaction back.
func withLockedRecord(ctx context.Context, dbs *db.Store, logger zerolog.Logger, vin string, fn func(tx *sql.Tx, current *dbmodels.Vin) error) error {
	tx, err := dbs.DBS().Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	current, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vin), qm.For("UPDATE")).One(ctx, tx)
	if err != nil {
		err = fmt.Errorf("failed to lock VIN record: %w", err)
	} else {
		err = fn(tx, current)
	}
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			logger.Error().Err(rbErr).Str(logfields.VIN, vin).Msg("Failed to roll back transaction")
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

// saveContext is for a save that must outlive River cancelling the job at its
// timeout: what the job did is saved all the same.
func saveContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), afterSendTimeout)
}

// updateIfStatus saves the record's columns, with the record locked, if its status
// in the database is still from: the status the job read, or last saved. A job
// that read the record before another job moved it on would otherwise write what
// it read over that job's work, a burned SD say. If the record moved on, the job
// is cancelled with nothing saved.
func updateIfStatus(ctx context.Context, dbs *db.Store, logger zerolog.Logger, record *dbmodels.Vin, from int, columns boil.Columns) error {
	err := withLockedRecord(ctx, dbs, logger, record.Vin, func(tx *sql.Tx, current *dbmodels.Vin) error {
		if current.OnboardingStatus != from {
			return river.JobCancel(fmt.Errorf("VIN %s moved on to status %d since the job read it at %d", record.Vin, current.OnboardingStatus, from))
		}
		_, err := record.Update(ctx, tx, columns)
		return err
	})
	if err != nil {
		logger.Error().Err(err).Str(logfields.VIN, record.Vin).Msg("Failed to update VIN record")
		return fmt.Errorf("failed to update VIN record: %w", err)
	}

	logger.Debug().Str(logfields.VIN, record.Vin).Msg("VIN record updated")

	return nil
}

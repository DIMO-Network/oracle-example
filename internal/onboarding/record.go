package onboarding

import (
	"context"
	"database/sql"
	"fmt"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/rs/zerolog"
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

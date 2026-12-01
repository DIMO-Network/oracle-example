package controllers

import (
	"context"
	"errors"
	"fmt"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
	"github.com/volatiletech/null/v8"
)

// errNotOnboardingOwner: the caller may not move the VIN's onboarding forward.
var errNotOnboardingOwner = errors.New("this wallet is not onboarding the VIN; verify it to continue")

// requireOnboardingOwner checks the wallet may move each record's onboarding
// forward. Until a vehicle is minted for a VIN, that's the wallet that verified it;
// once one is, it's the vehicle's owner, as identity-api reports it. An
// errNotOnboardingOwner error names the first VIN the wallet may not.
func (v *VehicleController) requireOnboardingOwner(records []*dbmodels.Vin, wallet common.Address) error {
	var owned map[int64]bool
	for _, record := range records {
		if !record.VehicleTokenID.Valid {
			if !onboarding.IsBoundTo(record, wallet) {
				return fmt.Errorf("%w: %s", errNotOnboardingOwner, record.Vin)
			}
			continue
		}

		if owned == nil {
			vehicles, err := v.identity.FetchVehiclesByWalletAddress(wallet.String())
			if err != nil {
				return fmt.Errorf("failed to fetch the wallet's vehicles: %w", err)
			}
			owned = make(map[int64]bool, len(vehicles))
			for _, vehicle := range vehicles {
				owned[vehicle.TokenID] = true
			}
		}
		if !owned[record.VehicleTokenID.Int64] {
			return fmt.Errorf("%w: %s", errNotOnboardingOwner, record.Vin)
		}
	}
	return nil
}

// onboardingOwnerError answers a requireOnboardingOwner error: 403 for a VIN the
// caller may not onboard, 500 if that couldn't be checked.
func onboardingOwnerError(c *fiber.Ctx, err error) error {
	if errors.Is(err, errNotOnboardingOwner) {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": err.Error(),
		})
	}
	return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
		"error": "Failed to check who is onboarding the VINs",
	})
}

// canTakeOver reports whether another wallet may take the record's onboarding
// over, and verify the VIN for itself: nothing is minted for the VIN, no verify or
// mint job for it is queued or working, and no SD wallet index is held for a mint
// that may yet land. A failed mint's index is let go once the VIN's last mint job
// is past its cool-down and the chain has nothing minted with the index.
func (v *VehicleController) canTakeOver(ctx context.Context, record *dbmodels.Vin) (bool, error) {
	// Without a River client it can't rule out a job working on the record.
	if record.VehicleTokenID.Valid || v.riverClient == nil {
		return false, nil
	}
	live, err := onboarding.HasLiveJob(ctx, v.riverClient, record.Vin)
	if err != nil || live {
		return false, err
	}
	if !record.WalletIndex.Valid {
		return true, nil
	}
	// Without a chain connection it can't tell whether the index's mint landed.
	if v.mintRecovery == nil {
		return false, nil
	}
	return v.mintRecovery.ReleasableWalletIndex(ctx, v.riverClient, record)
}

// settleBurnedSD records the SD of a record a disconnect left short of burned as
// burned, if the chain no longer has it, and reports whether it did. A disconnect
// whose burn landed without its result read, or whose final save failed, leaves
// its record at BurnSDFailure or DisconnectSuccess with an SD the chain no longer
// has, and once identity-api indexes the burn, the record's disconnect data no
// longer matches: nothing moved it on. A record at DisconnectSuccess is settled
// only while no disconnect job is working on it.
func (v *VehicleController) settleBurnedSD(ctx context.Context, record *dbmodels.Vin) (bool, error) {
	status := record.OnboardingStatus
	if !record.SyntheticTokenID.Valid || v.sds == nil ||
		(status != onboarding.OnboardingStatusBurnSDFailure && status != onboarding.OnboardingStatusDisconnectSuccess) {
		return false, nil
	}
	if status == onboarding.OnboardingStatusDisconnectSuccess {
		if v.riverClient == nil {
			return false, nil
		}
		live, err := onboarding.HasLiveDisconnectJob(ctx, v.riverClient, record.Vin)
		if err != nil || live {
			return false, err
		}
	}

	burned, err := onboarding.SDBurned(ctx, v.sds, v.ws, record)
	if err != nil || !burned {
		return false, err
	}
	settled, err := v.vs.SettleBurnedSD(ctx, record.Vin, status, onboarding.OnboardingStatusBurnSDSuccess)
	if err != nil || !settled {
		return false, err
	}

	v.logger.Warn().Str(logfields.VIN, record.Vin).Int("onboardingStatus", status).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
		Msg("SD of the VIN's disconnect is gone from chain. Recorded it burned.")
	record.OnboardingStatus = onboarding.OnboardingStatusBurnSDSuccess
	record.SyntheticTokenID = null.Int64{}
	record.WalletIndex = null.Int64{}
	return true, nil
}

// interruptedDisconnect reports whether the record's disconnect was interrupted
// and may be submitted again, like a failed one: its job disconnected the vendor
// (DisconnectSuccess) and died before it burned the SD, which is still on chain,
// and no disconnect job is working on it. Every step of a disconnect is safe to
// repeat. An SD gone from chain is settled by settleBurnedSD instead.
func (v *VehicleController) interruptedDisconnect(ctx context.Context, record *dbmodels.Vin) (bool, error) {
	if record.OnboardingStatus != onboarding.OnboardingStatusDisconnectSuccess || !record.SyntheticTokenID.Valid ||
		v.riverClient == nil || v.sds == nil {
		return false, nil
	}
	live, err := onboarding.HasLiveDisconnectJob(ctx, v.riverClient, record.Vin)
	if err != nil || live {
		return false, err
	}
	burned, err := onboarding.SDBurned(ctx, v.sds, v.ws, record)
	if err != nil {
		return false, err
	}
	return !burned, nil
}

// vehicleBurned reports whether the record's minted vehicle was burned since its
// mint, by its owner deleting it outside this oracle say. The record would block
// the VIN for good, so the VIN's onboarding is restarted, to be minted again with
// a new vehicle and SD. identity-api not having the vehicle is only a hint: an
// indexer behind the chain doesn't have a fresh mint either, and restarting that
// mint would mint the VIN a second vehicle. So a record with a recent mint job is
// left alone, and the burn is confirmed on chain. A lookup that can't answer
// leaves the record alone too.
func (v *VehicleController) vehicleBurned(ctx context.Context, record *dbmodels.Vin) bool {
	if !record.VehicleTokenID.Valid || !onboarding.IsSettled(record.OnboardingStatus) {
		return false
	}
	if _, err := v.identity.FetchVehicleByTokenID(record.VehicleTokenID.Int64); !errors.Is(err, service.ErrIdentityVehicleNotFound) {
		return false
	}

	logger := v.logger.With().Str(logfields.VIN, record.Vin).Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Logger()
	if v.riverClient == nil {
		logger.Warn().Msg("identity-api doesn't have the minted vehicle of the VIN's onboarding, but without River a recent mint can't be ruled out. Left the onboarding as it is.")
		return false
	}
	recent, err := onboarding.HasRecentMintJob(ctx, v.riverClient, record.Vin)
	if err != nil {
		logger.Warn().Err(err).Msg("identity-api doesn't have the minted vehicle of the VIN's onboarding, but couldn't rule out a recent mint. Left the onboarding as it is.")
		return false
	}
	if recent {
		return false
	}

	if v.vehicles == nil {
		logger.Warn().Msg("identity-api doesn't have the minted vehicle of the VIN's onboarding, but without a chain connection its burn can't be confirmed. Left the onboarding as it is.")
		return false
	}
	exists, err := v.vehicles.VehicleExists(ctx, record.VehicleTokenID.Int64)
	if err != nil {
		logger.Warn().Err(err).Msg("identity-api doesn't have the minted vehicle of the VIN's onboarding, but couldn't confirm its burn on chain. Left the onboarding as it is.")
		return false
	}
	if exists {
		logger.Warn().Msg("identity-api doesn't have the minted vehicle of the VIN's onboarding, but it's on chain. Left the onboarding as it is.")
		return false
	}
	return true
}

// restartedRecord is the record of a VIN whose vehicle was burned, as restarting
// its onboarding leaves it: verified, with no vehicle, SD or SD wallet index, so
// the next mint makes a new vehicle and SD.
func restartedRecord(record *dbmodels.Vin) *dbmodels.Vin {
	restarted := *record
	restarted.OnboardingStatus = onboarding.OnboardingStatusVendorValidationSuccess
	restarted.VehicleTokenID = null.Int64{}
	restarted.SyntheticTokenID = null.Int64{}
	restarted.WalletIndex = null.Int64{}
	return &restarted
}

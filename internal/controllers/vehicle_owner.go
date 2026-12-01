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
// over, and verify the VIN for itself: nothing is minted for the VIN, no SD wallet
// index is held for a mint that may yet land, and no verify or mint job for it is
// queued or working.
func (v *VehicleController) canTakeOver(ctx context.Context, record *dbmodels.Vin) (bool, error) {
	// Without a River client it can't rule out a job working on the record.
	if record.VehicleTokenID.Valid || record.WalletIndex.Valid || v.riverClient == nil {
		return false, nil
	}
	live, err := onboarding.HasLiveJob(ctx, v.riverClient, record.Vin)
	if err != nil {
		return false, err
	}
	return !live, nil
}

// restartBurnedVehicle restarts the onboarding of a VIN whose minted vehicle
// identity-api says doesn't exist, so the VIN can be onboarded again with a new
// vehicle and SD. That vehicle was burned after the mint, for example by its owner
// deleting it, and the record would otherwise block the VIN for good. A mint from
// moments ago may just not be indexed yet, so a record with a recent mint job is
// left alone, as is one a job is working on or that changed since it was read. It
// reports whether it restarted the record, and updates it.
func (v *VehicleController) restartBurnedVehicle(ctx context.Context, record *dbmodels.Vin) (bool, error) {
	if !record.VehicleTokenID.Valid || !onboarding.IsSettled(record.OnboardingStatus) {
		return false, nil
	}
	if _, err := v.identity.FetchVehicleByTokenID(record.VehicleTokenID.Int64); !errors.Is(err, service.ErrIdentityVehicleNotFound) {
		return false, nil
	}

	// Restarting a mint that is merely not indexed yet would mint the VIN a second
	// vehicle, so a lookup that can't answer leaves the record alone too.
	logger := v.logger.With().Str(logfields.VIN, record.Vin).Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Logger()
	if v.riverClient == nil {
		logger.Warn().Msg("Minted vehicle of the VIN's onboarding no longer exists, but without River a recent mint can't be ruled out. Left the onboarding as it is.")
		return false, nil
	}
	recent, err := onboarding.HasRecentMintJob(ctx, v.riverClient, record.Vin)
	if err != nil {
		logger.Warn().Err(err).Msg("Minted vehicle of the VIN's onboarding no longer exists, but couldn't rule out a recent mint. Left the onboarding as it is.")
		return false, nil
	}
	if recent {
		return false, nil
	}

	restarted, err := v.vs.RestartVinIfStatus(ctx, record.Vin, record.OnboardingStatus, onboarding.OnboardingStatusVendorValidationSuccess)
	if err != nil {
		return false, fmt.Errorf("failed to restart the onboarding of VIN %s: %w", record.Vin, err)
	}
	if !restarted {
		return false, nil
	}

	logger.Warn().Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
		Msg("Minted vehicle of the VIN's onboarding no longer exists. Restarted the onboarding so the VIN can be minted again.")

	record.OnboardingStatus = onboarding.OnboardingStatusVendorValidationSuccess
	record.VehicleTokenID = null.Int64{}
	record.SyntheticTokenID = null.Int64{}
	record.WalletIndex = null.Int64{}
	return true, nil
}

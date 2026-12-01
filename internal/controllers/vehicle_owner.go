package controllers

import (
	"context"
	"errors"
	"fmt"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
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
	if record.VehicleTokenID.Valid || record.WalletIndex.Valid {
		return false, nil
	}
	live, err := onboarding.HasLiveJob(ctx, v.riverClient, record.Vin)
	if err != nil {
		return false, err
	}
	return !live, nil
}

package controllers

import (
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/mocks"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/DIMO-Network/oracle-example/internal/test"
	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
)

// mintedRecord is a VIN onboarded by wallet A: its vehicle and SD minted, with an
// SD wallet index.
func mintedRecord(vin string, vehicle int64) *dbmodels.Vin {
	return &dbmodels.Vin{
		Vin:                vin,
		OnboardingStatus:   onboarding.OnboardingStatusMintSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
		VehicleTokenID:     null.Int64From(vehicle),
		SyntheticTokenID:   null.Int64From(vehicle + 1000),
		WalletIndex:        null.Int64From(vehicle),
		ConnectionStatus:   null.StringFrom("succeeded"),
	}
}

func (s *VehicleControllerTestSuite) requireNotRestarted(vin string, vehicle int64) {
	record := s.loadVin(vin)
	s.Equal(onboarding.OnboardingStatusMintSuccess, record.OnboardingStatus)
	s.Equal(null.Int64From(vehicle), record.VehicleTokenID)
	s.True(record.WalletIndex.Valid)
}

// TestVerifyRestartsAVINWhoseVehicleWasBurned: a VIN onboarded to MintSuccess
// whose vehicle was burned afterwards, by its owner deleting it say, blocked the
// VIN for good: verify reported it done and mint refused it. Verify now restarts
// it, so it's minted again with a new vehicle and SD, unless its vehicle may just
// not be indexed by identity-api yet.
func (s *VehicleControllerTestSuite) TestVerifyRestartsAVINWhoseVehicleWasBurned() {
	// identity-api has only vehicle 300; every other one was burned.
	appA := s.ownerTestApp(walletA, models.Vehicle{TokenID: 300, Owner: walletA.String()})
	appB := s.ownerTestApp(walletB, models.Vehicle{TokenID: 300, Owner: walletA.String()})

	s.Run("its owner can mint it again", func() {
		s.insertVin(mintedRecord("ABCDEFG1234567801", 301))

		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567801"))
		s.Require().Equal(fiber.StatusOK, status, body)

		record := s.loadVin("ABCDEFG1234567801")
		s.Equal(onboarding.OnboardingStatusVendorValidationSuccess, record.OnboardingStatus)
		s.False(record.VehicleTokenID.Valid)
		s.False(record.SyntheticTokenID.Valid)
		s.False(record.WalletIndex.Valid, "the next mint gets a new SD")
		s.Equal(walletA.Hex(), record.OwnerAddress.String)
	})

	s.Run("another wallet takes it over and verifies it", func() {
		s.insertVin(mintedRecord("ABCDEFG1234567802", 302))

		status, body := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567802"))
		s.Require().Equal(fiber.StatusOK, status, body)

		record := s.loadVin("ABCDEFG1234567802")
		s.Equal(onboarding.OnboardingStatusSubmitUnknown, record.OnboardingStatus)
		s.False(record.VehicleTokenID.Valid)
		s.Equal(walletB.Hex(), record.OwnerAddress.String)
	})

	s.Run("a vehicle identity-api has is left alone", func() {
		s.insertVin(mintedRecord("ABCDEFG1234567803", 300))

		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567803"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.requireNotRestarted("ABCDEFG1234567803", 300)
	})

	s.Run("a vehicle minted moments ago may not be indexed yet, so it's left alone", func() {
		s.insertVin(mintedRecord("ABCDEFG1234567804", 304))
		_, err := s.river.Insert(s.ctx, onboarding.OnboardingArgs{VIN: "ABCDEFG1234567804", Owner: walletA}, nil)
		s.Require().NoError(err)

		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567804"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.requireNotRestarted("ABCDEFG1234567804", 304)
	})

	s.Run("without River a recent mint can't be ruled out, so it's left alone", func() {
		s.insertVin(mintedRecord("ABCDEFG1234567805", 305))
		logger := zerolog.Nop()
		identity := mocks.NewIdentityAPIMock(nil, nil)
		c := NewVehiclesController(&config.Settings{}, &logger, identity, s.vs, nil, nil, nil)
		app := fiber.New(fiber.Config{EnableSplittingOnParsers: true})
		app.Post("/vehicle/verify", test.AuthInjectorTestHandler("testUserID", &walletA), c.SubmitVerificationForVins)

		status, body := s.do(app, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567805"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.requireNotRestarted("ABCDEFG1234567805", 305)
	})
}

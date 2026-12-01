package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/mocks"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/oracle-example/internal/test"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

const (
	ownerTestVIN      = "ABCDEFG1234567890"
	ownerTestVehicle  = 100
	ownerTestSD       = 200
	ownerTestDeviceDD = "ford_bronco_2025"
)

// ownerTestApp serves the onboarding routes as the wallet, against identity-api
// vehicles, which are on chain too.
func (s *VehicleControllerTestSuite) ownerTestApp(wallet common.Address, vehicles ...models.Vehicle) *fiber.App {
	return s.appFor(wallet, s.ownerTestController(vehicles...))
}

// ownerTestController onboards against identity-api vehicles, which are on chain
// too.
func (s *VehicleControllerTestSuite) ownerTestController(vehicles ...models.Vehicle) *VehicleController {
	logger := zerolog.Nop()
	identity := mocks.NewIdentityAPIMock(vehicles, []models.DeviceDefinition{{DeviceDefinitionID: ownerTestDeviceDD}})
	c := NewVehiclesController(&config.Settings{}, &logger, identity, s.vs, s.river, nil, nil)
	chain, sds := chainVehicles{}, chainSDs{}
	for _, vehicle := range vehicles {
		chain[vehicle.TokenID] = true
		if vehicle.SyntheticDevice.TokenID != 0 {
			sds[vehicle.SyntheticDevice.TokenID] = true
		}
	}
	c.vehicles = chain
	c.sds = sds
	return c
}

// appFor serves the controller's onboarding routes as the wallet.
func (s *VehicleControllerTestSuite) appFor(wallet common.Address, c *VehicleController) *fiber.App {
	app := fiber.New(fiber.Config{EnableSplittingOnParsers: true})
	auth := test.AuthInjectorTestHandler("testUserID", &wallet)
	app.Post("/vehicle/verify", auth, c.SubmitVerificationForVins)
	app.Get("/vehicle/mint", auth, c.GetMintDataForVins)
	app.Post("/vehicle/mint", auth, c.SubmitMintDataForVins)
	app.Get("/vehicle/disconnect", auth, c.GetDisconnectDataForVins)
	app.Post("/vehicle/disconnect", auth, c.SubmitDisconnectDataForVins)
	app.Post("/vehicle/delete", auth, c.SubmitDeleteDataForVins)
	app.Post("/vehicle/register", auth, c.RegisterVehicle)
	return app
}

// ownedVehicle is the identity-api vehicle, owned by the wallet.
func ownedVehicle(tokenID int64, wallet common.Address, sd int64) models.Vehicle {
	return models.Vehicle{TokenID: tokenID, Owner: wallet.String(), SyntheticDevice: models.SyntheticDevice{TokenID: sd}}
}

func (s *VehicleControllerTestSuite) do(app *fiber.App, method, url, body string) (int, string) {
	response, err := app.Test(test.BuildRequest(method, url, body))
	s.Require().NoError(err)
	defer response.Body.Close() //nolint:errcheck
	read, err := io.ReadAll(response.Body)
	s.Require().NoError(err)
	return response.StatusCode, string(read)
}

func (s *VehicleControllerTestSuite) insertVin(record *dbmodels.Vin) {
	s.Require().NoError(record.Insert(s.ctx, s.pdb.DBS().Writer, boil.Infer()))
}

func (s *VehicleControllerTestSuite) loadVin(vin string) *dbmodels.Vin {
	record, err := dbmodels.FindVin(s.ctx, s.pdb.DBS().Reader, vin)
	s.Require().NoError(err)
	return record
}

// queuedJobs returns the jobs of the kind in the order they were inserted.
func (s *VehicleControllerTestSuite) queuedJobs(kind string) []*rivertype.JobRow {
	list, err := s.river.JobList(s.ctx, river.NewJobListParams().Kinds(kind).First(100))
	s.Require().NoError(err)
	return list.Jobs
}

func verifyBody(vin string) string {
	return verifyBodyFor(vin)
}

func verifyBodyFor(vins ...string) string {
	params := SubmitVinVerificationParams{}
	for _, vin := range vins {
		params.Vins = append(params.Vins, VinWithCountryCode{Vin: vin, CountryCode: "USA"})
	}
	body, _ := json.Marshal(params)
	return string(body)
}

func mintBody(vin string) string {
	body, _ := json.Marshal(MintDataForVins{VinMintingData: []VinTransactionData{{Vin: vin, Signature: []byte{1}}}})
	return string(body)
}

func userOperationBody(field, vin string) string {
	return fmt.Sprintf(`{%q: [{"vin": %q, "userOperation": {}, "signature": "0x01"}]}`, field, vin)
}

// TestSubmitVerificationBindsTheOnboarding: verifying a VIN binds its onboarding to
// the caller. Another wallet can't verify it while that onboarding is in flight or
// minted, and takes it over, verifying it for itself, once it's idle.
func (s *VehicleControllerTestSuite) TestSubmitVerificationBindsTheOnboarding() {
	appA, appB := s.ownerTestApp(walletA), s.ownerTestApp(walletB)

	s.Run("first wallet to verify a VIN owns its onboarding", func() {
		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Equal(walletA.Hex(), s.loadVin(ownerTestVIN).OwnerAddress.String)

		jobs := s.queuedJobs(onboarding.VerifyArgs{}.Kind())
		s.Require().Len(jobs, 1)
		var args onboarding.VerifyArgs
		s.Require().NoError(json.Unmarshal(jobs[0].EncodedArgs, &args))
		s.Equal(walletA, args.Owner)
	})

	s.Run("another wallet can't verify it while its verification is queued", func() {
		status, _ := s.do(appB, "POST", "/vehicle/verify", verifyBody(ownerTestVIN))
		s.Equal(fiber.StatusForbidden, status)
		s.Equal(walletA.Hex(), s.loadVin(ownerTestVIN).OwnerAddress.String)
		s.Len(s.queuedJobs(onboarding.VerifyArgs{}.Kind()), 1)
	})

	s.Run("another wallet takes an idle onboarding over and verifies it again", func() {
		jobs := s.queuedJobs(onboarding.VerifyArgs{}.Kind())
		_, err := s.river.JobCancel(s.ctx, jobs[0].ID)
		s.Require().NoError(err)
		record := s.loadVin(ownerTestVIN)
		record.OnboardingStatus = onboarding.OnboardingStatusVendorValidationSuccess
		_, err = record.Update(s.ctx, s.pdb.DBS().Writer, boil.Infer())
		s.Require().NoError(err)

		status, body := s.do(appB, "POST", "/vehicle/verify", verifyBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		record = s.loadVin(ownerTestVIN)
		s.Equal(walletB.Hex(), record.OwnerAddress.String)
		s.Equal(onboarding.OnboardingStatusSubmitUnknown, record.OnboardingStatus, "verification starts over for the new owner")

		jobs = s.queuedJobs(onboarding.VerifyArgs{}.Kind())
		s.Require().Len(jobs, 2)
		var args onboarding.VerifyArgs
		s.Require().NoError(json.Unmarshal(jobs[1].EncodedArgs, &args))
		s.Equal(walletB, args.Owner)
	})

	s.Run("an onboarding holding an SD wallet index can't be taken over", func() {
		s.insertVin(&dbmodels.Vin{
			Vin:              "ABCDEFG1234567891",
			OnboardingStatus: onboarding.OnboardingStatusMintFailure,
			OwnerAddress:     null.StringFrom(walletA.Hex()),
			WalletIndex:      null.Int64From(7),
		})
		status, _ := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567891"))
		s.Equal(fiber.StatusForbidden, status)
		s.Equal(walletA.Hex(), s.loadVin("ABCDEFG1234567891").OwnerAddress.String)
	})

	s.Run("an onboarding from before owners is taken over by the next wallet to verify it", func() {
		s.insertVin(&dbmodels.Vin{Vin: "ABCDEFG1234567892", OnboardingStatus: onboarding.OnboardingStatusVendorValidationSuccess})
		status, body := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567892"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Equal(walletB.Hex(), s.loadVin("ABCDEFG1234567892").OwnerAddress.String)
	})

	s.Run("a VIN with a minted vehicle is verified only by the vehicle's owner", func() {
		s.insertVin(&dbmodels.Vin{
			Vin:              "ABCDEFG1234567893",
			OnboardingStatus: onboarding.OnboardingStatusSubmitUnknown,
			VehicleTokenID:   null.Int64From(ownerTestVehicle),
		})
		appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletA, 0))
		appB := s.ownerTestApp(walletB, ownedVehicle(ownerTestVehicle, walletA, 0))

		status, _ := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567893"))
		s.Equal(fiber.StatusForbidden, status)
		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567893"))
		s.Equal(fiber.StatusOK, status, body)
	})
}

// TestMintIsBoundToTheOnboardingOwner: only the wallet onboarding a VIN gets its
// mint data and submits its mint, and submitting never creates a record.
func (s *VehicleControllerTestSuite) TestMintIsBoundToTheOnboardingOwner() {
	appA, appB := s.ownerTestApp(walletA), s.ownerTestApp(walletB)
	mintKind := onboarding.OnboardingArgs{}.Kind()

	s.Run("submitting a VIN that was never verified creates nothing", func() {
		status, _ := s.do(appA, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
		s.Equal(fiber.StatusBadRequest, status)
		exists, err := dbmodels.VinExists(s.ctx, s.pdb.DBS().Reader, ownerTestVIN)
		s.Require().NoError(err)
		s.False(exists)
		s.Empty(s.queuedJobs(mintKind))
	})

	s.insertVin(&dbmodels.Vin{
		Vin:                ownerTestVIN,
		OnboardingStatus:   onboarding.OnboardingStatusVendorValidationSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
	})

	s.Run("another wallet gets no mint data", func() {
		status, _ := s.do(appB, "GET", "/vehicle/mint?vins="+ownerTestVIN, "")
		s.Equal(fiber.StatusForbidden, status)
	})

	s.Run("another wallet can't submit the mint", func() {
		status, _ := s.do(appB, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
		s.Equal(fiber.StatusForbidden, status)
		s.Empty(s.queuedJobs(mintKind))
	})

	s.Run("the owner submits the mint, and the record is left to the job", func() {
		status, body := s.do(appA, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)

		jobs := s.queuedJobs(mintKind)
		s.Require().Len(jobs, 1)
		var args onboarding.OnboardingArgs
		s.Require().NoError(json.Unmarshal(jobs[0].EncodedArgs, &args))
		s.Equal(walletA, args.Owner)
		s.Equal(1, jobs[0].MaxAttempts)
		s.Equal(onboarding.OnboardingStatusVendorValidationSuccess, s.loadVin(ownerTestVIN).OnboardingStatus)
	})

	s.Run("an SD for a minted vehicle is submitted by the vehicle's owner, not the wallet that verified it", func() {
		s.insertVin(&dbmodels.Vin{
			Vin:              "ABCDEFG1234567891",
			OnboardingStatus: onboarding.OnboardingStatusBurnSDSuccess,
			OwnerAddress:     null.StringFrom(walletA.Hex()),
			VehicleTokenID:   null.Int64From(ownerTestVehicle),
		})
		// The vehicle went to wallet B since A onboarded it.
		appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletB, 0))
		appB := s.ownerTestApp(walletB, ownedVehicle(ownerTestVehicle, walletB, 0))

		status, _ := s.do(appA, "POST", "/vehicle/mint", mintBody("ABCDEFG1234567891"))
		s.Equal(fiber.StatusForbidden, status)
		status, body := s.do(appB, "POST", "/vehicle/mint", mintBody("ABCDEFG1234567891"))
		s.Equal(fiber.StatusOK, status, body)
	})
}

// TestMintJobsAreUniquePerVIN: submitting a VIN's mint twice, from a double click
// say, queued two mint jobs. The second could save the record it had read over the
// first one's mint. A VIN has one mint job queued or working now, and the second
// submit reports the VIN as queued.
func (s *VehicleControllerTestSuite) TestMintJobsAreUniquePerVIN() {
	s.insertVin(&dbmodels.Vin{
		Vin:                ownerTestVIN,
		OnboardingStatus:   onboarding.OnboardingStatusVendorValidationSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
	})
	appA := s.ownerTestApp(walletA)

	for range 2 {
		status, body := s.do(appA, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Contains(body, `"status":"Pending"`)
	}
	s.Len(s.queuedJobs(onboarding.OnboardingArgs{}.Kind()), 1)

	s.Run("once the job is done, the VIN can be minted again", func() {
		jobs := s.queuedJobs(onboarding.OnboardingArgs{}.Kind())
		_, err := s.river.JobCancel(s.ctx, jobs[0].ID)
		s.Require().NoError(err)

		status, body := s.do(appA, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Len(s.queuedJobs(onboarding.OnboardingArgs{}.Kind()), 2)
	})
}

func registerBody(vin string, tokenID int64) string {
	return fmt.Sprintf(`{"vin": %q, "token_id": %d}`, vin, tokenID)
}

// TestRegisterVehicleIsBoundToTheOnboardingOwner: registering a vehicle for a VIN
// checked only that the caller owned the vehicle. Any wallet could register its
// own vehicle for a VIN it never verified, which then locked the VIN's real owner
// out with 403s, or write its vehicle's SD and definition on another wallet's
// verified onboarding. A vehicle is registered now only for a VIN the caller
// verified, which ran the vendor's Validate for it, and that nothing is minting.
func (s *VehicleControllerTestSuite) TestRegisterVehicleIsBoundToTheOnboardingOwner() {
	// Wallet A owns vehicles 100 to 103, each with an SD and its own definition.
	var vehicles []models.Vehicle
	for tokenID := int64(100); tokenID <= 103; tokenID++ {
		vehicle := ownedVehicle(tokenID, walletA, tokenID+100)
		vehicle.Definition = models.Definition{ID: "tesla_model_3_2024"}
		vehicles = append(vehicles, vehicle)
	}
	appA := s.ownerTestApp(walletA, vehicles...)
	verified := func(vin string, owner common.Address) *dbmodels.Vin {
		return &dbmodels.Vin{
			Vin:                vin,
			OnboardingStatus:   onboarding.OnboardingStatusVendorValidationSuccess,
			OwnerAddress:       null.StringFrom(owner.Hex()),
			DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
		}
	}
	requireUnchanged := func(vin string) {
		record := s.loadVin(vin)
		s.False(record.VehicleTokenID.Valid)
		s.False(record.SyntheticTokenID.Valid)
		s.Equal(ownerTestDeviceDD, record.DeviceDefinitionID.String)
	}

	s.Run("a VIN nobody verified isn't registered", func() {
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567801", 100))
		s.Equal(fiber.StatusBadRequest, status)
		exists, err := dbmodels.VinExists(s.ctx, s.pdb.DBS().Reader, "ABCDEFG1234567801")
		s.Require().NoError(err)
		s.False(exists, "the VIN's real owner can still verify it")
	})

	s.Run("another wallet's verified onboarding is left alone", func() {
		s.insertVin(verified("ABCDEFG1234567802", walletB))
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567802", 100))
		s.Equal(fiber.StatusForbidden, status)
		requireUnchanged("ABCDEFG1234567802")
	})

	s.Run("an onboarding from before owners is left alone", func() {
		record := verified("ABCDEFG1234567803", walletA)
		record.OwnerAddress = null.String{}
		s.insertVin(record)
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567803", 100))
		s.Equal(fiber.StatusForbidden, status)
		requireUnchanged("ABCDEFG1234567803")
	})

	s.Run("a VIN still being verified isn't registered", func() {
		record := verified("ABCDEFG1234567804", walletA)
		record.OnboardingStatus = onboarding.OnboardingStatusDecodingPending
		s.insertVin(record)
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567804", 100))
		s.Equal(fiber.StatusBadRequest, status)
		requireUnchanged("ABCDEFG1234567804")
	})

	s.Run("a VIN being minted isn't registered", func() {
		s.insertVin(verified("ABCDEFG1234567805", walletA))
		_, err := s.river.Insert(s.ctx, onboarding.OnboardingArgs{VIN: "ABCDEFG1234567805", Owner: walletA}, nil)
		s.Require().NoError(err)
		failed := verified("ABCDEFG1234567806", walletA)
		failed.OnboardingStatus = onboarding.OnboardingStatusMintFailure
		failed.WalletIndex = null.Int64From(7)
		s.insertVin(failed)

		for _, vin := range []string{"ABCDEFG1234567805", "ABCDEFG1234567806"} {
			status, _ := s.do(appA, "POST", "/vehicle/register", registerBody(vin, 100))
			s.Equal(fiber.StatusConflict, status, vin)
			requireUnchanged(vin)
		}
	})

	s.Run("the caller's own verified VIN gets its vehicle", func() {
		s.insertVin(verified("ABCDEFG1234567807", walletA))
		status, body := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567807", 100))
		s.Require().Equal(fiber.StatusOK, status, body)

		record := s.loadVin("ABCDEFG1234567807")
		s.Equal(null.Int64From(100), record.VehicleTokenID)
		s.Equal(null.Int64From(200), record.SyntheticTokenID)
		s.Equal("tesla_model_3_2024", record.DeviceDefinitionID.String)
		s.Equal(onboarding.OnboardingStatusVendorValidationSuccess, record.OnboardingStatus)
		s.Equal(walletA.Hex(), record.OwnerAddress.String)
	})

	s.Run("a vehicle registered for another VIN isn't registered again", func() {
		s.insertVin(verified("ABCDEFG1234567808", walletA))
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567808", 100))
		s.Equal(fiber.StatusConflict, status)
		requireUnchanged("ABCDEFG1234567808")
	})

	s.Run("a VIN minted with another vehicle isn't changed", func() {
		record := verified("ABCDEFG1234567809", walletA)
		record.OnboardingStatus = onboarding.OnboardingStatusMintSuccess
		record.VehicleTokenID = null.Int64From(101)
		s.insertVin(record)
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567809", 102))
		s.Equal(fiber.StatusConflict, status)
		s.Equal(null.Int64From(101), s.loadVin("ABCDEFG1234567809").VehicleTokenID)
	})

	s.Run("a minted vehicle's owner refreshes its SD and definition", func() {
		// Wallet B verified the VIN; its vehicle went to wallet A since.
		record := verified("ABCDEFG1234567810", walletB)
		record.OnboardingStatus = onboarding.OnboardingStatusMintSuccess
		record.VehicleTokenID = null.Int64From(102)
		s.insertVin(record)
		status, body := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567810", 102))
		s.Require().Equal(fiber.StatusOK, status, body)

		record = s.loadVin("ABCDEFG1234567810")
		s.Equal(null.Int64From(202), record.SyntheticTokenID)
		s.Equal("tesla_model_3_2024", record.DeviceDefinitionID.String)
	})

	s.Run("a vehicle whose SD was just burned isn't refreshed", func() {
		// A disconnect burned the SD of vehicle 103; identity-api still has it.
		record := verified("ABCDEFG1234567811", walletA)
		record.OnboardingStatus = onboarding.OnboardingStatusBurnSDSuccess
		record.VehicleTokenID = null.Int64From(103)
		s.insertVin(record)
		status, _ := s.do(appA, "POST", "/vehicle/register", registerBody("ABCDEFG1234567811", 103))
		s.Equal(fiber.StatusConflict, status)

		record = s.loadVin("ABCDEFG1234567811")
		s.Equal(onboarding.OnboardingStatusBurnSDSuccess, record.OnboardingStatus)
		s.False(record.SyntheticTokenID.Valid, "the burned SD isn't written back")
	})
}

// TestDisconnectAndDeleteNeedTheVehicleOwner: a disconnect stops the vehicle's data
// at the vendor, so only the vehicle's owner may submit it, or a deletion; and
// neither creates a record for a VIN that has none.
func (s *VehicleControllerTestSuite) TestDisconnectAndDeleteNeedTheVehicleOwner() {
	disconnectKind, deleteKind := onboarding.DisconnectArgs{}.Kind(), onboarding.DeleteArgs{}.Kind()

	s.Run("unknown VINs create nothing", func() {
		appA := s.ownerTestApp(walletA)
		status, _ := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
		s.Equal(fiber.StatusBadRequest, status)
		status, _ = s.do(appA, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", ownerTestVIN))
		s.Equal(fiber.StatusBadRequest, status)
		exists, err := dbmodels.VinExists(s.ctx, s.pdb.DBS().Reader, ownerTestVIN)
		s.Require().NoError(err)
		s.False(exists)
	})

	s.Run("disconnect", func() {
		s.insertVin(&dbmodels.Vin{
			Vin:              ownerTestVIN,
			OnboardingStatus: onboarding.OnboardingStatusMintSuccess,
			OwnerAddress:     null.StringFrom(walletA.Hex()),
			VehicleTokenID:   null.Int64From(ownerTestVehicle),
			SyntheticTokenID: null.Int64From(ownerTestSD),
		})
		appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletA, ownerTestSD))
		appB := s.ownerTestApp(walletB, ownedVehicle(ownerTestVehicle, walletA, ownerTestSD))

		status, _ := s.do(appB, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
		s.Equal(fiber.StatusForbidden, status)
		s.Empty(s.queuedJobs(disconnectKind))

		status, body := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Len(s.queuedJobs(disconnectKind), 1)
		s.Equal(onboarding.OnboardingStatusMintSuccess, s.loadVin(ownerTestVIN).OnboardingStatus, "the record is left to the job")
	})

	s.Run("delete", func() {
		s.insertVin(&dbmodels.Vin{
			Vin:              "ABCDEFG1234567891",
			OnboardingStatus: onboarding.OnboardingStatusBurnSDSuccess,
			OwnerAddress:     null.StringFrom(walletA.Hex()),
			VehicleTokenID:   null.Int64From(ownerTestVehicle + 1),
		})
		appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle+1, walletA, 0))
		appB := s.ownerTestApp(walletB, ownedVehicle(ownerTestVehicle+1, walletA, 0))

		status, _ := s.do(appB, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", "ABCDEFG1234567891"))
		s.Equal(fiber.StatusForbidden, status)
		s.Empty(s.queuedJobs(deleteKind))

		status, body := s.do(appA, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", "ABCDEFG1234567891"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Len(s.queuedJobs(deleteKind), 1)
	})
}

// noMints is a chain with no mints on it.
type noMints struct{}

func (noMints) MintBySDAddress(context.Context, common.Address) (*onboarding.ChainMint, error) {
	return nil, nil
}

// TestSubmitMintRecoversADeadMint: a mint job whose pod was killed left its record
// at ConnectSuccess, which looks like a mint in progress and was never submitted
// again. Submitting the mint settles it first, so it's minted again.
func (s *VehicleControllerTestSuite) TestSubmitMintRecoversADeadMint() {
	s.insertVin(&dbmodels.Vin{
		Vin:                ownerTestVIN,
		OnboardingStatus:   onboarding.OnboardingStatusConnectSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
	})

	logger := zerolog.Nop()
	identity := mocks.NewIdentityAPIMock(nil, nil)
	c := NewVehiclesController(&config.Settings{}, &logger, identity, s.vs, s.river, nil, nil)
	c.mintRecovery = onboarding.NewMintRecovery(logger, noMints{}, nil, s.vs)
	app := fiber.New(fiber.Config{EnableSplittingOnParsers: true})
	app.Post("/vehicle/mint", test.AuthInjectorTestHandler("testUserID", &walletA), c.SubmitMintDataForVins)

	status, body := s.do(app, "POST", "/vehicle/mint", mintBody(ownerTestVIN))
	s.Require().Equal(fiber.StatusOK, status, body)
	s.Contains(body, `"status":"Pending"`)
	s.Len(s.queuedJobs(onboarding.OnboardingArgs{}.Kind()), 1, "the dead mint is minted again")
	s.Equal(onboarding.OnboardingStatusMintFailure, s.loadVin(ownerTestVIN).OnboardingStatus)
}

// sdMints is the chain as a mint lookup sees it: the SDs minted, by address.
type sdMints map[common.Address]onboarding.ChainMint

func (m sdMints) MintBySDAddress(_ context.Context, sdAddress common.Address) (*onboarding.ChainMint, error) {
	if mint, ok := m[sdAddress]; ok {
		return &mint, nil
	}
	return nil, nil
}

// TestTakeOverAFailedMint: a VIN whose mint failed holds its SD wallet index, so a
// retry sends the same SD address and the registry lets at most one of the two
// mints land. Nothing ever let the index go, so if the wallet that verified the
// VIN gave up, no other wallet could ever onboard it. Another wallet takes it over
// now once the VIN's last mint job is past the cool-down and the chain has
// nothing minted with the index; the takeover lets the index go.
func (s *VehicleControllerTestSuite) TestTakeOverAFailedMint() {
	logger := zerolog.Nop()
	wallets := service.NewSDWalletsService(s.ctx, logger, config.Settings{SDWalletsSeed: "cabaabd8c7c7d27347349e48fb11319bc6656cb6cc1bdc717e94dae8db7e6bc2"})
	chain := sdMints{}
	c := s.ownerTestController()
	c.mintRecovery = onboarding.NewMintRecovery(logger, chain, wallets, s.vs)
	appB := s.appFor(walletB, c)

	failedMint := func(vin string, walletIndex int64) {
		s.insertVin(&dbmodels.Vin{
			Vin:                vin,
			OnboardingStatus:   onboarding.OnboardingStatusMintFailure,
			OwnerAddress:       null.StringFrom(walletA.Hex()),
			DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
			WalletIndex:        null.Int64From(walletIndex),
		})
	}
	// mintJobEnded records a failed mint job for the VIN that ended the given time ago.
	mintJobEnded := func(vin string, ago time.Duration) {
		job, err := s.river.Insert(s.ctx, onboarding.OnboardingArgs{VIN: vin, Owner: walletA}, nil)
		s.Require().NoError(err)
		_, err = s.pdb.DBS().Writer.ExecContext(s.ctx, `UPDATE river_job SET state = 'discarded', attempt = 1,
			created_at = $1, attempted_at = $1, finalized_at = $1 WHERE id = $2`, time.Now().Add(-ago), job.Job.ID)
		s.Require().NoError(err)
	}

	s.Run("within the cool-down of its last mint job, its index is held", func() {
		failedMint("ABCDEFG1234567891", 7)
		mintJobEnded("ABCDEFG1234567891", 10*time.Minute)

		status, _ := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567891"))
		s.Equal(fiber.StatusForbidden, status)
		record := s.loadVin("ABCDEFG1234567891")
		s.Equal(walletA.Hex(), record.OwnerAddress.String)
		s.Equal(null.Int64From(7), record.WalletIndex)
	})

	s.Run("past the cool-down, with nothing minted, the index is let go", func() {
		failedMint("ABCDEFG1234567892", 8)
		mintJobEnded("ABCDEFG1234567892", 2*time.Hour)

		status, body := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567892"))
		s.Require().Equal(fiber.StatusOK, status, body)
		record := s.loadVin("ABCDEFG1234567892")
		s.Equal(walletB.Hex(), record.OwnerAddress.String)
		s.Equal(onboarding.OnboardingStatusSubmitUnknown, record.OnboardingStatus)
		s.False(record.WalletIndex.Valid, "B's mint gets an SD wallet index of its own")
	})

	s.Run("a failed mint that landed late is recorded, and the VIN isn't taken over", func() {
		failedMint("ABCDEFG1234567893", 9)
		// River cleaned its mint jobs up long ago.
		sdAddress, err := wallets.GetAddress(9)
		s.Require().NoError(err)
		chain[sdAddress] = onboarding.ChainMint{VehicleTokenID: 109, SyntheticTokenID: 209}

		status, _ := s.do(appB, "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567893"))
		s.Equal(fiber.StatusForbidden, status)
		record := s.loadVin("ABCDEFG1234567893")
		s.Equal(walletA.Hex(), record.OwnerAddress.String)
		s.Equal(onboarding.OnboardingStatusMintSuccess, record.OnboardingStatus)
		s.Equal(null.Int64From(109), record.VehicleTokenID)
		s.Equal(null.Int64From(209), record.SyntheticTokenID)
		s.Equal(null.Int64From(9), record.WalletIndex)
	})
}

// TestMintDataWithABadTokenID: mint data for an SD built the typed data before it
// checked the connection or integration token ID parsed, and the typed data read
// the nil token ID of one that didn't: the request panicked.
func (s *VehicleControllerTestSuite) TestMintDataWithABadTokenID() {
	s.insertVin(&dbmodels.Vin{
		Vin:                ownerTestVIN,
		OnboardingStatus:   onboarding.OnboardingStatusVendorValidationSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
		VehicleTokenID:     null.Int64From(ownerTestVehicle),
	})
	c := s.ownerTestController(ownedVehicle(ownerTestVehicle, walletA, 0))

	for _, settings := range []*config.Settings{
		{EnableMintingWithConnectionTokenID: true, ConnectionTokenID: "not-a-token-id"},
		{IntegrationTokenID: "not-a-token-id"},
	} {
		c.settings = settings
		status, body := s.do(s.appFor(walletA, c), "GET", "/vehicle/mint?vins="+ownerTestVIN, "")
		s.Equal(fiber.StatusInternalServerError, status)
		s.Contains(body, "Failed to set integration or connection token ID")
	}
}

// TestSubmitMintWithADeadJob: a pod killed mid-mint leaves its job running. Mint
// recovery takes it for dead after MintJobDeadAfter and fails its record, but the
// dead job held the VIN's unique mint job slot until River's rescuer discarded it:
// a resubmitted mint was skipped as a duplicate and answered Pending, and no job
// ran. It's answered 409 now, so the caller retries once the slot is free.
func (s *VehicleControllerTestSuite) TestSubmitMintWithADeadJob() {
	s.insertVin(&dbmodels.Vin{
		Vin:                ownerTestVIN,
		OnboardingStatus:   onboarding.OnboardingStatusConnectSuccess,
		OwnerAddress:       null.StringFrom(walletA.Hex()),
		DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
	})
	dead, err := s.river.Insert(s.ctx, onboarding.OnboardingArgs{VIN: ownerTestVIN, Owner: walletA}, nil)
	s.Require().NoError(err)
	_, err = s.pdb.DBS().Writer.ExecContext(s.ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_at = $1 WHERE id = $2`,
		time.Now().Add(-onboarding.MintJobDeadAfter-10*time.Minute), dead.Job.ID)
	s.Require().NoError(err)

	logger := zerolog.Nop()
	c := s.ownerTestController()
	c.mintRecovery = onboarding.NewMintRecovery(logger, noMints{}, nil, s.vs)

	status, body := s.do(s.appFor(walletA, c), "POST", "/vehicle/mint", mintBody(ownerTestVIN))
	s.Equal(fiber.StatusConflict, status, body)
	s.Equal(onboarding.OnboardingStatusMintFailure, s.loadVin(ownerTestVIN).OnboardingStatus, "recovery failed the dead mint")
	s.Len(s.queuedJobs(onboarding.OnboardingArgs{}.Kind()), 1, "only the dead job")
}

// TestVerifyJobsAreUniquePerVIN: submitting a VIN's verification twice queued two
// verify jobs, which raced each other's saves. A VIN has one verify job queued or
// working now.
func (s *VehicleControllerTestSuite) TestVerifyJobsAreUniquePerVIN() {
	appA := s.ownerTestApp(walletA)
	for range 2 {
		status, body := s.do(appA, "POST", "/vehicle/verify", verifyBody(ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Contains(body, `"status":"Pending"`)
	}
	s.Len(s.queuedJobs(onboarding.VerifyArgs{}.Kind()), 1)
}

// TestFailedDeleteCanBeSubmittedAgain: a vehicle burn that failed (BurnVehicleFailure)
// counted as a deletion in progress, so the deletion could never be submitted
// again.
func (s *VehicleControllerTestSuite) TestFailedDeleteCanBeSubmittedAgain() {
	s.insertVin(&dbmodels.Vin{
		Vin:              ownerTestVIN,
		OnboardingStatus: onboarding.OnboardingStatusBurnVehicleFailure,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(ownerTestVehicle),
	})
	appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletA, 0))

	status, body := s.do(appA, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", ownerTestVIN))
	s.Require().Equal(fiber.StatusOK, status, body)
	s.Contains(body, `"status":"Pending"`)
	s.Len(s.queuedJobs(onboarding.DeleteArgs{}.Kind()), 1)
}

// TestBurnJobsAreUniquePerVIN: submitting a VIN's disconnect or deletion twice
// queued two jobs; the second read the record before the first burned it, and
// wrote it back. A VIN has one disconnect and one delete job queued or working now.
func (s *VehicleControllerTestSuite) TestBurnJobsAreUniquePerVIN() {
	s.insertVin(&dbmodels.Vin{
		Vin:              ownerTestVIN,
		OnboardingStatus: onboarding.OnboardingStatusMintSuccess,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(ownerTestVehicle),
		SyntheticTokenID: null.Int64From(ownerTestSD),
	})
	s.insertVin(&dbmodels.Vin{
		Vin:              "ABCDEFG1234567891",
		OnboardingStatus: onboarding.OnboardingStatusBurnSDSuccess,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(ownerTestVehicle + 1),
	})
	appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletA, ownerTestSD), ownedVehicle(ownerTestVehicle+1, walletA, 0))

	for range 2 {
		status, body := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		status, body = s.do(appA, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", "ABCDEFG1234567891"))
		s.Require().Equal(fiber.StatusOK, status, body)
	}
	s.Len(s.queuedJobs(onboarding.DisconnectArgs{}.Kind()), 1)
	s.Len(s.queuedJobs(onboarding.DeleteArgs{}.Kind()), 1)
}

// chainSDs is the chain as an SD lookup sees it: the SDs in it are minted. It has
// no SD addresses, so SDs are looked up by their NFT.
type chainSDs map[int64]bool

func (c chainSDs) SyntheticDeviceIDByAddress(context.Context, common.Address) (int64, error) {
	return 0, nil
}

func (c chainSDs) SyntheticDeviceExists(_ context.Context, sdTokenID int64) (bool, error) {
	return c[sdTokenID], nil
}

// TestDisconnectSettlesABurnedSD: a disconnect whose SD burn landed but wasn't
// recorded left the record at BurnSDFailure, or at DisconnectSuccess if its final
// save failed, with the burned SD. Once identity-api indexed the burn, getting
// the VIN's disconnect data answered 400 "TokenIDs mismatch", and nothing moved
// the record on. Getting the data or submitting the disconnect records the SD
// burned now, if the chain no longer has it.
func (s *VehicleControllerTestSuite) TestDisconnectSettlesABurnedSD() {
	// Wallet A owns vehicles 100 to 102, whose SDs were burned.
	appA := s.ownerTestApp(walletA,
		ownedVehicle(ownerTestVehicle, walletA, 0), ownedVehicle(ownerTestVehicle+1, walletA, 0), ownedVehicle(ownerTestVehicle+2, walletA, 0))
	unrecordedBurn := func(vin string, vehicle int64, status int) {
		s.insertVin(&dbmodels.Vin{
			Vin:              vin,
			OnboardingStatus: status,
			OwnerAddress:     null.StringFrom(walletA.Hex()),
			VehicleTokenID:   null.Int64From(vehicle),
			SyntheticTokenID: null.Int64From(vehicle + 100),
			WalletIndex:      null.Int64From(vehicle),
		})
	}
	requireBurned := func(vin string) {
		record := s.loadVin(vin)
		s.Equal(onboarding.OnboardingStatusBurnSDSuccess, record.OnboardingStatus)
		s.False(record.SyntheticTokenID.Valid)
		s.False(record.WalletIndex.Valid)
	}

	s.Run("getting the disconnect data of a failed burn that landed", func() {
		unrecordedBurn("ABCDEFG1234567891", ownerTestVehicle, onboarding.OnboardingStatusBurnSDFailure)
		status, body := s.do(appA, "GET", "/vehicle/disconnect?vins=ABCDEFG1234567891", "")
		s.Require().Equal(fiber.StatusOK, status, body)
		s.NotContains(body, "ABCDEFG1234567891", "it needs no disconnect data")
		requireBurned("ABCDEFG1234567891")
	})

	s.Run("getting the disconnect data of a burn whose save failed", func() {
		unrecordedBurn("ABCDEFG1234567892", ownerTestVehicle+1, onboarding.OnboardingStatusDisconnectSuccess)
		status, body := s.do(appA, "GET", "/vehicle/disconnect?vins=ABCDEFG1234567892", "")
		s.Require().Equal(fiber.StatusOK, status, body)
		requireBurned("ABCDEFG1234567892")
	})

	s.Run("submitting the disconnect of a failed burn that landed", func() {
		unrecordedBurn("ABCDEFG1234567893", ownerTestVehicle+2, onboarding.OnboardingStatusBurnSDFailure)
		status, body := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", "ABCDEFG1234567893"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Contains(body, `"status":"Success"`)
		requireBurned("ABCDEFG1234567893")
		s.Empty(s.queuedJobs(onboarding.DisconnectArgs{}.Kind()), "nothing is left to burn")
	})
}

// sdBurnOps builds an empty SD burn user operation.
type sdBurnOps struct{}

func (sdBurnOps) GetBurnSDByOwnerUserOperationAndHash(common.Address, *big.Int) (*zerodev.UserOperation, *common.Hash, error) {
	return &zerodev.UserOperation{}, &common.Hash{}, nil
}

// TestInterruptedDisconnectCanBeSubmittedAgain: a disconnect whose job died after
// it disconnected the vendor, and before it burned the SD, left the record at
// DisconnectSuccess with the SD on chain. No disconnect could be submitted for it
// again, so the SD was never burned. It's submitted again like a failed one now,
// while no disconnect job for the VIN is working.
func (s *VehicleControllerTestSuite) TestInterruptedDisconnectCanBeSubmittedAgain() {
	s.insertVin(&dbmodels.Vin{
		Vin:                 ownerTestVIN,
		OnboardingStatus:    onboarding.OnboardingStatusDisconnectSuccess,
		OwnerAddress:        null.StringFrom(walletA.Hex()),
		VehicleTokenID:      null.Int64From(ownerTestVehicle),
		SyntheticTokenID:    null.Int64From(ownerTestSD),
		WalletIndex:         null.Int64From(ownerTestVehicle),
		DisconnectionStatus: null.StringFrom("succeeded"),
	})
	c := s.ownerTestController(ownedVehicle(ownerTestVehicle, walletA, ownerTestSD))
	c.sdBurns = sdBurnOps{}
	appA := s.appFor(walletA, c)

	status, body := s.do(appA, "GET", "/vehicle/disconnect?vins="+ownerTestVIN, "")
	s.Require().Equal(fiber.StatusOK, status, body)
	s.Contains(body, ownerTestVIN, "the owner gets the SD's burn to sign")

	status, body = s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
	s.Require().Equal(fiber.StatusOK, status, body)
	s.Contains(body, `"status":"Pending"`)
	s.Len(s.queuedJobs(onboarding.DisconnectArgs{}.Kind()), 1)

	s.Run("not while a disconnect job for the VIN is working", func() {
		status, body := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.NotContains(body, `"status":"Pending"`)
		s.Len(s.queuedJobs(onboarding.DisconnectArgs{}.Kind()), 1)
	})
}

// deadJob inserts the job, and marks it as a killed pod leaves it: running, since
// past deadAfter.
func (s *VehicleControllerTestSuite) deadJob(args river.JobArgs, deadAfter time.Duration) {
	job, err := s.river.Insert(s.ctx, args, nil)
	s.Require().NoError(err)
	_, err = s.pdb.DBS().Writer.ExecContext(s.ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_at = $1 WHERE id = $2`,
		time.Now().Add(-deadAfter-10*time.Minute), job.Job.ID)
	s.Require().NoError(err)
}

// TestBurnResubmitWithADeadJob: a disconnect or deletion submitted again while a
// job a killed pod left running held the VIN's unique slot was skipped as a
// duplicate and answered Pending, and nothing ran it. It's answered 409 now, as a
// mint is, so the caller retries once River's rescuer frees the slot.
func (s *VehicleControllerTestSuite) TestBurnResubmitWithADeadJob() {
	s.insertVin(&dbmodels.Vin{
		Vin:              ownerTestVIN,
		OnboardingStatus: onboarding.OnboardingStatusBurnSDFailure,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(ownerTestVehicle),
		SyntheticTokenID: null.Int64From(ownerTestSD),
	})
	s.insertVin(&dbmodels.Vin{
		Vin:              "ABCDEFG1234567891",
		OnboardingStatus: onboarding.OnboardingStatusBurnVehicleFailure,
		OwnerAddress:     null.StringFrom(walletA.Hex()),
		VehicleTokenID:   null.Int64From(ownerTestVehicle + 1),
	})
	s.deadJob(onboarding.DisconnectArgs{VIN: ownerTestVIN}, onboarding.BurnJobDeadAfter)
	s.deadJob(onboarding.DeleteArgs{VIN: "ABCDEFG1234567891"}, onboarding.BurnJobDeadAfter)
	appA := s.ownerTestApp(walletA, ownedVehicle(ownerTestVehicle, walletA, ownerTestSD), ownedVehicle(ownerTestVehicle+1, walletA, 0))

	status, body := s.do(appA, "POST", "/vehicle/disconnect", userOperationBody("vinDisconnectData", ownerTestVIN))
	s.Equal(fiber.StatusConflict, status, body)
	s.Len(s.queuedJobs(onboarding.DisconnectArgs{}.Kind()), 1, "only the dead job")

	status, body = s.do(appA, "POST", "/vehicle/delete", userOperationBody("vinDeleteData", "ABCDEFG1234567891"))
	s.Equal(fiber.StatusConflict, status, body)
	s.Len(s.queuedJobs(onboarding.DeleteArgs{}.Kind()), 1, "only the dead job")
}

// TestNoMintForAFailedDisconnect: a mint submitted for a VIN whose disconnect
// failed reconnected the vendor and marked the record MintSuccess with an SD that
// may have been burned, stranding the VIN. A failed disconnect or deletion moves
// on by being submitted again, or settled, and no mint is submitted for it.
func (s *VehicleControllerTestSuite) TestNoMintForAFailedDisconnect() {
	statuses := []int{onboarding.OnboardingStatusDisconnectFailure, onboarding.OnboardingStatusBurnSDFailure}
	vehicles := make([]models.Vehicle, 0, len(statuses))
	for i, status := range statuses {
		vehicle := int64(ownerTestVehicle + i)
		s.insertVin(&dbmodels.Vin{
			Vin:                fmt.Sprintf("ABCDEFG123456789%d", i),
			OnboardingStatus:   status,
			OwnerAddress:       null.StringFrom(walletA.Hex()),
			DeviceDefinitionID: null.StringFrom(ownerTestDeviceDD),
			VehicleTokenID:     null.Int64From(vehicle),
			SyntheticTokenID:   null.Int64From(vehicle + 100),
		})
		vehicles = append(vehicles, ownedVehicle(vehicle, walletA, vehicle+100))
	}
	appA := s.ownerTestApp(walletA, vehicles...)

	for i := range statuses {
		vin := fmt.Sprintf("ABCDEFG123456789%d", i)
		status, body := s.do(appA, "POST", "/vehicle/mint", mintBody(vin))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.NotContains(body, `"status":"Pending"`, vin)
	}
	s.Empty(s.queuedJobs(onboarding.OnboardingArgs{}.Kind()))
}

// TestVerifyBehindAnotherWalletsJob: a wallet that took a VIN's onboarding over
// while the previous wallet's verify job was still queued had its own verify job
// skipped as a duplicate and answered Pending. The previous wallet's job is then
// cancelled, as the onboarding isn't its owner's, and nothing verified the VIN.
// It's answered 409 now, so the new owner retries once the old job is gone.
func (s *VehicleControllerTestSuite) TestVerifyBehindAnotherWalletsJob() {
	s.insertVin(&dbmodels.Vin{
		Vin:              ownerTestVIN,
		OnboardingStatus: onboarding.OnboardingStatusSubmitUnknown,
		OwnerAddress:     null.StringFrom(walletB.Hex()),
	})
	_, err := s.river.Insert(s.ctx, onboarding.VerifyArgs{VIN: ownerTestVIN, Owner: walletA}, nil)
	s.Require().NoError(err)

	status, body := s.do(s.ownerTestApp(walletB), "POST", "/vehicle/verify", verifyBody(ownerTestVIN))
	s.Equal(fiber.StatusConflict, status, body)
	s.Len(s.queuedJobs(onboarding.VerifyArgs{}.Kind()), 1)

	s.Run("its own queued job is reported pending", func() {
		status, body := s.do(s.ownerTestApp(walletA), "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567891"))
		s.Require().Equal(fiber.StatusOK, status, body)
		status, body = s.do(s.ownerTestApp(walletA), "POST", "/vehicle/verify", verifyBody("ABCDEFG1234567891"))
		s.Require().Equal(fiber.StatusOK, status, body)
		s.Contains(body, `"status":"Pending"`)
	})
}

package controllers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/DIMO-Network/go-transactions"
	registry "github.com/DIMO-Network/go-transactions/contracts"
	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/kafka"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/onboarding"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	signer "github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"github.com/pkg/errors"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/tidwall/gjson"
	"github.com/volatiletech/null/v8"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var vinRegexp, _ = regexp.Compile("^[A-HJ-NPR-Z0-9]{17}$")

type VehicleController struct {
	settings     *config.Settings
	logger       *zerolog.Logger
	identity     service.IdentityAPI
	vs           *service.Vehicle
	riverClient  *river.Client[pgx.Tx]
	ws           service.SDWalletsAPI
	tr           *transactions.Client
	mintRecovery *onboarding.MintRecovery
	vehicles     onboarding.VehicleLookup
	sds          onboarding.SDLookup
	sdBurns      sdBurnOperations
}

// sdBurnOperations builds the user operation by which an SD's owner burns it.
type sdBurnOperations interface {
	GetBurnSDByOwnerUserOperationAndHash(owner common.Address, syntheticDeviceTokenID *big.Int) (*zerodev.UserOperation, *common.Hash, error)
}

func NewVehiclesController(settings *config.Settings, logger *zerolog.Logger, identity service.IdentityAPI, vs *service.Vehicle, riverClient *river.Client[pgx.Tx], ws service.SDWalletsAPI, tr *transactions.Client) *VehicleController {
	c := &VehicleController{
		settings:    settings,
		logger:      logger,
		identity:    identity,
		vs:          vs,
		riverClient: riverClient,
		ws:          ws,
		tr:          tr,
	}
	if tr != nil {
		c.mintRecovery = onboarding.NewMintRecovery(*logger, onboarding.NewRegistryMintLookup(tr), ws, vs)
		c.vehicles = onboarding.NewRegistryVehicleLookup(tr)
		c.sds = onboarding.NewRegistrySDLookup(tr)
		c.sdBurns = tr
	}
	return c
}

// recoverMints settles the VINs' records whose mint job died, so they can move on:
// one whose mint landed is recorded as minted, and one whose mint didn't can be
// minted again. Without a River client it can't tell a dead job from a live one,
// and does nothing.
func (v *VehicleController) recoverMints(ctx context.Context, vins []string) {
	if v.mintRecovery == nil || v.riverClient == nil {
		return
	}
	records, err := v.vs.GetVehiclesByVins(ctx, vins)
	if err != nil {
		v.logger.Warn().Err(err).Msg("Failed to load records to recover mints")
		return
	}
	for _, record := range records {
		if err := v.mintRecovery.Recover(ctx, v.riverClient, record); err != nil {
			v.logger.Error().Err(err).Str(logfields.VIN, record.Vin).Msg("Failed to recover a mint.")
		}
	}
}

// GetVehicles
// @Summary Get user's vehicles
// @Description Get user's vehicles from Identity API and add external ID (VIN)
// @Produce json
// @Success 200
// @Security     BearerAuth
// @Router /v1/vehicles [get]
func (v *VehicleController) GetVehicles(c *fiber.Ctx) error {
	walletAddress := c.Locals("wallet").(common.Address)

	identityVehicles, err := (v.identity).FetchVehiclesByWalletAddress(walletAddress.String())
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicles from Identity API",
		})
	}

	tokenIDsToCheck := []int64{}
	vehiclesByTokenID := make(map[int64]models.Vehicle)
	returnVehicles := []models.Vehicle{}

	for _, vehicle := range identityVehicles {
		tokenIDsToCheck = append(tokenIDsToCheck, vehicle.TokenID)
		vehiclesByTokenID[vehicle.TokenID] = vehicle
	}

	vins, err := v.vs.GetVinsByTokenIDs(c.Context(), tokenIDsToCheck)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicles from Vehicle Service",
		})
	}

	for _, vin := range vins {
		tid, tidErr := vin.VehicleTokenID.Value()
		if tidErr != nil {
			continue
		}

		vehicle, ok := vehiclesByTokenID[tid.(int64)]
		if !ok {
			continue
		}

		vehicle.VIN = vin.Vin
		vehicle.ConnectionStatus = vin.ConnectionStatus.String
		vehicle.DisconnectionStatus = vin.DisconnectionStatus.String
		returnVehicles = append(returnVehicles, vehicle)
	}

	return c.JSON(VehiclesResponse{
		Vehicles: returnVehicles,
	})
}

type VehiclesResponse struct {
	Vehicles []models.Vehicle `json:"vehicles"`
}

// GetVehicleByExternalID
// @Summary Get user's vehicle by external ID
// @Description Get user's vehicle by external ID (VIN)
// @Produce json
// @Success 200
// @Security     BearerAuth
// @Router /v1/vehicle/{externalID} [get]
func (v *VehicleController) GetVehicleByExternalID(c *fiber.Ctx) error {
	externalID := c.Params("externalID")
	walletAddress := c.Locals("wallet").(common.Address)

	identityVehicles, err := (v.identity).FetchVehiclesByWalletAddress(walletAddress.String())
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicles from Identity API",
		})
	}

	vin, err := v.vs.GetVehicleByExternalID(c.Context(), externalID)
	if err != nil {
		if errors.Is(err, service.ErrVehicleNotFound) {
			return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicle")
		}

		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicle from Database",
		})
	}

	vehiclesByTokenID := make(map[int64]models.Vehicle)
	for _, vehicle := range identityVehicles {
		vehiclesByTokenID[vehicle.TokenID] = vehicle
	}

	tid, tidErr := vin.VehicleTokenID.Value()
	if tidErr != nil {
		return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicle")
	}

	vehicle, ok := vehiclesByTokenID[tid.(int64)]
	if !ok {
		return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicle")
	}

	vehicle.VIN = vin.Vin

	return c.JSON(VehicleResponse{
		Vehicle: vehicle,
	})
}

type VehicleResponse struct {
	Vehicle models.Vehicle `json:"vehicle"`
}

// RegisterVehicle
// @Summary Checks and registers existing vehicle in internal oracle mapping DB
// @Description Records a vehicle minted elsewhere, which the caller owns, for a VIN the caller verified, so the
// @Description oracle mints only its SD. A VIN already minted is refreshed by its vehicle's owner.
// @Produce json
// @Success 200
// @Security     BearerAuth
// @Router /v1/vehicle/register [post]
func (v *VehicleController) RegisterVehicle(c *fiber.Ctx) error {
	walletAddress := c.Locals("wallet").(common.Address)

	vinToRegister := gjson.GetBytes(c.Body(), "vin")
	tokenIDToRegister := gjson.GetBytes(c.Body(), "token_id")

	if !vinToRegister.Exists() || len(vinToRegister.String()) != 17 || !tokenIDToRegister.Exists() {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Missing or invalid VIN or Token ID",
		})
	}
	vin, tokenID := vinToRegister.String(), tokenIDToRegister.Int()

	// Check if the vehicle is available in identity-api
	identityVehicle, err := (v.identity).FetchVehicleByTokenID(tokenID)
	if errors.Is(err, service.ErrIdentityVehicleNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": "Vehicle not found",
		})
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicle from Identity API",
		})
	}

	// we may not find vehicle (graphql still returns 200 and unmarshal creates empty objects)
	if identityVehicle.TokenID == 0 {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": "Vehicle not found",
		})
	}

	// vehicle can't be owned by someone else
	if identityVehicle.Owner != walletAddress.String() {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": "Vehicle not owned by wallet",
		})
	}

	// The VIN's onboarding is bound to the wallet that verified it, and verifying
	// it ran the vendor's Validate for that wallet. A vehicle is registered only
	// for a VIN the caller verified, or that is minted with that vehicle already:
	// registering one for any VIN would lock the VIN's real owner out of it.
	record, err := v.vs.GetVehicleByVin(c.Context(), vin)
	if errors.Is(err, service.ErrVehicleNotFound) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": fmt.Sprintf("VIN %s has not been verified; verify it before registering its vehicle", vin),
		})
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "Failed to load vehicle from Database",
		})
	}

	if record.VehicleTokenID.Valid {
		// If registered VIN has TokenID, but it's different, that's bad
		if record.VehicleTokenID.Int64 != tokenID {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error": "Vehicle VIN assigned to another TokenID",
			})
		}

		// The caller owns the VIN's vehicle: it refreshes the vehicle's SD and
		// definition, only while the VIN is minted. A disconnect or mint in progress,
		// or done, owns the SD: just after a burn, identity-api may still have the
		// burned SD.
		if record.OnboardingStatus != onboarding.OnboardingStatusMintSuccess {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error": fmt.Sprintf("VIN %s isn't minted; its vehicle can't be refreshed now", vin),
			})
		}
		if identityVehicle.SyntheticDevice.TokenID != 0 {
			record.SyntheticTokenID = null.Int64From(identityVehicle.SyntheticDevice.TokenID)
		}
		if identityVehicle.Definition.ID != "" {
			record.DeviceDefinitionID = null.StringFrom(identityVehicle.Definition.ID)
		}
		refreshed, err := v.vs.UpdateVehicleIdentity(c.Context(), record)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to register Vehicle",
			})
		}
		if !refreshed {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error": fmt.Sprintf("The onboarding of VIN %s changed meanwhile, try again", vin),
			})
		}
	} else if refused := v.attachVehicle(c.Context(), record, identityVehicle, walletAddress); refused != nil {
		return c.Status(refused.Code).JSON(fiber.Map{
			"error": refused.Message,
		})
	}

	identityVehicle.VIN = vin

	return c.JSON(VehicleResponse{
		Vehicle: *identityVehicle,
	})
}

// attachVehicle records the caller's vehicle on the VIN's record, which has no
// vehicle yet, if the caller verified the VIN and nothing is minting for it. It
// returns the status and message to answer with if it didn't.
func (v *VehicleController) attachVehicle(ctx context.Context, record *dbmodels.Vin, vehicle *models.Vehicle, wallet common.Address) *fiber.Error {
	if !onboarding.IsBoundTo(record, wallet) {
		return fiber.NewError(fiber.StatusForbidden, fmt.Sprintf("%s: %s", errNotOnboardingOwner, record.Vin))
	}
	if !onboarding.IsVerified(record.OnboardingStatus) {
		return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("VIN %s has not been verified; verify it before registering its vehicle", record.Vin))
	}
	// A mint in progress, or a failed one holding an SD wallet index, could still
	// mint the VIN a vehicle of its own.
	if record.WalletIndex.Valid {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("VIN %s has a mint in progress or one that may still land", record.Vin))
	}
	if v.riverClient == nil {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("Can't check whether VIN %s is being onboarded", record.Vin))
	}
	live, err := onboarding.HasLiveJob(ctx, v.riverClient, record.Vin)
	if err != nil {
		v.logger.Error().Err(err).Str(logfields.VIN, record.Vin).Msg("Failed to look up the VIN's jobs")
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to register Vehicle")
	}
	if live {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("VIN %s is being onboarded", record.Vin))
	}

	registered, err := v.vs.GetVinsByTokenIDs(ctx, []int64{vehicle.TokenID})
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to register Vehicle")
	}
	if len(registered) > 0 {
		return fiber.NewError(fiber.StatusConflict, "Vehicle registered for another VIN")
	}

	var syntheticTokenID null.Int64
	if vehicle.SyntheticDevice.TokenID != 0 {
		syntheticTokenID = null.Int64From(vehicle.SyntheticDevice.TokenID)
	}
	deviceDefinitionID := record.DeviceDefinitionID
	if vehicle.Definition.ID != "" {
		deviceDefinitionID = null.StringFrom(vehicle.Definition.ID)
	}
	attached, err := v.vs.AttachVehicle(ctx, record, vehicle.TokenID, syntheticTokenID, deviceDefinitionID)
	if err != nil {
		v.logger.Error().Err(err).Str(logfields.VIN, record.Vin).Msg("Failed to register the vehicle")
		return fiber.NewError(fiber.StatusInternalServerError, "Failed to register Vehicle")
	}
	if !attached {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("The onboarding of VIN %s changed meanwhile, try again", record.Vin))
	}
	return nil
}

type VehicleRegisterPayload struct {
	Vin     string `json:"vin"`
	TokenID string `json:"token_id"`
}

type VinsGetParams struct {
	Vins []string `json:"vins" query:"vins"`
}

// GetVerificationStatusForVins
// @Summary Get verification status for each of the submitted VINs
// @Produce json
// @Success 200
// @Security     BearerAuth
// @Router /v1/vehicle/verify [get]
func (v *VehicleController) GetVerificationStatusForVins(c *fiber.Ctx) error {
	params := new(VinsGetParams)
	if err := c.QueryParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}

	localLog := v.logger.With().Interface("vins", params.Vins).Str(logfields.FunctionName, "GetVerificationStatusForVins").Logger()
	localLog.Debug().Interface("vins", params.Vins).Msg("Checking Verification Status for Vins")

	validVins := make([]string, 0, len(params.Vins))
	for _, vin := range params.Vins {
		strippedVin := strings.TrimSpace(vin)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs", len(validVins))

	statuses := make([]VinStatus, 0, len(validVins))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, service.ErrVehicleNotFound) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		indexedVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedVins[vin.Vin] = vin
		}

		for _, vin := range validVins {
			dbVin, ok := indexedVins[vin]
			if !ok {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  "Unknown",
					Details: "Unknown",
				})
			} else {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  onboarding.GetVerificationStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
			}
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: statuses,
	})
}

type VinWithCountryCode struct {
	Vin         string `json:"vin"`
	CountryCode string `json:"countryCode"`
}
type SubmitVinVerificationParams struct {
	Vins []VinWithCountryCode `json:"vins"`
}

func (v *VehicleController) canSubmitVerificationJob(record *dbmodels.Vin) bool {
	if record == nil {
		return false
	}

	verified := onboarding.IsVerified(record.OnboardingStatus)
	failed := onboarding.IsFailure(record.OnboardingStatus)
	pending := onboarding.IsPending(record.OnboardingStatus)

	return !verified && (failed || !pending)
}

func (v *VehicleController) isValidVin(vin string) bool {
	if v.settings.EnableVendorTestMode {
		return len(vin) == 17
	}

	return vinRegexp.MatchString(vin)
}

// SubmitVerificationForVins
// @Summary Submits VINs with country codes for verification
// @Description Decodes the VINs to Device Definitions and validates vendor connectivity
// @Produce json
// @Success 200
// @Security BearerAuth
// @Router /v1/vehicle/verify [post]
func (v *VehicleController) SubmitVerificationForVins(c *fiber.Ctx) error {
	params := new(SubmitVinVerificationParams)
	if err := c.BodyParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}
	localLog := v.logger.With().Interface("vins", params.Vins).Str(logfields.FunctionName, "SubmitVerificationForVins").Logger()
	localLog.Debug().Interface("vins", params.Vins).Msg("Submitting Verification for VINs")

	validVins := make([]string, 0, len(params.Vins))
	validVinsWithCountryCode := make([]VinWithCountryCode, 0, len(params.Vins))
	for _, paramVin := range params.Vins {
		strippedVin := strings.TrimSpace(paramVin.Vin)
		strippedCountryCode := strings.TrimSpace(paramVin.CountryCode)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
			validVinsWithCountryCode = append(validVinsWithCountryCode, VinWithCountryCode{Vin: strippedVin, CountryCode: strippedCountryCode})
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs", len(validVins))

	walletAddress := c.Locals("wallet").(common.Address)
	vinStatuses := make([]VinStatus, 0, len(params.Vins))

	if len(validVins) > 0 {
		// A mint whose job died is settled first: it looks like a mint in progress,
		// which nobody can move on.
		v.recoverMints(c.Context(), validVins)

		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		indexedDbVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedDbVins[vin.Vin] = vin
		}

		// Decide for every VIN before changing any: a VIN the caller may not verify
		// fails the whole request.
		type verification struct {
			vin      VinWithCountryCode
			record   *dbmodels.Vin
			submit   bool
			isNew    bool
			takeOver bool
			// restart: the VIN's minted vehicle was burned, and its onboarding is
			// restarted from restartFrom, the status it was read with.
			restart     bool
			restartFrom int
		}
		verifications := make([]verification, 0, len(validVinsWithCountryCode))
		minted := make([]*dbmodels.Vin, 0)
		for _, vin := range validVinsWithCountryCode {
			item := verification{vin: vin}
			record, ok := indexedDbVins[vin.Vin]
			// A VIN whose minted vehicle was burned since is onboarded again from the
			// start, with a new vehicle and SD. It's decided as restarted here, and
			// restarted once every VIN is decided.
			if ok && v.vehicleBurned(c.Context(), record) {
				item.restart, item.restartFrom = true, record.OnboardingStatus
				record = restartedRecord(record)
			}
			switch {
			case !ok:
				item.record = &dbmodels.Vin{
					Vin:              vin.Vin,
					OnboardingStatus: onboarding.OnboardingStatusSubmitUnknown,
					OwnerAddress:     null.StringFrom(walletAddress.Hex()),
				}
				item.submit, item.isNew = true, true
			case record.VehicleTokenID.Valid:
				// A vehicle is minted for the VIN: only its owner may verify it again.
				item.record = record
				item.submit = v.canSubmitVerificationJob(record)
				if item.submit {
					minted = append(minted, record)
				}
			case onboarding.IsBoundTo(record, walletAddress):
				item.record = record
				item.submit = v.canSubmitVerificationJob(record)
			default:
				// Another wallet's onboarding, or one from before onboardings had owners.
				// The caller may take it over and verify the VIN for itself, once nothing
				// is minted or minting for it.
				takeOver, err := v.canTakeOver(c.Context(), record)
				if err != nil {
					localLog.Error().Err(err).Str(logfields.VIN, vin.Vin).Msg("Failed to check whether the VIN's onboarding can be taken over")
					return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
						"error": "Failed to check the VINs' onboardings",
					})
				}
				if !takeOver {
					return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
						"error": fmt.Sprintf("VIN %s is being onboarded by another wallet", vin.Vin),
					})
				}
				item.record = record
				item.submit, item.takeOver = true, true
			}
			verifications = append(verifications, item)
		}

		if err := v.requireOnboardingOwner(minted, walletAddress); err != nil {
			return onboardingOwnerError(c, err)
		}

		for _, item := range verifications {
			if !item.restart {
				continue
			}
			restarted, err := v.vs.RestartVinIfStatus(c.Context(), item.vin.Vin, item.restartFrom, item.record.OnboardingStatus)
			if err != nil {
				localLog.Error().Err(err).Str(logfields.VIN, item.vin.Vin).Msg("Failed to restart the VIN's onboarding")
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to check the VINs' onboardings",
				})
			}
			if !restarted {
				return c.Status(fiber.StatusConflict).JSON(fiber.Map{
					"error": fmt.Sprintf("The onboarding of VIN %s changed meanwhile, try again", item.vin.Vin),
				})
			}
			localLog.Warn().Str(logfields.VIN, item.vin.Vin).
				Msg("Minted vehicle of the VIN's onboarding was burned. Restarted the onboarding so the VIN can be minted again.")
		}

		for _, item := range verifications {
			vin, dbVin := item.vin, item.record
			// Per VIN: a job that failed to queue for an earlier VIN must not fail this one.
			var err error
			if !item.submit {
				v.logger.Debug().Str(logfields.VIN, vin.Vin).Str(logfields.CountryCode, vin.CountryCode).Msg("Skipping VIN verification job submission")
				vinStatuses = append(vinStatuses, VinStatus{
					Vin:     vin.Vin,
					Status:  onboarding.GetVerificationStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
				continue
			}

			// The record is saved before its job is queued, and not after: the job may
			// be updating it already.
			switch {
			case item.isNew:
				err = v.vs.InsertVinToDB(c.Context(), dbVin)
			case item.takeOver:
				var tookOver bool
				tookOver, err = v.vs.ClaimVin(c.Context(), dbVin, walletAddress, onboarding.OnboardingStatusSubmitUnknown)
				if err == nil && !tookOver {
					return c.Status(fiber.StatusConflict).JSON(fiber.Map{
						"error": fmt.Sprintf("The onboarding of VIN %s changed meanwhile, try again", vin.Vin),
					})
				}
				if err == nil {
					localLog.Info().Str(logfields.VIN, vin.Vin).Msg("Took over the VIN's onboarding")
				}
			}
			if err != nil {
				localLog.Error().Err(err).Str(logfields.VIN, vin.Vin).Msg("Failed to save VIN record")
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": fmt.Sprintf("Failed to submit verification for vin: %s", vin.Vin),
				})
			}

			localLog.Debug().Str(logfields.VIN, vin.Vin).Str(logfields.CountryCode, vin.CountryCode).Msg("Submitting VIN verification job")
			var inserted *rivertype.JobInsertResult
			inserted, err = v.riverClient.Insert(c.Context(), onboarding.VerifyArgs{
				VIN:         vin.Vin,
				CountryCode: vin.CountryCode,
				Owner:       walletAddress,
			}, nil)

			if err != nil {
				v.logger.Error().Str(logfields.VIN, vin.Vin).Str(logfields.CountryCode, vin.CountryCode).Err(err).Msg("Failed to submit VIN verification job")
				vinStatuses = append(vinStatuses, VinStatus{
					Vin:     vin.Vin,
					Status:  "Failure",
					Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusSubmitFailure),
				})
			} else {
				// The VIN's verify job slot may hold another wallet's job, queued before
				// this wallet took the onboarding over: that job will be cancelled, and
				// this one was skipped, so nothing would verify the VIN.
				if inserted.UniqueSkippedAsDuplicate {
					var queued onboarding.VerifyArgs
					if err := json.Unmarshal(inserted.Job.EncodedArgs, &queued); err != nil {
						localLog.Error().Err(err).Str(logfields.VIN, vin.Vin).Msg("Failed to read the VIN's queued verify job")
						return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
							"error": fmt.Sprintf("Failed to submit verification for vin: %s", vin.Vin),
						})
					}
					if queued.Owner != walletAddress {
						return c.Status(fiber.StatusConflict).JSON(fiber.Map{
							"error": fmt.Sprintf("A verification of VIN %s by another wallet is still being settled, retry shortly", vin.Vin),
						})
					}
				}
				v.logger.Debug().Str(logfields.VIN, vin.Vin).Str(logfields.CountryCode, vin.CountryCode).Msg("VIN verification job submitted")
				vinStatuses = append(vinStatuses, VinStatus{
					Vin:     vin.Vin,
					Status:  "Pending",
					Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusSubmitPending),
				})
			}
			localLog.Debug().Str(logfields.VIN, vin.Vin).Str(logfields.CountryCode, vin.CountryCode).Msg("Submitted Verification for VIN")
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: vinStatuses,
	})
}

type VinStatus struct {
	Vin     string `json:"vin"`
	Status  string `json:"status"`
	Details string `json:"details"`
}

type StatusForVinsResponse struct {
	Statuses []VinStatus `json:"statuses"`
}

func (v *VehicleController) GetMintDataForVins(c *fiber.Ctx) error {
	walletAddress := c.Locals("wallet").(common.Address)

	params := new(VinsGetParams)
	if err := c.QueryParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}
	localLog := v.logger.With().Interface("vins", params.Vins).Str(logfields.FunctionName, "GetMintDataForVins").Logger()
	localLog.Debug().Msg("Checking Verification Status for Vins")

	validVins := make([]string, 0, len(params.Vins))
	for _, vin := range params.Vins {
		strippedVin := strings.TrimSpace(vin)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs for get mint", len(validVins))

	mintingData := make([]VinTransactionData, 0, len(validVins))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVinsAndOnboardingStatusRange(
			c.Context(),
			validVins,
			onboarding.OnboardingStatusVendorValidationSuccess,
			onboarding.OnboardingStatusMintFailure,
			[]int{onboarding.OnboardingStatusBurnSDSuccess, onboarding.OnboardingStatusBurnVehicleSuccess},
		)
		if err != nil {
			if errors.Is(err, service.ErrVehicleNotFound) {
				return fiber.NewError(fiber.StatusBadRequest, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		mintedVins, err := v.vs.GetVehiclesByVinsAndOnboardingStatus(
			c.Context(),
			validVins,
			onboarding.OnboardingStatusMintSuccess,
		)
		if err != nil {
			if !errors.Is(err, service.ErrVehicleNotFound) {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to load vehicles from Database",
				})
			}
		}

		vendorFailedMintedVins := make(dbmodels.VinSlice, 0, len(mintedVins))
		for _, vin := range mintedVins {
			if vin.ConnectionStatus.String == "failed" {
				vendorFailedMintedVins = append(vendorFailedMintedVins, vin)
			}
		}

		dbVins = append(dbVins, vendorFailedMintedVins...)

		if len(dbVins) != len(validVins) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": "Some of the VINs are not verified or already onboarded",
			})
		}

		// The typed data mints to the caller's wallet: only the wallet onboarding the
		// VIN may get it.
		if err := v.requireOnboardingOwner(dbVins, walletAddress); err != nil {
			return onboardingOwnerError(c, err)
		}

		indexedVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedVins[vin.Vin] = vin
		}

		for _, dbVin := range dbVins {
			localLog.Debug().Str(logfields.DefinitionID, dbVin.DeviceDefinitionID.String).Msgf("getting definition for vin")
			definition, err := v.identity.GetDeviceDefinitionByID(dbVin.DeviceDefinitionID.String)
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to load device definition",
				})
			}

			var typedData *signer.TypedData

			if dbVin.VehicleTokenID.IsZero() {
				typedData = v.tr.GetMintVehicleWithDDTypedData(
					new(big.Int).SetUint64(definition.Manufacturer.TokenID),
					walletAddress,
					definition.DeviceDefinitionID,
					[]registry.AttributeInfoPair{
						{
							Attribute: "Make",
							Info:      definition.Manufacturer.Name,
						},
						{
							Attribute: "Model",
							Info:      definition.Model,
						},
						{
							Attribute: "Year",
							Info:      strconv.Itoa(definition.Year),
						},
					},
				)
			} else if dbVin.SyntheticTokenID.IsZero() {
				// The token ID is parsed before the typed data is built: the typed data
				// reads it, and a token ID that doesn't parse is nil.
				tokenID := v.settings.IntegrationTokenID
				if v.settings.EnableMintingWithConnectionTokenID {
					tokenID = v.settings.ConnectionTokenID
				}
				integrationOrConnectionID, ok := new(big.Int).SetString(tokenID, 10)
				if !ok {
					localLog.Error().Str("tokenId", tokenID).Msg("Failed to set integration or connection token ID")
					return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
						"error": "Failed to set integration or connection token ID",
					})
				}

				vehicleNode := big.NewInt(dbVin.VehicleTokenID.Int64)
				if v.settings.EnableMintingWithConnectionTokenID {
					typedData = v.tr.GetMintSDTypedDataV2(integrationOrConnectionID, vehicleNode)
				} else {
					typedData = v.tr.GetMintSDTypedData(integrationOrConnectionID, vehicleNode)
				}
			} else {
				if dbVin.ConnectionStatus.String != kafka.OperationStatusFailed {
					return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
						"error": "VIN already fully minted and connected or connection in progress",
					})
				}
			}

			vinMintingData := VinTransactionData{
				Vin: dbVin.Vin,
			}

			if typedData != nil {
				vinMintingData.TypedData = typedData
			}

			mintingData = append(mintingData, vinMintingData)
		}
	}

	return c.JSON(MintDataForVins{
		VinMintingData: mintingData,
	})
}

type SacdInput struct {
	Grantee     common.Address
	Permissions int64
	Expiration  int64
	Source      string
}

type VinTransactionData struct {
	Vin       string            `json:"vin"`
	TypedData *signer.TypedData `json:"typedData,omitempty"`
	Signature hexutil.Bytes     `json:"signature,omitempty"`
}

type MintDataForVins struct {
	VinMintingData []VinTransactionData `json:"vinMintingData"`
	Sacd           SacdInput            `json:"sacd,omitempty"`
}

type VinUserOperationData struct {
	Vin           string                 `json:"vin"`
	UserOperation *zerodev.UserOperation `json:"userOperation"`
	Hash          common.Hash            `json:"hash"`
	Signature     hexutil.Bytes          `json:"signature,omitempty"`
}

type DisconnectDataForVins struct {
	VinDisconnectData []VinUserOperationData `json:"vinDisconnectData"`
}

func (v *VehicleController) SubmitMintDataForVins(c *fiber.Ctx) error {
	walletAddress := c.Locals("wallet").(common.Address)

	params := new(MintDataForVins)
	if err := c.BodyParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse minting data",
		})
	}

	localLog := v.logger.With().Str(logfields.FunctionName, "SubmitMintDataForVins").Logger()
	localLog.Debug().Msg("Submitting VINs to mint")

	validVins := make([]string, 0, len(params.VinMintingData))
	validVinsMintingData := make([]VinTransactionData, 0, len(params.VinMintingData))
	for _, paramVin := range params.VinMintingData {
		validatedVinMintingData, err := v.getValidatedMintingData(&paramVin, walletAddress)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": "Invalid minting data",
			})
		}

		validVins = append(validVins, validatedVinMintingData.Vin)
		validVinsMintingData = append(validVinsMintingData, *validatedVinMintingData)
	}

	if len(validVins) != len(params.VinMintingData) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid minting data provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs", len(validVins))

	statuses := make([]VinStatus, 0, len(params.VinMintingData))

	if len(validVins) > 0 {
		// A record whose mint job died looks like a mint in progress, which isn't
		// submitted again: settle it first.
		v.recoverMints(c.Context(), validVins)

		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		mintedVins, err := v.vs.GetVehiclesByVinsAndOnboardingStatus(
			c.Context(),
			validVins,
			onboarding.OnboardingStatusMintSuccess,
		)
		if err != nil {
			if !errors.Is(err, service.ErrVehicleNotFound) {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to load vehicles from Database",
				})
			}
		}

		vendorFailedMintedVins := make(dbmodels.VinSlice, 0, len(mintedVins))
		for _, vin := range mintedVins {
			if vin.ConnectionStatus.String == "failed" {
				vendorFailedMintedVins = append(vendorFailedMintedVins, vin)
			}
		}

		dbVins = append(dbVins, vendorFailedMintedVins...)

		indexedDbVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedDbVins[vin.Vin] = vin
		}

		// Every VIN needs the record its verification made. Creating one here made a
		// record with no owner and no device definition: its mint failed, and the
		// record then blocked the VIN for everyone.
		mintRecords := make([]*dbmodels.Vin, 0, len(validVinsMintingData))
		for _, mint := range validVinsMintingData {
			dbVin, ok := indexedDbVins[mint.Vin]
			if !ok {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": fmt.Sprintf("VIN %s has not been verified for onboarding", mint.Vin),
				})
			}
			mintRecords = append(mintRecords, dbVin)
		}

		// The job mints to the caller's wallet: only the wallet onboarding the VIN
		// may submit it.
		if err := v.requireOnboardingOwner(mintRecords, walletAddress); err != nil {
			return onboardingOwnerError(c, err)
		}

		for _, mint := range validVinsMintingData {
			dbVin := indexedDbVins[mint.Vin]

			var sacd *onboarding.OnboardingSacd

			if params.Sacd.Expiration != 0 && params.Sacd.Permissions != 0 {
				sacd = &onboarding.OnboardingSacd{
					Grantee:     params.Sacd.Grantee,
					Expiration:  new(big.Int).SetInt64(params.Sacd.Expiration),
					Permissions: new(big.Int).SetInt64(params.Sacd.Permissions),
					Source:      params.Sacd.Source,
				}
			}

			if v.canSubmitMintingJob(dbVin) {
				localLog.Debug().Str(logfields.VIN, mint.Vin).Msg("Submitting minting job")
				// A VIN has one mint job queued or working at a time: a second one, from
				// a double submit say, is skipped, and the VIN reported as queued.
				var inserted *rivertype.JobInsertResult
				inserted, err = v.riverClient.Insert(c.Context(), onboarding.OnboardingArgs{
					VIN:       mint.Vin,
					TypedData: mint.TypedData,
					Signature: mint.Signature,
					Owner:     walletAddress,
					Sacd:      sacd,
				}, nil)

				if err != nil {
					v.logger.Error().Str(logfields.VIN, mint.Vin).Err(err).Msg("Failed to submit minting job")
					statuses = append(statuses, VinStatus{
						Vin:     mint.Vin,
						Status:  "Failure",
						Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusMintSubmitFailure),
					})
				} else {
					if refused := deadJobSlot(inserted, "mint", mint.Vin, onboarding.MintJobDeadAfter); refused != nil {
						return c.Status(refused.Code).JSON(fiber.Map{"error": refused.Message})
					}
					v.logger.Debug().Str(logfields.VIN, mint.Vin).Bool("queuedAlready", inserted.UniqueSkippedAsDuplicate).Msg("minting job submitted")
					statuses = append(statuses, VinStatus{
						Vin:     mint.Vin,
						Status:  "Pending",
						Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusMintSubmitPending),
					})
				}
			} else {
				v.logger.Debug().Str(logfields.VIN, mint.Vin).Msg("Skipping minting job submission")
				statuses = append(statuses, VinStatus{
					Vin:     mint.Vin,
					Status:  onboarding.GetVerificationStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
			}

			// The record isn't saved back here: the job just inserted may already be
			// updating it.
			localLog.Debug().Str(logfields.VIN, mint.Vin).Msg("Submitted mint for VIN")
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: statuses,
	})
}

// deadJobSlot answers a job insert River skipped as a duplicate of a dead job: one
// a killed pod left marked running, past deadAfter, its kind's timeout plus slack.
// Until River's rescuer discards it, it holds the VIN's unique job slot, and
// nothing would run the new job. It returns the error to answer with, or nil if
// the job was queued, or one is queued or working already.
func deadJobSlot(inserted *rivertype.JobInsertResult, what, vin string, deadAfter time.Duration) *fiber.Error {
	if !inserted.UniqueSkippedAsDuplicate || !onboarding.JobDead(inserted.Job, deadAfter) {
		return nil
	}
	return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("A previous %s of VIN %s is still being settled, retry shortly", what, vin))
}

func (v *VehicleController) getValidatedMintingData(data *VinTransactionData, _ common.Address) (*VinTransactionData, error) {
	result := new(VinTransactionData)

	// Validate VIN
	strippedVin := strings.TrimSpace(data.Vin)
	if !v.isValidVin(strippedVin) {
		return nil, errors.New("invalid VIN")
	}

	// Signature validation would require call to a wallet contract
	//// Validate signature
	//hash, _, err := signer.TypedDataAndHash(data.TypedData)
	//if err != nil {
	//	return nil, err
	//}
	//
	//signature := make([]byte, 65)
	//copy(signature, data.Signature[21:])
	//signature[64] -= 27
	//pubKey, err := crypto.SigToPub(hash, signature)
	//if err != nil {
	//	return nil, err
	//}

	//derivedAddress := crypto.PubkeyToAddress(*pubKey)
	//if derivedAddress != owner {
	//	return nil, errors.New("invalid signature")
	//}

	// Validate typed data with device definition (if applicable)
	if data.TypedData != nil && data.TypedData.PrimaryType == "MintVehicleWithDeviceDefinitionSign" {
		_, err := v.identity.GetDeviceDefinitionByID(data.TypedData.Message["deviceDefinitionId"].(string))
		if err != nil {
			return nil, err
		}

		// TODO: validate if definition aligns with message data
	}

	result.Vin = strippedVin
	result.TypedData = data.TypedData
	result.Signature = data.Signature
	return result, nil
}

func (v *VehicleController) canSubmitMintingJob(record *dbmodels.Vin) bool {
	if record == nil {
		return false
	}
	// A disconnect or deletion that failed moves on by being submitted again, or
	// settled against the chain. A mint would mark the record MintSuccess with an
	// SD that may be burned.
	if onboarding.IsFailure(record.OnboardingStatus) && record.OnboardingStatus >= onboarding.OnboardingStatusDisconnectSubmitUnknown {
		return false
	}

	minted := onboarding.IsMinted(record.OnboardingStatus)
	burned := onboarding.IsDisconnected(record.OnboardingStatus)
	failed := onboarding.IsFailure(record.OnboardingStatus)
	failedConnection := record.ConnectionStatus.String == "failed"
	pending := onboarding.IsMintPending(record.OnboardingStatus) || onboarding.IsDisconnectPending(record.OnboardingStatus)

	return (minted && failedConnection) || (!minted || burned) && (failed || !pending)
}

func (v *VehicleController) GetMintStatusForVins(c *fiber.Ctx) error {
	params := new(VinsGetParams)
	if err := c.QueryParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}

	localLog := v.logger.With().Str(logfields.FunctionName, "GetMintStatusForVins").Interface("validVins", params.Vins).Logger()
	localLog.Debug().Interface("vins", params.Vins).Msg("Checking Verification Status for Vins")

	validVins := make([]string, 0, len(params.Vins))
	for _, vin := range params.Vins {
		strippedVin := strings.TrimSpace(vin)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs", len(validVins))

	statuses := make([]VinStatus, 0, len(validVins))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, service.ErrVehicleNotFound) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		indexedVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedVins[vin.Vin] = vin
		}

		for _, vin := range validVins {
			dbVin, ok := indexedVins[vin]
			if !ok {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  "Unknown",
					Details: "Unknown",
				})
			} else {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  onboarding.GetMintStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
			}
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: statuses,
	})
}

// GetDisconnectDataForVins
// @Summary Get verification status for each of the submitted VINs
// @Produce json
// @Success 200
// @Security     BearerAuth
// @Router /v1/vehicle/disconnect [get]
func (v *VehicleController) GetDisconnectDataForVins(c *fiber.Ctx) error {
	params := new(VinsGetParams)
	if err := c.QueryParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}

	walletAddress := c.Locals("wallet").(common.Address)

	localLog := v.logger.With().Interface("vins", params.Vins).Str(logfields.FunctionName, "GetDisconnectDataForVins").Logger()
	localLog.Debug().Msg("Getting disconnection data for Vins")

	validVins := make([]string, 0, len(params.Vins))
	for _, vin := range params.Vins {
		strippedVin := strings.TrimSpace(vin)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs for disconnection", len(validVins))

	disconnectionData := make([]VinUserOperationData, 0, len(validVins))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVinsAndOnboardingStatusRange(c.Context(), validVins, onboarding.OnboardingStatusMintSuccess, onboarding.OnboardingStatusBurnSDFailure, nil)
		if err != nil {
			if errors.Is(err, service.ErrVehicleNotFound) {
				return fiber.NewError(fiber.StatusBadRequest, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		if len(dbVins) != len(validVins) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": "Some of the VINs are not fully onboarded",
			})
		}

		indexedVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedVins[vin.Vin] = vin
		}

		identityVehicles, err := v.identity.FetchVehiclesByWalletAddress(walletAddress.String())
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to fetch identity vehicles",
			})
		}

		indexedIdentityVehicles := make(map[int64]models.Vehicle)
		for _, identityVehicle := range identityVehicles {
			indexedIdentityVehicles[identityVehicle.TokenID] = identityVehicle
		}

		for _, dbVin := range dbVins {
			identityVehicle, ok := indexedIdentityVehicles[dbVin.VehicleTokenID.Int64]
			if !ok {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": "VIN not owned",
				})
			}

			fullyConnected := !dbVin.VehicleTokenID.IsZero() && !dbVin.SyntheticTokenID.IsZero()

			if !fullyConnected {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": "VIN not minted",
				})
			}

			fullyConnectedIdentity := identityVehicle.TokenID == dbVin.VehicleTokenID.Int64 && identityVehicle.SyntheticDevice.TokenID == dbVin.SyntheticTokenID.Int64

			if !fullyConnectedIdentity {
				// The SD may have been burned by a disconnect that didn't record it: the
				// VIN is disconnected, and needs no disconnect data.
				settled, err := v.settleBurnedSD(c.Context(), dbVin)
				if err != nil {
					localLog.Error().Err(err).Str(logfields.VIN, dbVin.Vin).Msg("Failed to settle the VIN's burned SD")
					return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
						"error": "Failed to check the VINs' SDs",
					})
				}
				if settled {
					continue
				}

				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": "TokenIDs mismatch",
				})
			}

			op, hash, err := v.sdBurns.GetBurnSDByOwnerUserOperationAndHash(walletAddress, big.NewInt(dbVin.SyntheticTokenID.Int64))
			if err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to get Burn SD operation data",
				})
			}

			vinMintingData := VinUserOperationData{
				Vin:           dbVin.Vin,
				UserOperation: op,
				Hash:          *hash,
			}

			disconnectionData = append(disconnectionData, vinMintingData)
		}
	}

	return c.JSON(DisconnectDataForVins{
		VinDisconnectData: disconnectionData,
	})
}

func (v *VehicleController) SubmitDisconnectDataForVins(c *fiber.Ctx) error {
	walletAddress := c.Locals("wallet").(common.Address)

	params := new(DisconnectDataForVins)
	if err := c.BodyParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse disconnection data",
		})
	}

	localLog := v.logger.With().Str(logfields.FunctionName, "SubmitDisconnectDataForVins").Logger()
	localLog.Debug().Msg("Submitting VINs to disconnect")

	validVins := make([]string, 0, len(params.VinDisconnectData))
	validVinsDisconnectData := make([]VinUserOperationData, 0, len(params.VinDisconnectData))
	for _, paramVin := range params.VinDisconnectData {
		validatedVinMintingData, err := v.getValidatedUserOperationData(&paramVin, walletAddress)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"error": "Invalid disconnect data",
			})
		}

		validVins = append(validVins, validatedVinMintingData.Vin)
		validVinsDisconnectData = append(validVinsDisconnectData, *validatedVinMintingData)
	}

	if len(validVins) != len(params.VinDisconnectData) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid disconnect data provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs submitted to disconnect", len(validVins))

	statuses := make([]VinStatus, 0, len(params.VinDisconnectData))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		indexedDbVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedDbVins[vin.Vin] = vin
		}

		// Every VIN needs an onboarded record. Creating one here made a record that
		// blocked the VIN for everyone.
		disconnectRecords := make([]*dbmodels.Vin, 0, len(validVinsDisconnectData))
		for _, disconnect := range validVinsDisconnectData {
			dbVin, ok := indexedDbVins[disconnect.Vin]
			if !ok {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": fmt.Sprintf("VIN %s is not onboarded", disconnect.Vin),
				})
			}
			disconnectRecords = append(disconnectRecords, dbVin)
		}

		// The job disconnects the VIN from the vendor before it burns the SD, so only
		// the vehicle's owner may submit it: anyone else could stop its data.
		if err := v.requireOnboardingOwner(disconnectRecords, walletAddress); err != nil {
			return onboardingOwnerError(c, err)
		}

		for _, disconnect := range validVinsDisconnectData {
			dbVin := indexedDbVins[disconnect.Vin]

			// A disconnect that burned the SD without recording it left the record
			// short of burned: it's recorded burned, and nothing is submitted.
			settled, err := v.settleBurnedSD(c.Context(), dbVin)
			if err != nil {
				localLog.Error().Err(err).Str(logfields.VIN, disconnect.Vin).Msg("Failed to settle the VIN's burned SD")
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
					"error": "Failed to check the VINs' SDs",
				})
			}
			if settled {
				statuses = append(statuses, VinStatus{
					Vin:     disconnect.Vin,
					Status:  onboarding.GetDisconnectStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
				continue
			}

			submit := v.canSubmitDisconnectJob(dbVin)
			if !submit {
				submit, err = v.interruptedDisconnect(c.Context(), dbVin)
				if err != nil {
					localLog.Error().Err(err).Str(logfields.VIN, disconnect.Vin).Msg("Failed to check the VIN's disconnect")
					return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
						"error": "Failed to check the VINs' SDs",
					})
				}
			}

			if submit {
				localLog.Debug().Str(logfields.VIN, disconnect.Vin).Msg("Submitting disconnect job")

				op := disconnect.UserOperation
				op.Signature = disconnect.Signature

				var inserted *rivertype.JobInsertResult
				inserted, err = v.riverClient.Insert(c.Context(), onboarding.DisconnectArgs{
					VIN:           disconnect.Vin,
					UserOperation: disconnect.UserOperation,
				}, nil)

				if err != nil {
					v.logger.Error().Str(logfields.VIN, disconnect.Vin).Err(err).Msg("Failed to submit disconnect job")
					statuses = append(statuses, VinStatus{
						Vin:     disconnect.Vin,
						Status:  "Failure",
						Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusDisconnectSubmitFailure),
					})
				} else {
					if refused := deadJobSlot(inserted, "disconnect", disconnect.Vin, onboarding.BurnJobDeadAfter); refused != nil {
						return c.Status(refused.Code).JSON(fiber.Map{"error": refused.Message})
					}
					v.logger.Debug().Str(logfields.VIN, disconnect.Vin).Msg("disconnect job submitted")
					statuses = append(statuses, VinStatus{
						Vin:     disconnect.Vin,
						Status:  "Pending",
						Details: onboarding.GetDetailedStatus(onboarding.OnboardingStatusDisconnectSubmitPending),
					})
				}
			} else {
				v.logger.Debug().Str(logfields.VIN, disconnect.Vin).Msg("Skipping disconnect job submission")
				statuses = append(statuses, VinStatus{
					Vin:     disconnect.Vin,
					Status:  onboarding.GetVerificationStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
			}

			// The record isn't saved back here: the job just inserted may already be
			// updating it.
			localLog.Debug().Str(logfields.VIN, disconnect.Vin).Msg("Submitted disconnect for VIN")
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: statuses,
	})
}

func (v *VehicleController) getValidatedUserOperationData(data *VinUserOperationData, _ common.Address) (*VinUserOperationData, error) {
	result := new(VinUserOperationData)

	// Validate VIN
	strippedVin := strings.TrimSpace(data.Vin)
	if !v.isValidVin(strippedVin) {
		return nil, errors.New("invalid VIN")
	}

	result.Vin = strippedVin
	result.UserOperation = data.UserOperation
	result.Hash = data.Hash
	result.Signature = data.Signature
	return result, nil
}

func (v *VehicleController) canSubmitDisconnectJob(record *dbmodels.Vin) bool {
	if record == nil {
		return false
	}

	minted := onboarding.IsMinted(record.OnboardingStatus)
	failed := onboarding.IsDisconnectFailed(record.OnboardingStatus)
	pending := onboarding.IsDisconnectPending(record.OnboardingStatus)

	return (minted || failed) && !pending
}

func (v *VehicleController) GetDisconnectStatusForVins(c *fiber.Ctx) error {
	params := new(VinsGetParams)
	if err := c.QueryParser(params); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Failed to parse VINs",
		})
	}

	localLog := v.logger.With().Str(logfields.FunctionName, "GetDisconnectStatusForVins").Interface("validVins", params.Vins).Logger()
	localLog.Debug().Interface("vins", params.Vins).Msg("Checking Disconnect Status for Vins")

	validVins := make([]string, 0, len(params.Vins))
	for _, vin := range params.Vins {
		strippedVin := strings.TrimSpace(vin)
		if v.isValidVin(strippedVin) {
			validVins = append(validVins, strippedVin)
		}
	}

	if len(validVins) != len(params.Vins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Invalid VINs provided",
		})
	}

	compactedVins := slices.Compact(validVins)
	if len(validVins) != len(compactedVins) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "Duplicated VINs",
		})
	}

	localLog.Debug().Interface("validVins", validVins).Msgf("Got %d valid VINs", len(validVins))

	statuses := make([]VinStatus, 0, len(validVins))

	if len(validVins) > 0 {
		dbVins, err := v.vs.GetVehiclesByVins(c.Context(), validVins)
		if err != nil {
			if errors.Is(err, service.ErrVehicleNotFound) {
				return fiber.NewError(fiber.StatusNotFound, "Could not find Vehicles")
			}

			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "Failed to load vehicles from Database",
			})
		}

		indexedVins := make(map[string]*dbmodels.Vin)
		for _, vin := range dbVins {
			indexedVins[vin.Vin] = vin
		}

		for _, vin := range validVins {
			dbVin, ok := indexedVins[vin]
			if !ok {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  "Unknown",
					Details: "Unknown",
				})
			} else {
				statuses = append(statuses, VinStatus{
					Vin:     vin,
					Status:  onboarding.GetDisconnectStatus(dbVin.OnboardingStatus),
					Details: onboarding.GetDetailedStatus(dbVin.OnboardingStatus),
				})
			}
		}
	}

	return c.JSON(StatusForVinsResponse{
		Statuses: statuses,
	})
}

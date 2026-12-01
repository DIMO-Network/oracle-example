package onboarding

import (
	"github.com/DIMO-Network/oracle-example/internal/config"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/ethereum/go-ethereum/common"
	"github.com/rs/zerolog"
)

type VendorCapabilityStatus struct {
	VIN    string `json:"vin"`
	Status string `json:"status"`
}

type VendorConnectionStatus struct {
	VIN        string `json:"vin"`
	ExternalID string `json:"externalId"`
	Status     string `json:"status"`
}

type VendorOnboardingAPI interface {
	// Validate checks the VINs can be connected, and that the owner, the DIMO wallet
	// onboarding them, may connect them: a VIN is only onboarded for a wallet whose
	// account in your system has that vehicle. Without that check, anyone who knows a
	// VIN could onboard it and receive its data.
	Validate(owner common.Address, vins []string) ([]VendorCapabilityStatus, error)
	Connect(vins []string) ([]VendorConnectionStatus, error)
	Disconnect(vins []string) ([]VendorConnectionStatus, error)
}

type ExternalOnboardingService struct {
	settings          *config.Settings
	db                *service.Vehicle
	logger            *zerolog.Logger
	enrollmentChannel chan models.OperationMessage
}

func NewExternalOnboardingService(settings *config.Settings, db *service.Vehicle, logger *zerolog.Logger, enrollmentChannel chan models.OperationMessage) *ExternalOnboardingService {
	return &ExternalOnboardingService{
		settings:          settings,
		db:                db,
		logger:            logger,
		enrollmentChannel: enrollmentChannel,
	}
}

func (s *ExternalOnboardingService) Validate(owner common.Address, vins []string) ([]VendorCapabilityStatus, error) {
	s.logger.Debug().Str("owner", owner.Hex()).Strs("vins", vins).Msg("vendor.Validate")

	result := make([]VendorCapabilityStatus, 0, len(vins))

	// Here should be any logic / API calls for external vendor system validity check (check if vehicle is capable of vendor connection)
	// and that the owner's account in the vendor system has each VIN (answer "notCapable" otherwise)

	for _, vin := range vins {
		result = append(result, VendorCapabilityStatus{
			VIN:    vin,
			Status: "capable",
		})
	}

	return result, nil
}

func (s *ExternalOnboardingService) Connect(vins []string) ([]VendorConnectionStatus, error) {
	s.logger.Debug().Strs("vins", vins).Msg("vendor.Connect")

	result := make([]VendorConnectionStatus, 0, len(vins))

	// Here should be any logic / API calls for external vendor system connection

	for _, vin := range vins {
		result = append(result, VendorConnectionStatus{
			VIN:        vin,
			Status:     "succeeded",
			ExternalID: "",
		})
	}

	return result, nil
}

func (s *ExternalOnboardingService) Disconnect(vins []string) ([]VendorConnectionStatus, error) {
	s.logger.Debug().Strs("vins", vins).Msg("vendor.Disconnect")

	result := make([]VendorConnectionStatus, 0, len(vins))

	// Here should be any logic / API calls for external vendor system connection removal

	for _, vin := range vins {
		result = append(result, VendorConnectionStatus{
			VIN:        vin,
			Status:     "succeeded",
			ExternalID: "",
		})
	}

	return result, nil
}

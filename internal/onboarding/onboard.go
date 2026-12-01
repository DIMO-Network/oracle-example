package onboarding

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/DIMO-Network/go-transactions"
	registry "github.com/DIMO-Network/go-transactions/contracts"
	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/go-zerodev/account"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	signer "github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/friendsofgo/errors"
	"github.com/riverqueue/river"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
	"github.com/volatiletech/sqlboiler/v4/queries"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

func NewTransactionsClient(settings *config.Settings) (*transactions.Client, error) {
	if settings.RPCURL.String() == "" {
		return nil, errors.New("invalid configuration: missing RPC URL")
	}
	if settings.PaymasterURL.String() == "" {
		return nil, errors.New("invalid configuration: missing Paymaster URL")
	}
	if settings.BundlerURL.String() == "" {
		return nil, errors.New("invalid configuration: missing Bundler URL")
	}
	if len(settings.RegistryAddress.Bytes()) == 0 {
		return nil, errors.New("invalid configuration: missing Registry address")
	}
	if len(settings.VehicleNftAddress.Bytes()) == 0 {
		return nil, errors.New("invalid configuration: missing Vehicle NFT address")
	}
	if len(settings.SyntheticNftAddress.Bytes()) == 0 {
		return nil, errors.New("invalid configuration: missing Synthetic NFT address")
	}
	if settings.ChainID == 0 {
		return nil, errors.New("invalid configuration: missing ChainID")
	}
	if len(settings.DeveloperAAWalletAddress.Bytes()) == 0 {
		return nil, errors.New("invalid configuration: missing Developer AA wallet address")
	}
	pk, err := crypto.HexToECDSA(settings.DeveloperPK)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load developer private key")
	}

	trConfig := transactions.ClientConfig{
		AccountAddress:           settings.DeveloperAAWalletAddress,
		AccountPK:                pk,
		RpcURL:                   &settings.RPCURL,
		PaymasterURL:             &settings.PaymasterURL,
		BundlerURL:               &settings.BundlerURL,
		ChainID:                  new(big.Int).SetInt64(settings.ChainID),
		RegistryAddress:          settings.RegistryAddress,
		VehicleIdAddress:         settings.VehicleNftAddress,
		SyntheticDeviceIdAddress: settings.SyntheticNftAddress,
	}

	transactionsClient, err := transactions.NewClient(&trConfig)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create transactions client")
	}
	if err := boundRPCCalls(transactionsClient, rpcTimeout); err != nil {
		return nil, errors.Wrap(err, "failed to create transactions client")
	}

	return transactionsClient, nil
}

// rpcTimeout bounds each call to the RPC node, the bundler and the paymaster.
// go-zerodev makes its calls with context.Background(), over go-ethereum HTTP
// clients that have no timeout, so a node that stopped answering hung a mint's
// send for good: past River's job timeout and its rescuer, after which mint
// recovery and the SD wallet index cool-down take the mint for dead.
var rpcTimeout = 60 * time.Second

// boundRPCCalls rebuilds the transactions client's go-zerodev client on RPC
// clients whose every call is bounded by timeout. go-zerodev dials its own
// clients and takes no HTTP client, so the client is rebuilt from its exported
// parts the way zerodev.NewClient builds it, keeping its receipt polling.
func boundRPCCalls(tr *transactions.Client, timeout time.Duration) error {
	config := tr.Config
	httpClient := &http.Client{Timeout: timeout}
	dial := func(endpoint *url.URL) (*rpc.Client, error) {
		return rpc.DialOptions(context.Background(), endpoint.String(), rpc.WithHTTPClient(httpClient))
	}

	network, err := dial(config.RpcURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RPC: %w", err)
	}
	paymaster, err := dial(config.PaymasterURL)
	if err != nil {
		return fmt.Errorf("failed to connect to Paymaster: %w", err)
	}
	bundler, err := dial(config.BundlerURL)
	if err != nil {
		return fmt.Errorf("failed to connect to Bundler: %w", err)
	}
	entryPoint, err := zerodev.NewEntrypoint07(network, config.ChainID)
	if err != nil {
		return fmt.Errorf("failed to initialize entrypoint: %w", err)
	}
	paymasterClient, err := zerodev.NewPaymasterClient(paymaster, entryPoint, config.ChainID)
	if err != nil {
		return fmt.Errorf("failed to initialize paymaster client: %w", err)
	}
	bundlerClient, err := zerodev.NewBundlerClient(bundler, entryPoint, config.ChainID)
	if err != nil {
		return fmt.Errorf("failed to initialize bundler client: %w", err)
	}
	signer, err := account.NewSmartAccountPrivateKeySigner(network, config.AccountAddress, config.AccountPK)
	if err != nil {
		return fmt.Errorf("failed to initialize signer: %w", err)
	}

	unbounded := tr.ZerodevClient
	bounded := &zerodev.Client{
		Signer:                signer,
		EntryPoint:            entryPoint,
		PaymasterClient:       paymasterClient,
		BundlerClient:         bundlerClient,
		ChainID:               config.ChainID,
		ReceiptPollingDelay:   unbounded.ReceiptPollingDelay,
		ReceiptPollingRetries: unbounded.ReceiptPollingRetries,
	}
	bounded.RpcClients.Network = network
	bounded.RpcClients.Paymaster = paymaster
	bounded.RpcClients.Bundler = bundler

	tr.ZerodevClient = bounded
	tr.ZerodevSigner = signer
	unbounded.RpcClients.Network.Close()
	unbounded.RpcClients.Paymaster.Close()
	unbounded.RpcClients.Bundler.Close()
	return nil
}

type OnboardingSacd struct {
	Grantee     common.Address
	Permissions *big.Int
	Expiration  *big.Int
	Source      string
}

type OnboardingArgs struct {
	Owner     common.Address    `json:"owner"`
	VIN       string            `json:"vin" river:"unique"`
	TypedData *signer.TypedData `json:"typedData"`
	Signature hexutil.Bytes     `json:"signature"`
	Sacd      *OnboardingSacd   `json:"sacd,omitempty"`
}

func (a OnboardingArgs) Kind() string {
	return "onboard"
}

// InsertOpts: a mint job runs once, since a retry could mint again, and a VIN has
// one mint job queued or working at a time. A second one, from a double submit
// say, is skipped as a duplicate: it would race the first, and save the record it
// read before the first minted over the mint.
func (a OnboardingArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: liveJobStates,
		},
	}
}

// mintTransactor is the part of the transactions client the worker uses.
type mintTransactor interface {
	GetMintVehicleAndSDTypedData(integrationNode *big.Int) *signer.TypedData
	GetMintVehicleAndSDTypedDataV2(connectionID *big.Int) *signer.TypedData
	GetMintSDTypedData(integrationNode *big.Int, vehicleNode *big.Int) *signer.TypedData
	GetMintSDTypedDataV2(connectionID *big.Int, vehicleNode *big.Int) *signer.TypedData
	MintVehicleAndSDWithDD(data *registry.MintVehicleAndSdWithDdInput, waitForReceipt bool, getResult bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error)
	MintVehicleAndSDWithDDAndSACD(data *registry.MintVehicleAndSdWithDdInput, sacdInput registry.SacdInput, waitForReceipt bool, getResult bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error)
	MintSD(data *registry.MintSyntheticDeviceInput, waitForReceipt bool, getResult bool) (*zerodev.UserOperationResult, *transactions.MintSDResult, error)
}

type OnboardingWorker struct {
	settings *config.Settings
	logger   zerolog.Logger
	identity service.IdentityAPI
	dbs      *db.Store
	tr       mintTransactor
	chain    MintLookup
	ws       service.SDWalletsAPI
	m        sync.RWMutex
	vendor   VendorOnboardingAPI

	river.WorkerDefaults[OnboardingArgs]
}

func NewOnboardingWorker(settings *config.Settings, logger zerolog.Logger, identity service.IdentityAPI, dbs *db.Store, tr *transactions.Client, ws service.SDWalletsAPI, vendor VendorOnboardingAPI) *OnboardingWorker {
	return &OnboardingWorker{
		settings: settings,
		logger:   logger,
		identity: identity,
		dbs:      dbs,
		tr:       tr,
		chain:    NewRegistryMintLookup(tr),
		ws:       ws,
		vendor:   vendor,
	}
}

func (w *OnboardingWorker) Timeout(*river.Job[OnboardingArgs]) time.Duration { return MintJobTimeout }

func (w *OnboardingWorker) Work(ctx context.Context, job *river.Job[OnboardingArgs]) error {
	w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("Minting VIN")

	// Check if the VIN record exists
	record, err := w.GetVinRecord(ctx, job.Args.VIN)
	if err != nil {
		return err
	}

	// The VIN's onboarding may have been taken over since this job was queued.
	if err := checkJobOwner(record, job.Args.Owner); err != nil {
		return err
	}

	if record.OnboardingStatus < OnboardingStatusVendorValidationSuccess {
		return fmt.Errorf("insufficient verification status")
	}

	// Check onboarding status, if successful, just return
	if record.OnboardingStatus == OnboardingStatusMintSuccess && record.ConnectionStatus.String != "failed" {
		return nil
	}

	if IsMintSent(record.OnboardingStatus) {
		// An earlier job sent this VIN's mint and never recorded how it went. The mint
		// below looks for it on chain before sending anything; connecting first would
		// overwrite the status that says it was sent.
		w.logger.Warn().Str(logfields.VIN, job.Args.VIN).Int("onboardingStatus", record.OnboardingStatus).
			Msg("An earlier mint of this VIN was sent and never recorded; looking for it on chain before minting.")
	} else {
		// Connect to external vendor
		record, err = w.ConnectToVendorAndUpdate(ctx, record, job.Args)
		if err != nil {
			return err
		}
	}

	// If there's no Vehicle Token ID, mint all
	reloaded := false
	if !record.VehicleTokenID.Valid {
		w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("No Vehicle Token ID, minting all")
		record, err = w.MintVehicleWithSDAndUpdate(ctx, record, job.Args)
		if err != nil {
			return err
		}
		// The mint reloaded the record.
		reloaded = true
	}

	// If only SD token ID is missing, mint SD
	if !record.SyntheticTokenID.Valid {
		w.logger.Debug().Str(logfields.VIN, job.Args.VIN).Msg("No Synthetic Device Token ID, minting SD")
		_, err = w.MintSDAndUpdate(ctx, record, job.Args)
		if err != nil {
			return err
		}
	} else {
		// With the token IDs the mint reloaded: should the mint's own save have
		// failed, MintSuccess isn't saved without them. A record the job read when
		// it started has them from the database already.
		record.OnboardingStatus = OnboardingStatusMintSuccess
		err = w.save(ctx, record, job.Args, reloaded, mintColumns(reloaded)...)
		if err != nil {
			return err
		}
	}

	return nil
}

func (w *OnboardingWorker) GetVinRecord(ctx context.Context, vinToSearch string) (*dbmodels.Vin, error) {
	vin, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(vinToSearch)).One(ctx, w.dbs.DBS().Reader)

	if err != nil {
		return nil, err
	}

	return vin, nil
}

// integrationOrConnectionID is the node the SD is minted under: the connection, or
// the integration on older setups.
func (w *OnboardingWorker) integrationOrConnectionID() (*big.Int, error) {
	tokenID := w.settings.IntegrationTokenID
	if w.settings.EnableMintingWithConnectionTokenID {
		tokenID = w.settings.ConnectionTokenID
	}
	id, ok := new(big.Int).SetString(tokenID, 10)
	if !ok {
		return nil, fmt.Errorf("invalid integration or connection token ID %q", tokenID)
	}
	return id, nil
}

func (w *OnboardingWorker) MintVehicleWithSDAndUpdate(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs) (_ *dbmodels.Vin, err error) {
	// make sure we save status update, and once mint has reloaded the record its
	// token IDs and SD wallet index, even once River has cancelled the job: a mint
	// it sent must be recorded. A failed save fails the job, unless it failed
	// already.
	reloaded := false
	defer (func() {
		saveCtx, cancel := afterSendContext(ctx)
		defer cancel()
		if saveErr := w.save(saveCtx, record, args, reloaded, mintColumns(reloaded)...); err == nil {
			err = saveErr
		}
	})()

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Minting Vehicle with SD")

	deviceDefinition, err := w.identity.FetchDeviceDefinitionByID(record.DeviceDefinitionID.String)
	if err != nil {
		w.logger.Error().Err(err).Msg("Failed to fetch device definition")
		return nil, mintNotSent(record, err)
	}

	integrationOrConnectionID, err := w.integrationOrConnectionID()
	if err != nil {
		w.logger.Error().Err(err).Msg("Failed to set integration or connection token ID")
		return nil, mintNotSent(record, err)
	}

	reloaded, err = w.mint(ctx, record, args, func(sdIndex uint32, sdAddress common.Address) (sendMint, error) {
		if record.VehicleTokenID.Valid {
			return nil, fmt.Errorf("the record got vehicle %d while its mint waited", record.VehicleTokenID.Int64)
		}

		var sdTypedData *signer.TypedData
		if w.settings.EnableMintingWithConnectionTokenID {
			sdTypedData = w.tr.GetMintVehicleAndSDTypedDataV2(integrationOrConnectionID)
		} else {
			sdTypedData = w.tr.GetMintVehicleAndSDTypedData(integrationOrConnectionID)
		}

		sdSignature, err := w.ws.SignTypedData(*sdTypedData, sdIndex)
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to sign SD typed data")
			return nil, err
		}

		mintInput := registry.MintVehicleAndSdWithDdInput{
			Owner:               args.Owner,
			VehicleOwnerSig:     args.Signature,
			ManufacturerNode:    new(big.Int).SetUint64(deviceDefinition.Manufacturer.TokenID),
			IntegrationNode:     integrationOrConnectionID,
			DeviceDefinitionId:  deviceDefinition.DeviceDefinitionID,
			SyntheticDeviceAddr: sdAddress,
			SyntheticDeviceSig:  sdSignature,
			AttrInfoPairsDevice: make([]registry.AttributeInfoPair, 0),
			AttrInfoPairsVehicle: []registry.AttributeInfoPair{
				{
					Attribute: "Make",
					Info:      deviceDefinition.Manufacturer.Name,
				},
				{
					Attribute: "Model",
					Info:      deviceDefinition.Model,
				},
				{
					Attribute: "Year",
					Info:      strconv.Itoa(deviceDefinition.Year),
				},
			},
		}
		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.FunctionName, "MintVehicleWithSDAndUpdate").
			Interface("mintInput", mintInput).Msg("Minting Vehicle with SD Input")

		if args.Sacd == nil {
			return func() (*big.Int, *big.Int, error) {
				_, result, err := w.tr.MintVehicleAndSDWithDD(&mintInput, true, true)
				if err != nil || result == nil {
					return nil, nil, err
				}
				return result.VehicleId, result.SyntheticDeviceNode, nil
			}, nil
		}

		sacdInput := registry.SacdInput{
			Grantee:     args.Sacd.Grantee,
			Permissions: args.Sacd.Permissions,
			Expiration:  args.Sacd.Expiration,
		}

		w.logger.Debug().Str(logfields.VIN, args.VIN).Str(logfields.FunctionName, "MintVehicleWithSDAndUpdate").
			Interface("sacd", sacdInput).Msg("SACD provided")

		return func() (*big.Int, *big.Int, error) {
			_, result, err := w.tr.MintVehicleAndSDWithDDAndSACD(&mintInput, sacdInput, true, true)
			if err != nil || result == nil {
				return nil, nil, err
			}
			return result.VehicleId, result.SyntheticDeviceNode, nil
		}, nil
	})
	if err != nil {
		return nil, err
	}

	w.logger.Debug().Str(logfields.VIN, args.VIN).Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Msg("Vehicle minted")
	w.logger.Debug().Str(logfields.VIN, args.VIN).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).Msg("SD minted")

	return record, nil
}

func (w *OnboardingWorker) MintSDAndUpdate(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs) (vinRecord *dbmodels.Vin, err error) {
	// make sure we save status update, and once mint has reloaded the record its
	// token IDs and SD wallet index, even once River has cancelled the job: a mint
	// it sent must be recorded. A failed save fails the job, unless it failed
	// already.
	reloaded := false
	defer (func() {
		saveCtx, cancel := afterSendContext(ctx)
		defer cancel()
		if saveErr := w.save(saveCtx, record, args, reloaded, mintColumns(reloaded)...); err == nil {
			err = saveErr
		}
	})()

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Minting SD")

	integrationOrConnectionID, err := w.integrationOrConnectionID()
	if err != nil {
		w.logger.Error().Err(err).Msg("Failed to set integration or connection token ID")
		return nil, mintNotSent(record, err)
	}

	reloaded, err = w.mint(ctx, record, args, func(sdIndex uint32, sdAddress common.Address) (sendMint, error) {
		if !record.VehicleTokenID.Valid {
			return nil, errors.New("the record lost its vehicle while its mint waited")
		}
		vehicleNode := big.NewInt(record.VehicleTokenID.Int64)

		var sdTypedData *signer.TypedData
		if w.settings.EnableMintingWithConnectionTokenID {
			sdTypedData = w.tr.GetMintSDTypedDataV2(integrationOrConnectionID, vehicleNode)
		} else {
			sdTypedData = w.tr.GetMintSDTypedData(integrationOrConnectionID, vehicleNode)
		}

		sdSignature, err := w.ws.SignTypedData(*sdTypedData, sdIndex)
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to sign SD typed data")
			return nil, err
		}

		mintInput := registry.MintSyntheticDeviceInput{
			VehicleOwnerSig:     args.Signature,
			SyntheticDeviceAddr: sdAddress,
			SyntheticDeviceSig:  sdSignature,
			AttrInfoPairs:       make([]registry.AttributeInfoPair, 0),
			IntegrationNode:     integrationOrConnectionID,
			VehicleNode:         vehicleNode,
		}

		return func() (*big.Int, *big.Int, error) {
			_, result, err := w.tr.MintSD(&mintInput, true, true)
			if err != nil || result == nil {
				return nil, nil, err
			}
			return nil, result.SyntheticDeviceNode, nil
		}, nil
	})
	if err != nil {
		return nil, err
	}

	w.logger.Debug().Str(logfields.VIN, args.VIN).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).Msg("SD minted")

	return record, nil
}

// sendMint sends a prepared mint's user operation. It returns the minted vehicle,
// if the mint made one, and SD, or no SD if the receipt was lost.
type sendMint func() (vehicleTokenID, sdTokenID *big.Int, err error)

// mint runs the record's mint, made by prepare for the SD wallet index and its
// address, at most once. The SD address does that: the registry mints an address
// only once, and a record keeps the SD wallet index it was first given until its
// mint is recorded, so every mint of the record, from any job, sends the same
// address. A mint already on chain is recorded instead of sent again.
//
// It runs under w.m, so mints go one at a time, and saves the record MintPending,
// with its wallet index, right before it sends. A job killed after that leaves a
// record that says a mint may be on chain; one killed before it, waiting on w.m
// say, leaves a record that says nothing was sent. MintRecovery settles both.
//
// It reloads the record first, and reports whether it did: until then the record
// is what the job read when it started, which may be stale. Another wallet may
// have taken the VIN's onboarding over since: the job is then cancelled, with
// nothing sent. The record stays the job's until the mint is sent, since only a
// record with no SD wallet index can be taken over, and marking the mint sent
// checks the record is still the job's.
func (w *OnboardingWorker) mint(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs, prepare func(sdIndex uint32, sdAddress common.Address) (sendMint, error)) (bool, error) {
	w.m.Lock()
	defer w.m.Unlock()

	// Another job for the VIN may have minted while this one waited.
	current, err := dbmodels.FindVin(ctx, w.dbs.DBS().Writer, args.VIN)
	if err != nil {
		return false, mintNotSent(record, fmt.Errorf("failed to reload VIN record: %w", err))
	}
	*record = *current
	if record.OnboardingStatus == OnboardingStatusMintSuccess && record.SyntheticTokenID.Valid {
		return true, nil
	}
	if err := checkJobOwner(record, args.Owner); err != nil {
		return true, err
	}
	// River cancels a job at its timeout. This one may have waited that long, and
	// past it recovery takes the job for dead.
	if err := ctx.Err(); err != nil {
		return true, mintNotSent(record, err)
	}

	sdIndex, err := w.sdWalletIndex(ctx, record, args)
	if err != nil {
		return true, mintNotSent(record, err)
	}
	sdAddress, err := w.ws.GetAddress(sdIndex)
	if err != nil {
		w.logger.Error().Err(err).Msg("Failed to get SD wallet address")
		return true, mintNotSent(record, err)
	}
	logger := w.logger.With().Str(logfields.VIN, args.VIN).Uint32("walletIndex", sdIndex).Str("sdAddress", sdAddress.Hex()).Logger()

	// An earlier job may have sent this mint and died, or lost its receipt.
	if found, err := RecordChainMint(ctx, w.chain, record, sdAddress); err != nil || found {
		if err != nil {
			logger.Error().Err(err).Msg("Failed to look for the mint on chain; not minting.")
			return true, mintNotSent(record, err)
		}
		logger.Warn().Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
			Msg("Mint is on chain already; recorded it instead of minting again.")
		return true, nil
	}

	send, err := prepare(sdIndex, sdAddress)
	if err != nil {
		return true, mintNotSent(record, err)
	}

	if err := w.markMintSent(ctx, record, args); err != nil {
		return true, mintNotSent(record, err)
	}

	vehicleTokenID, sdTokenID, err := send()
	if err == nil && sdTokenID != nil {
		if vehicleTokenID != nil {
			record.VehicleTokenID = null.Int64From(vehicleTokenID.Int64())
		}
		record.SyntheticTokenID = null.Int64From(sdTokenID.Int64())
		record.OnboardingStatus = OnboardingStatusMintSuccess
		return true, nil
	}

	// The mint may be on chain all the same: its receipt was lost, or the send
	// failed after the bundler took it, or another mint of this address landed first.
	lookupCtx, cancel := afterSendContext(ctx)
	defer cancel()
	found, lookupErr := RecordChainMint(lookupCtx, w.chain, record, sdAddress)
	if found {
		logger.Warn().AnErr("mintError", err).Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
			Msg("Mint didn't return its result, but it's on chain; recorded it.")
		return true, nil
	}
	if lookupErr != nil {
		logger.Error().Err(lookupErr).Msg("Failed to look for the mint on chain.")
	}
	if err != nil {
		// The record keeps its wallet index: should this mint land after all, the
		// next one sends the same SD address and can't land too.
		logger.Error().Err(err).Msg("Failed to mint")
		record.OnboardingStatus = OnboardingStatusMintFailure
		return true, err
	}
	return true, w.markMintResultUnknown(record, args, sdIndex, sdAddress)
}

// markMintSent saves the record MintPending, with its SD wallet index, right
// before its mint is sent. It refuses a record that changed since the mint
// reloaded it: another wallet took the onboarding over, which cancels the job,
// another job minted it, or its vehicle or SD wallet index changed. The record is
// then what the database has, so the job's saves don't undo the change.
func (w *OnboardingWorker) markMintSent(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs) error {
	err := w.withLockedRecord(ctx, record.Vin, func(tx *sql.Tx, current *dbmodels.Vin) error {
		refused := checkJobOwner(current, args.Owner)
		switch {
		case refused != nil:
		case current.OnboardingStatus == OnboardingStatusMintSuccess:
			refused = errors.New("the VIN was minted while its mint was prepared")
		case current.VehicleTokenID != record.VehicleTokenID || current.WalletIndex != record.WalletIndex:
			refused = errors.New("the VIN's record changed while its mint was prepared")
		}
		if refused != nil {
			*record = *current
			return refused
		}
		_, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(record.Vin)).UpdateAll(ctx, tx, dbmodels.M{
			dbmodels.VinColumns.OnboardingStatus: OnboardingStatusMintPending,
			dbmodels.VinColumns.WalletIndex:      record.WalletIndex,
		})
		return err
	})
	if err != nil {
		w.logger.Error().Err(err).Str(logfields.VIN, args.VIN).Msg("Failed to mark the mint sent")
		return fmt.Errorf("failed to mark the mint sent: %w", err)
	}
	record.OnboardingStatus = OnboardingStatusMintPending
	return nil
}

// mintNotSent ends a mint attempt that sent nothing. The record is marked failed,
// unless an earlier job marked it sent: that mint may be on chain, which the next
// mint or MintRecovery looks for.
func mintNotSent(record *dbmodels.Vin, err error) error {
	if !IsMintSent(record.OnboardingStatus) {
		record.OnboardingStatus = OnboardingStatusMintFailure
	}
	return err
}

// afterSendTimeout bounds the chain lookup and save that follow a mint's send.
const afterSendTimeout = 30 * time.Second

// afterSendContext is for what follows a mint's send: it outlives River cancelling
// the job, since a mint that was sent has to be recorded.
func afterSendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), afterSendTimeout)
}

// sdWalletIndex returns the record's SD wallet index, allocating one if the record
// has none. A new index is saved right away, unless a concurrent job for the VIN
// saved one first, which this job then uses too. It's saved only while the record
// is the job's: if another wallet took the onboarding over, the job is cancelled.
func (w *OnboardingWorker) sdWalletIndex(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs) (uint32, error) {
	if record.WalletIndex.Valid {
		return uint32(record.WalletIndex.Int64), nil
	}

	next, err := w.GetNextSDWalletIndex(ctx)
	if err != nil {
		w.logger.Error().Err(err).Msg("Failed to get next SD wallet index")
		return 0, err
	}

	index := null.Int64From(int64(next.NextVal))
	err = w.withLockedRecord(ctx, record.Vin, func(tx *sql.Tx, current *dbmodels.Vin) error {
		if err := checkJobOwner(current, args.Owner); err != nil {
			return err
		}
		if current.WalletIndex.Valid {
			index = current.WalletIndex
			return nil
		}
		_, err := dbmodels.Vins(dbmodels.VinWhere.Vin.EQ(record.Vin)).UpdateAll(ctx, tx, dbmodels.M{dbmodels.VinColumns.WalletIndex: index})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("failed to save SD wallet index: %w", err)
	}

	record.WalletIndex = index
	return uint32(index.Int64), nil
}

func (w *OnboardingWorker) ConnectToVendorAndUpdate(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs) (_ *dbmodels.Vin, err error) {
	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Connecting to vendor")

	// make sure we save status update; a failed save fails the job, unless it
	// failed already
	defer (func() {
		if saveErr := w.save(ctx, record, args, false, dbmodels.VinColumns.OnboardingStatus); err == nil {
			err = saveErr
		}
	})()

	record.OnboardingStatus = OnboardingStatusConnectUnknown

	if w.settings.EnableVendorConnection {
		connection, err := w.vendor.Connect([]string{args.VIN})
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to connect to vendor")
			record.OnboardingStatus = OnboardingStatusConnectFailure
			return nil, err
		}

		record.ConnectionStatus = null.String{String: "succeeded", Valid: true}
		record.DisconnectionStatus = null.String{String: "", Valid: false}
		err = w.save(ctx, record, args, false, dbmodels.VinColumns.ConnectionStatus, dbmodels.VinColumns.DisconnectionStatus)
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to update connection status")
			record.OnboardingStatus = OnboardingStatusConnectFailure
			return nil, err
		}

		w.logger.Debug().Str(logfields.VIN, args.VIN).Interface("connection-result", connection).Msg("Vendor connected")
	} else {
		w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("Vendor connection is disabled, skipping")
		record.ConnectionStatus = null.String{String: "succeeded", Valid: true}
		record.DisconnectionStatus = null.String{String: "", Valid: false}
		err := w.save(ctx, record, args, false, dbmodels.VinColumns.ConnectionStatus, dbmodels.VinColumns.DisconnectionStatus)
		if err != nil {
			w.logger.Error().Err(err).Msg("Failed to update connection status")
			record.OnboardingStatus = OnboardingStatusConnectFailure
			return nil, err
		}
	}

	record.OnboardingStatus = OnboardingStatusConnectSuccess

	return record, nil
}

// errMintResultUnknown: the mint was sent, but its result didn't come back.
var errMintResultUnknown = errors.New("mint sent but its result is unknown")

// markMintResultUnknown handles a mint that returned no error and no result, and
// isn't on chain yet. The transactions client does that when the user operation
// was sent but its receipt poll failed, so the mint may still land: the worker used
// to dereference the missing result and panic. The record is parked at MintUnknown,
// which isn't resubmitted, with its SD wallet index saved: MintRecovery looks the
// SD up on chain by its address once the job is done.
func (w *OnboardingWorker) markMintResultUnknown(record *dbmodels.Vin, args OnboardingArgs, sdIndex uint32, sdAddress common.Address) error {
	record.WalletIndex = null.Int64From(int64(sdIndex))
	record.OnboardingStatus = OnboardingStatusMintUnknown
	w.logger.Error().
		Str(logfields.VIN, args.VIN).
		Str("sdAddress", sdAddress.Hex()).
		Uint32("walletIndex", sdIndex).
		Msg("Mint sent but its result was lost; not retrying. Mint recovery looks the SD up by its address.")
	return errMintResultUnknown
}

type SDWalletIndex struct {
	NextVal uint32 `boil:"nextval"`
}

// GetNextSDWalletIndex takes the next SD wallet index from its sequence. nextval
// writes, so it runs on the writer: a read replica refuses it.
func (w *OnboardingWorker) GetNextSDWalletIndex(ctx context.Context) (*SDWalletIndex, error) {
	index := SDWalletIndex{}
	qry := fmt.Sprintf("SELECT nextval('%s.sd_wallet_index_seq');", w.settings.DB.Name)
	if err := queries.Raw(qry).Bind(ctx, w.dbs.DBS().Writer, &index); err != nil {
		w.logger.Error().Err(err).Msg("Failed to get next SD wallet index")
		return nil, err
	}

	return &index, nil
}

// mintColumns are the columns a mint job saves. Until mint reloads the record, it
// is what the job read when it started, which may be stale: its token IDs and SD
// wallet index are left out, since saving them could erase another job's mint.
func mintColumns(reloaded bool) []string {
	if !reloaded {
		return []string{dbmodels.VinColumns.OnboardingStatus}
	}
	return []string{dbmodels.VinColumns.OnboardingStatus, dbmodels.VinColumns.VehicleTokenID, dbmodels.VinColumns.SyntheticTokenID, dbmodels.VinColumns.WalletIndex}
}

// save saves the record's columns, unless the record is no longer the job's:
// another wallet took the onboarding over since the job was queued, which cancels
// the job. It never moves a record off MintSuccess: the job may have read the
// record before another job for the VIN minted it, and saving its status would
// undo that mint. Nor, until mint has reloaded the record, off a disconnect or a
// burn: a job that reconnects a minted VIN may have read it before a disconnect
// burned its SD. A mint of a new SD for a disconnected VIN moves it off its burn
// once the mint reloaded it, when it marks the mint sent.
func (w *OnboardingWorker) save(ctx context.Context, record *dbmodels.Vin, args OnboardingArgs, reloaded bool, columns ...string) error {
	err := w.withLockedRecord(ctx, record.Vin, func(tx *sql.Tx, current *dbmodels.Vin) error {
		if err := checkJobOwner(current, args.Owner); err != nil {
			return err
		}
		if slices.Contains(columns, dbmodels.VinColumns.OnboardingStatus) && current.OnboardingStatus != record.OnboardingStatus {
			switch {
			case current.OnboardingStatus == OnboardingStatusMintSuccess && record.OnboardingStatus != OnboardingStatusMintSuccess:
				w.logger.Info().Str(logfields.VIN, args.VIN).Int("onboardingStatus", record.OnboardingStatus).
					Msg("VIN is minted; left its record at MintSuccess.")
				return nil
			case !reloaded && IsDisconnectedOrBurned(current.OnboardingStatus):
				w.logger.Info().Str(logfields.VIN, args.VIN).Int("onboardingStatus", record.OnboardingStatus).Int("currentStatus", current.OnboardingStatus).
					Msg("VIN was disconnected or burned since the job read it; left its record as it is.")
				return nil
			}
		}
		_, err := record.Update(ctx, tx, boil.Whitelist(columns...))
		return err
	})
	var cancelled *river.JobCancelError
	if errors.As(err, &cancelled) {
		w.logger.Info().Err(err).Str(logfields.VIN, args.VIN).Msg("VIN's onboarding was taken over; left its record as it is.")
		return err
	}
	if err != nil {
		w.logger.Error().Err(err).Str(logfields.VIN, args.VIN).Msg("Failed to update VIN record")
		return fmt.Errorf("failed to update VIN record: %w", err)
	}

	w.logger.Debug().Str(logfields.VIN, args.VIN).Msg("VIN record updated")

	return nil
}

// withLockedRecord runs fn in a transaction with the VIN's record as the database
// has it, locked against other writes until fn returns. An error from fn rolls
// the transaction back.
func (w *OnboardingWorker) withLockedRecord(ctx context.Context, vin string, fn func(tx *sql.Tx, current *dbmodels.Vin) error) error {
	return withLockedRecord(ctx, w.dbs, w.logger, vin, fn)
}

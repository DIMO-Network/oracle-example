package onboarding

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/DIMO-Network/go-transactions"
	registry "github.com/DIMO-Network/go-transactions/contracts"
	"github.com/DIMO-Network/go-transactions/contracts/sdid"
	"github.com/DIMO-Network/go-transactions/contracts/vehicleid"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/logfields"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/volatiletech/null/v8"
)

// MintJobTimeout is how long River lets a mint job run before cancelling it.
const MintJobTimeout = 30 * time.Minute

// MintJobDeadAfter is how long after it started a mint job still marked running is
// taken for dead. A killed pod leaves its job running, with no error handler and
// no log, until River's rescuer discards it; the app sets the rescuer to this
// too, so a dead job stops holding its VIN's mint job slot as recovery settles
// its record. A live job can still be running then: a mint it sent just before
// MintJobTimeout polls for its receipt 24 times, 10s apart, each call taking up
// to rpcTimeout. Taking it for dead is safe all the same. No job sends a mint once
// past MintJobTimeout. And a record whose mint may have been sent keeps its SD
// wallet index, so any later mint of the VIN sends the same SD address, which the
// registry mints once, and finds a late mint on chain before it sends. The 10
// minutes past MintJobTimeout cover a receipt that comes back as usual.
const MintJobDeadAfter = MintJobTimeout + jobDeadSlack

// jobDeadSlack is how long past its timeout a job still marked running is taken
// for dead.
const jobDeadSlack = 10 * time.Minute

// BurnJobTimeout is how long River lets a disconnect or delete job run before
// cancelling it.
const BurnJobTimeout = 30 * time.Minute

// BurnJobDeadAfter is how long after it started a disconnect or delete job still
// marked running is taken for dead.
const BurnJobDeadAfter = BurnJobTimeout + jobDeadSlack

// JobDead reports whether the job is one a killed pod left marked running: it
// started longer ago than deadAfter, its kind's timeout plus slack. Until River's
// rescuer discards it, it holds its VIN's unique job slot.
func JobDead(job *rivertype.JobRow, deadAfter time.Duration) bool {
	return job.State == rivertype.JobStateRunning && job.AttemptedAt != nil && time.Since(*job.AttemptedAt) >= deadAfter
}

// isMintInFlight reports whether the status is one a mint job leaves a record in
// before the mint is recorded as succeeded or failed: it connects (40-43), then
// marks the record MintPending right before it sends the mint, and MintUnknown if
// the mint was sent but its receipt was lost.
func isMintInFlight(status int) bool {
	return status >= OnboardingStatusConnectUnknown && status <= OnboardingStatusMintPending && !IsFailure(status)
}

// IsMintSent reports whether a mint job sent the record's mint without recording
// how it went: the mint may be on chain.
func IsMintSent(status int) bool {
	return status == OnboardingStatusMintUnknown || status == OnboardingStatusMintPending
}

// MintJobLive reports whether a mint job for the VIN is queued or still working: a
// job still marked running past MintJobDeadAfter is dead.
func MintJobLive(ctx context.Context, jobs JobLister, vin string) (bool, error) {
	list, err := jobs.JobList(ctx, river.NewJobListParams().
		Kinds(OnboardingArgs{}.Kind()).
		States(liveJobStates...).
		Where("args->>'vin' = @vin", river.NamedArgs{"vin": vin}).
		First(100))
	if err != nil {
		return false, fmt.Errorf("failed to list mint jobs for VIN %s: %w", vin, err)
	}
	for _, job := range list.Jobs {
		if !JobDead(job, MintJobDeadAfter) {
			return true, nil
		}
	}
	return false, nil
}

// RecentMintWindow is how long after its mint job was queued a VIN's vehicle may be
// missing from identity-api only because it isn't indexed yet. identity-api reads
// the chain's contract events, which in prod reach it about 10s after a mint.
const RecentMintWindow = 15 * time.Minute

// HasRecentMintJob reports whether a mint job for the VIN was queued, ran or
// ended within RecentMintWindow, in any state.
func HasRecentMintJob(ctx context.Context, jobs JobLister, vin string) (bool, error) {
	return hasMintJobWithin(ctx, jobs, vin, RecentMintWindow)
}

// mintJobRunning reports whether a mint job for the VIN is marked running, however
// long ago it started.
func mintJobRunning(ctx context.Context, jobs JobLister, vin string) (bool, error) {
	list, err := jobs.JobList(ctx, river.NewJobListParams().
		Kinds(OnboardingArgs{}.Kind()).
		States(rivertype.JobStateRunning).
		Where("args->>'vin' = @vin", river.NamedArgs{"vin": vin}).
		First(1))
	if err != nil {
		return false, fmt.Errorf("failed to list running mint jobs for VIN %s: %w", vin, err)
	}
	return len(list.Jobs) > 0, nil
}

// hasMintJobWithin reports whether a mint job for the VIN was queued, ran or ended
// within the window, in any state. A job's row stays until River's job cleaner
// deletes it, a day after it ended or a week if it failed: long past the window.
func hasMintJobWithin(ctx context.Context, jobs JobLister, vin string, window time.Duration) (bool, error) {
	list, err := jobs.JobList(ctx, river.NewJobListParams().
		Kinds(OnboardingArgs{}.Kind()).
		Where("args->>'vin' = @vin AND greatest(created_at, attempted_at, finalized_at) > now() - make_interval(secs => @window)",
			river.NamedArgs{"vin": vin, "window": window.Seconds()}).
		First(1))
	if err != nil {
		return false, fmt.Errorf("failed to look up recent mint jobs for VIN %s: %w", vin, err)
	}
	return len(list.Jobs) > 0, nil
}

// ChainMint is a vehicle and SD minted on chain.
type ChainMint struct {
	VehicleTokenID   int64
	SyntheticTokenID int64
}

// MintLookup finds a mint on chain by its SD's address. The registry mints an SD
// address only once (DeviceAlreadyRegistered), so the address names one mint.
type MintLookup interface {
	MintBySDAddress(ctx context.Context, sdAddress common.Address) (*ChainMint, error)
}

// VehicleLookup tells whether a vehicle exists on chain.
type VehicleLookup interface {
	// VehicleExists reports whether the vehicle NFT exists: not once it's burned.
	VehicleExists(ctx context.Context, vehicleTokenID int64) (bool, error)
}

// SDLookup reads synthetic devices from chain.
type SDLookup interface {
	// SyntheticDeviceIDByAddress returns the SD the registry has with the address,
	// or 0 if none: a burn deletes its SD's address.
	SyntheticDeviceIDByAddress(ctx context.Context, sdAddress common.Address) (int64, error)
	// SyntheticDeviceExists reports whether the SD's NFT exists: not once it's
	// burned.
	SyntheticDeviceExists(ctx context.Context, sdTokenID int64) (bool, error)
}

// SDBurned reports whether the record's SD is gone from chain. The registry is
// asked for the SD with its SD wallet index's address, as mint recovery does: if
// that's the record's SD, it's on chain. If the address has no SD, or another
// one, the SD was burned, or the index isn't the SD's (one minted elsewhere, say):
// the SD's NFT tells. wallets may be nil, for an SD looked up by its NFT only.
func SDBurned(ctx context.Context, lookup SDLookup, wallets service.SDWalletsAPI, record *dbmodels.Vin) (bool, error) {
	sdTokenID := record.SyntheticTokenID.Int64
	if record.WalletIndex.Valid && wallets != nil {
		sdAddress, err := wallets.GetAddress(uint32(record.WalletIndex.Int64))
		if err != nil {
			return false, fmt.Errorf("failed to get the SD address of wallet index %d: %w", record.WalletIndex.Int64, err)
		}
		id, err := lookup.SyntheticDeviceIDByAddress(ctx, sdAddress)
		if err != nil {
			return false, err
		}
		if id == sdTokenID {
			return false, nil
		}
	}
	exists, err := lookup.SyntheticDeviceExists(ctx, sdTokenID)
	if err != nil {
		return false, err
	}
	return !exists, nil
}

type registryMintLookup struct {
	chain                    ethereum.ContractCaller
	registry                 *registry.Registry
	vehicleID                *vehicleid.Vehicleid
	syntheticDeviceID        *sdid.Sdid
	registryAddress          common.Address
	vehicleIDAddress         common.Address
	syntheticDeviceIDAddress common.Address
}

// NewRegistryMintLookup reads mints from the DIMO registry the transactions client
// mints through, over the client's RPC connection.
func NewRegistryMintLookup(tr *transactions.Client) MintLookup {
	return newRegistryMintLookup(tr)
}

// NewRegistrySDLookup reads SDs from the registry and the SD NFT contract the
// transactions client mints, over the client's RPC connection.
func NewRegistrySDLookup(tr *transactions.Client) SDLookup {
	return newRegistryMintLookup(tr)
}

// NewRegistryVehicleLookup reads vehicles from the vehicle NFT contract the
// transactions client mints, over the client's RPC connection.
func NewRegistryVehicleLookup(tr *transactions.Client) VehicleLookup {
	return newRegistryMintLookup(tr)
}

func newRegistryMintLookup(tr *transactions.Client) *registryMintLookup {
	return &registryMintLookup{
		chain:                    ethclient.NewClient(tr.ZerodevClient.RpcClients.Network),
		registry:                 tr.Registry,
		vehicleID:                tr.VehicleId,
		syntheticDeviceID:        tr.SyntheticDeviceId,
		registryAddress:          tr.RegistryAddress,
		vehicleIDAddress:         tr.VehicleIdAddress,
		syntheticDeviceIDAddress: tr.SyntheticDeviceIdAddress,
	}
}

func (l *registryMintLookup) SyntheticDeviceIDByAddress(ctx context.Context, sdAddress common.Address) (int64, error) {
	out, err := l.call(ctx, l.registry.PackGetSyntheticDeviceIdByAddress(sdAddress))
	if err != nil {
		return 0, fmt.Errorf("failed to look up the SD with address %s: %w", sdAddress.Hex(), err)
	}
	id, err := l.registry.UnpackGetSyntheticDeviceIdByAddress(out)
	if err != nil {
		return 0, fmt.Errorf("failed to read the SD with address %s: %w", sdAddress.Hex(), err)
	}
	return id.Int64(), nil
}

func (l *registryMintLookup) SyntheticDeviceExists(ctx context.Context, sdTokenID int64) (bool, error) {
	out, err := l.chain.CallContract(ctx, ethereum.CallMsg{To: &l.syntheticDeviceIDAddress, Data: l.syntheticDeviceID.PackExists(big.NewInt(sdTokenID))}, (*big.Int)(nil))
	if err != nil {
		return false, fmt.Errorf("failed to look up SD %d: %w", sdTokenID, err)
	}
	exists, err := l.syntheticDeviceID.UnpackExists(out)
	if err != nil {
		return false, fmt.Errorf("failed to read SD %d: %w", sdTokenID, err)
	}
	return exists, nil
}

func (l *registryMintLookup) VehicleExists(ctx context.Context, vehicleTokenID int64) (bool, error) {
	out, err := l.chain.CallContract(ctx, ethereum.CallMsg{To: &l.vehicleIDAddress, Data: l.vehicleID.PackExists(big.NewInt(vehicleTokenID))}, (*big.Int)(nil))
	if err != nil {
		return false, fmt.Errorf("failed to look up vehicle %d: %w", vehicleTokenID, err)
	}
	exists, err := l.vehicleID.UnpackExists(out)
	if err != nil {
		return false, fmt.Errorf("failed to read vehicle %d: %w", vehicleTokenID, err)
	}
	return exists, nil
}

// MintBySDAddress returns the SD minted with the address and the vehicle it's
// paired with, or nil if no SD has the address.
func (l *registryMintLookup) MintBySDAddress(ctx context.Context, sdAddress common.Address) (*ChainMint, error) {
	out, err := l.call(ctx, l.registry.PackGetSyntheticDeviceIdByAddress(sdAddress))
	if err != nil {
		return nil, fmt.Errorf("failed to look up the SD with address %s: %w", sdAddress.Hex(), err)
	}
	sdTokenID, err := l.registry.UnpackGetSyntheticDeviceIdByAddress(out)
	if err != nil {
		return nil, fmt.Errorf("failed to read the SD with address %s: %w", sdAddress.Hex(), err)
	}
	if sdTokenID.Sign() == 0 {
		return nil, nil
	}

	out, err = l.call(ctx, l.registry.PackGetNodeLink(l.syntheticDeviceIDAddress, l.vehicleIDAddress, sdTokenID))
	if err != nil {
		return nil, fmt.Errorf("failed to look up the vehicle of SD %s: %w", sdTokenID, err)
	}
	vehicleTokenID, err := l.registry.UnpackGetNodeLink(out)
	if err != nil {
		return nil, fmt.Errorf("failed to read the vehicle of SD %s: %w", sdTokenID, err)
	}
	if vehicleTokenID.Sign() == 0 {
		return nil, fmt.Errorf("SD %s with address %s is paired with no vehicle", sdTokenID, sdAddress.Hex())
	}

	return &ChainMint{VehicleTokenID: vehicleTokenID.Int64(), SyntheticTokenID: sdTokenID.Int64()}, nil
}

func (l *registryMintLookup) call(ctx context.Context, data []byte) ([]byte, error) {
	return l.chain.CallContract(ctx, ethereum.CallMsg{To: &l.registryAddress, Data: data}, (*big.Int)(nil))
}

// RecordChainMint looks up the mint of the SD address on chain and, if it's there,
// records it on the record: its vehicle and SD, and MintSuccess. It reports whether
// it found the mint. The caller saves the record.
func RecordChainMint(ctx context.Context, lookup MintLookup, record *dbmodels.Vin, sdAddress common.Address) (bool, error) {
	mint, err := lookup.MintBySDAddress(ctx, sdAddress)
	if err != nil || mint == nil {
		return false, err
	}
	if record.VehicleTokenID.Valid && record.VehicleTokenID.Int64 != mint.VehicleTokenID {
		return false, fmt.Errorf("SD address %s was minted for vehicle %d, not the record's vehicle %d", sdAddress.Hex(), mint.VehicleTokenID, record.VehicleTokenID.Int64)
	}

	record.VehicleTokenID = null.Int64From(mint.VehicleTokenID)
	record.SyntheticTokenID = null.Int64From(mint.SyntheticTokenID)
	record.OnboardingStatus = OnboardingStatusMintSuccess
	return true, nil
}

// WalletIndexCoolDown is how long after a VIN's last mint job the SD wallet index
// of its failed mint is held. It's well past MintJobDeadAfter, so no job that could
// still send a mint with the index is left, and a mint one sent has long landed or
// been dropped.
const WalletIndexCoolDown = time.Hour

// MintRecovery settles the records of mint jobs that died: a killed pod leaves its
// record in flight, which is never submitted again, and River's rescuer discards
// the job without a word.
type MintRecovery struct {
	logger  zerolog.Logger
	lookup  MintLookup
	wallets service.SDWalletsAPI
	vs      *service.Vehicle
}

func NewMintRecovery(logger zerolog.Logger, lookup MintLookup, wallets service.SDWalletsAPI, vs *service.Vehicle) *MintRecovery {
	return &MintRecovery{logger: logger, lookup: lookup, wallets: wallets, vs: vs}
}

// RecoverAll recovers every record a mint job left in flight.
func (r *MintRecovery) RecoverAll(ctx context.Context, jobs JobLister) error {
	records, err := r.vs.GetVinsByOnboardingStatusRange(ctx, OnboardingStatusConnectUnknown, OnboardingStatusMintPending)
	if err != nil {
		return fmt.Errorf("failed to load records with mints in flight: %w", err)
	}
	for _, record := range records {
		// Past the run's timeout, the next run takes over.
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.Recover(ctx, jobs, record); err != nil {
			r.logger.Error().Err(err).Str(logfields.VIN, record.Vin).Msg("Failed to recover a mint.")
		}
	}
	return nil
}

// Recover settles a record its mint job left in flight, once no mint job for the
// VIN is queued or working. A record left before the mint was sent is marked
// failed, so the VIN can be minted again. One left after is checked against the
// chain: a mint there is recorded. With none there, the record is marked failed
// and keeps its SD wallet index, so the next mint sends the same SD address and the
// registry lets at most one of the two land, even if the first lands late.
func (r *MintRecovery) Recover(ctx context.Context, jobs JobLister, record *dbmodels.Vin) error {
	if !isMintInFlight(record.OnboardingStatus) {
		return nil
	}
	if live, err := MintJobLive(ctx, jobs, record.Vin); err != nil || live {
		return err
	}

	status := record.OnboardingStatus
	logger := r.logger.With().Str(logfields.VIN, record.Vin).Int("onboardingStatus", status).Logger()

	if !IsMintSent(status) {
		logger.Error().Msg("Mint job died before sending its mint. Marked the mint failed, so the VIN can be minted again.")
		record.OnboardingStatus = OnboardingStatusMintFailure
		return r.save(ctx, logger, record, status)
	}

	how := "died after sending its mint"
	if status == OnboardingStatusMintUnknown {
		how = "sent its mint but lost the receipt"
	}
	if !record.WalletIndex.Valid {
		// A mint job saves the SD wallet index with MintPending, before it sends, and
		// with MintUnknown, so a record marked sent without one had no mint sent with
		// an SD address it can be looked up by. Left as is, it would never move on.
		logger.Error().Msgf("Mint job %s, but saved no SD wallet index, so no mint was sent with a known SD address. Marked the mint failed, so the VIN can be minted again.", how)
		record.OnboardingStatus = OnboardingStatusMintFailure
		return r.save(ctx, logger, record, status)
	}

	sdAddress, err := r.wallets.GetAddress(uint32(record.WalletIndex.Int64))
	if err != nil {
		return fmt.Errorf("failed to get the SD address of wallet index %d: %w", record.WalletIndex.Int64, err)
	}
	logger = logger.With().Int64("walletIndex", record.WalletIndex.Int64).Str("sdAddress", sdAddress.Hex()).Logger()

	minted, err := RecordChainMint(ctx, r.lookup, record, sdAddress)
	if err != nil {
		return err
	}
	if minted {
		logger.Error().Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
			Msgf("Mint job %s, and the mint landed. Recorded the minted vehicle and SD.", how)
	} else {
		logger.Error().Msgf("Mint job %s, and the mint isn't on chain. Marked the mint failed, so the VIN can be minted again with the same SD address.", how)
		record.OnboardingStatus = OnboardingStatusMintFailure
	}
	return r.save(ctx, logger, record, status)
}

// ReleasableWalletIndex reports whether the SD wallet index the record holds for a
// failed mint may be let go, for another wallet to take the VIN's onboarding
// over. A failed mint keeps its index, so a retry sends the same SD address and
// the registry lets at most one of the two mints land. Once no mint job for the
// VIN is running, none ran within WalletIndexCoolDown, and the chain has no SD
// with the index's address, no mint sent with it is going to land. A job still
// marked running is waited for however long it has run: it may be sending a mint
// with the index. If the chain has the SD, the mint landed after its job gave up
// on it: it's recorded on the record, and the index isn't let go.
func (r *MintRecovery) ReleasableWalletIndex(ctx context.Context, jobs JobLister, record *dbmodels.Vin) (bool, error) {
	if !record.WalletIndex.Valid || record.VehicleTokenID.Valid || isMintInFlight(record.OnboardingStatus) {
		return false, nil
	}
	running, err := mintJobRunning(ctx, jobs, record.Vin)
	if err != nil || running {
		return false, err
	}
	recent, err := hasMintJobWithin(ctx, jobs, record.Vin, WalletIndexCoolDown)
	if err != nil || recent {
		return false, err
	}

	sdAddress, err := r.wallets.GetAddress(uint32(record.WalletIndex.Int64))
	if err != nil {
		return false, fmt.Errorf("failed to get the SD address of wallet index %d: %w", record.WalletIndex.Int64, err)
	}
	status := record.OnboardingStatus
	minted, err := RecordChainMint(ctx, r.lookup, record, sdAddress)
	if err != nil {
		return false, err
	}
	if !minted {
		return true, nil
	}
	logger := r.logger.With().Str(logfields.VIN, record.Vin).Int("onboardingStatus", status).
		Int64("walletIndex", record.WalletIndex.Int64).Str("sdAddress", sdAddress.Hex()).Logger()
	logger.Error().Int64(logfields.VehicleTokenID, record.VehicleTokenID.Int64).Int64("syntheticDeviceTokenId", record.SyntheticTokenID.Int64).
		Msg("A failed mint of the VIN landed after its job gave up on it. Recorded the minted vehicle and SD.")
	return false, r.save(ctx, logger, record, status)
}

// save saves the recovered record unless a job moved it on since it was read.
func (r *MintRecovery) save(ctx context.Context, logger zerolog.Logger, record *dbmodels.Vin, readStatus int) error {
	saved, err := r.vs.UpdateVinIfStatus(ctx, record, readStatus)
	if err != nil {
		return fmt.Errorf("failed to save the recovered mint of VIN %s: %w", record.Vin, err)
	}
	if !saved {
		logger.Info().Msg("Record changed while its mint was recovered; left it to the job that changed it.")
	}
	return nil
}

// MintRecoveryInterval is how often MintRecoveryWorker runs.
const MintRecoveryInterval = 5 * time.Minute

// MintRecoveryArgs are the arguments of the periodic MintRecoveryWorker job.
type MintRecoveryArgs struct{}

func (MintRecoveryArgs) Kind() string {
	return "onboard_recovery"
}

// InsertOpts: a failed run isn't retried, the next period runs again.
func (MintRecoveryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 1}
}

// NewMintRecoveryPeriodicJob runs MintRecoveryWorker every MintRecoveryInterval,
// starting when the client does.
func NewMintRecoveryPeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(MintRecoveryInterval),
		func() (river.JobArgs, *river.InsertOpts) { return MintRecoveryArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}

// MintRecoveryWorker settles the records of mint jobs that died. A pod killed
// mid-mint leaves its job running until River's rescuer discards it, with no error
// handler and no log, and leaves its record looking like a mint in progress, which
// is never submitted again. This logs each such mint and settles its record.
type MintRecoveryWorker struct {
	recovery *MintRecovery

	river.WorkerDefaults[MintRecoveryArgs]
}

func NewMintRecoveryWorker(recovery *MintRecovery) *MintRecoveryWorker {
	return &MintRecoveryWorker{recovery: recovery}
}

// Timeout: a run looks each in-flight record's mint up on chain, which can take
// longer than River's default of a minute. It ends by the next period's run.
func (w *MintRecoveryWorker) Timeout(*river.Job[MintRecoveryArgs]) time.Duration {
	return MintRecoveryInterval
}

func (w *MintRecoveryWorker) Work(ctx context.Context, _ *river.Job[MintRecoveryArgs]) error {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return err
	}
	return w.recovery.RecoverAll(ctx, client)
}

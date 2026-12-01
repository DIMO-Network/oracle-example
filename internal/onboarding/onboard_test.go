package onboarding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DIMO-Network/go-transactions"
	registry "github.com/DIMO-Network/go-transactions/contracts"
	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/DIMO-Network/oracle-example/internal/models"
	"github.com/DIMO-Network/oracle-example/internal/service"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/ethereum/go-ethereum/common"
	signer "github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/volatiletech/null/v8"
	"github.com/volatiletech/sqlboiler/v4/boil"
)

const (
	testDeviceDefinitionID = "ford_bronco_2025"
	sdWalletsSeed          = "cabaabd8c7c7d27347349e48fb11319bc6656cb6cc1bdc717e94dae8db7e6bc2"
)

// fakeIdentity is identity-api with one device definition.
type fakeIdentity struct{ service.IdentityAPI }

func (fakeIdentity) FetchDeviceDefinitionByID(id string) (*models.DeviceDefinition, error) {
	if id != testDeviceDefinitionID {
		return nil, fmt.Errorf("no device definition %s", id)
	}
	return &models.DeviceDefinition{
		DeviceDefinitionID: testDeviceDefinitionID,
		Manufacturer:       models.Manufacturer{TokenID: 1, Name: "Ford"},
		Model:              "Bronco",
		Year:               2025,
	}, nil
}

func testTypedData() *signer.TypedData {
	return &signer.TypedData{
		Types: signer.Types{
			"EIP712Domain": {{Name: "name", Type: "string"}},
			"Mint":         {{Name: "node", Type: "uint256"}},
		},
		PrimaryType: "Mint",
		Domain:      signer.TypedDataDomain{Name: "test"},
		Message:     signer.TypedDataMessage{"node": "1"},
	}
}

// typedDataTransactor supplies the typed data every mint signs.
type typedDataTransactor struct{}

func (typedDataTransactor) GetMintVehicleAndSDTypedData(*big.Int) *signer.TypedData {
	return testTypedData()
}

func (typedDataTransactor) GetMintVehicleAndSDTypedDataV2(*big.Int) *signer.TypedData {
	return testTypedData()
}

func (typedDataTransactor) GetMintSDTypedData(*big.Int, *big.Int) *signer.TypedData {
	return testTypedData()
}

func (typedDataTransactor) GetMintSDTypedDataV2(*big.Int, *big.Int) *signer.TypedData {
	return testTypedData()
}

// lostReceiptTransactor behaves like the transactions client when go-zerodev
// sends the user operation but its receipt poll fails: no error, no result. The
// mint may be on chain, but nothing says which token IDs it produced.
type lostReceiptTransactor struct {
	typedDataTransactor
	calls int
}

func (l *lostReceiptTransactor) MintVehicleAndSDWithDD(*registry.MintVehicleAndSdWithDdInput, bool, bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error) {
	l.calls++
	return &zerodev.UserOperationResult{}, nil, nil
}

func (l *lostReceiptTransactor) MintVehicleAndSDWithDDAndSACD(*registry.MintVehicleAndSdWithDdInput, registry.SacdInput, bool, bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error) {
	l.calls++
	return &zerodev.UserOperationResult{}, nil, nil
}

func (l *lostReceiptTransactor) MintSD(*registry.MintSyntheticDeviceInput, bool, bool) (*zerodev.UserOperationResult, *transactions.MintSDResult, error) {
	l.calls++
	return &zerodev.UserOperationResult{}, nil, nil
}

// fakeChain is the registry as mints and mint lookups see it: an SD address mints
// once, and a second mint of it fails with DeviceAlreadyRegistered.
type fakeChain struct {
	mu    sync.Mutex
	mints map[common.Address]ChainMint
}

func newFakeChain() *fakeChain {
	return &fakeChain{mints: map[common.Address]ChainMint{}}
}

// lastTokenID numbers the token IDs of every fakeChain, so that no two records
// get the same.
var lastTokenID atomic.Int64

func (c *fakeChain) MintBySDAddress(_ context.Context, sdAddress common.Address) (*ChainMint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if mint, ok := c.mints[sdAddress]; ok {
		return &mint, nil
	}
	return nil, nil
}

// land mints the SD address, for the vehicle if one is given or else with a new one.
func (c *fakeChain) land(sdAddress common.Address, vehicle *big.Int) (ChainMint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.mints[sdAddress]; ok {
		return ChainMint{}, fmt.Errorf("DeviceAlreadyRegistered(%s)", sdAddress.Hex())
	}
	tokenID := lastTokenID.Add(1)
	mint := ChainMint{VehicleTokenID: 1000 + tokenID, SyntheticTokenID: 500000 + tokenID}
	if vehicle != nil {
		mint.VehicleTokenID = vehicle.Int64()
	}
	c.mints[sdAddress] = mint
	return mint, nil
}

// errKilled stands in for SIGKILL: chainTransactor panics with it as a mint is sent.
var errKilled = errors.New("killed")

// chainTransactor mints on a fakeChain.
type chainTransactor struct {
	typedDataTransactor
	chain *fakeChain
	// onSend, if set, runs as each mint is sent, before it reaches the chain.
	onSend func(sdAddress common.Address)
	// kill kills the job as it sends its mint. The mint lands anyway if land is set.
	kill, land bool
	// sent are the SD addresses of the mints sent.
	sent []common.Address
}

func (c *chainTransactor) send(sdAddress common.Address, vehicle *big.Int) (ChainMint, error) {
	c.sent = append(c.sent, sdAddress)
	if c.onSend != nil {
		c.onSend(sdAddress)
	}
	if c.kill {
		if c.land {
			_, _ = c.chain.land(sdAddress, vehicle)
		}
		panic(errKilled)
	}
	return c.chain.land(sdAddress, vehicle)
}

func (c *chainTransactor) MintVehicleAndSDWithDD(data *registry.MintVehicleAndSdWithDdInput, _ bool, _ bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error) {
	mint, err := c.send(data.SyntheticDeviceAddr, nil)
	if err != nil {
		return nil, nil, err
	}
	return &zerodev.UserOperationResult{}, &transactions.MintVehicleAndSDWithDDResult{
		RegistryVehicleNodeMintedWithDeviceDefinition: registry.RegistryVehicleNodeMintedWithDeviceDefinition{VehicleId: big.NewInt(mint.VehicleTokenID)},
		RegistrySyntheticDeviceNodeMinted:             registry.RegistrySyntheticDeviceNodeMinted{SyntheticDeviceNode: big.NewInt(mint.SyntheticTokenID)},
	}, nil
}

func (c *chainTransactor) MintVehicleAndSDWithDDAndSACD(data *registry.MintVehicleAndSdWithDdInput, _ registry.SacdInput, waitForReceipt bool, getResult bool) (*zerodev.UserOperationResult, *transactions.MintVehicleAndSDWithDDResult, error) {
	return c.MintVehicleAndSDWithDD(data, waitForReceipt, getResult)
}

func (c *chainTransactor) MintSD(data *registry.MintSyntheticDeviceInput, _ bool, _ bool) (*zerodev.UserOperationResult, *transactions.MintSDResult, error) {
	mint, err := c.send(data.SyntheticDeviceAddr, data.VehicleNode)
	if err != nil {
		return nil, nil, err
	}
	return &zerodev.UserOperationResult{}, &transactions.MintSDResult{
		RegistrySyntheticDeviceNodeMinted: registry.RegistrySyntheticDeviceNodeMinted{SyntheticDeviceNode: big.NewInt(mint.SyntheticTokenID), VehicleNode: data.VehicleNode},
	}, nil
}

// vehicleNode is the vehicle an SD only mint pairs with, or nil for a vehicle and
// SD mint, which makes its own.
func vehicleNode(vehicleTokenID null.Int64) *big.Int {
	if !vehicleTokenID.Valid {
		return nil
	}
	return big.NewInt(vehicleTokenID.Int64)
}

// riverJobs is River's job list as mint recovery sees it.
type riverJobs []*rivertype.JobRow

func (j riverJobs) JobList(context.Context, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{Jobs: j}, nil
}

// runningJob is a mint job started the given time ago and still marked running.
// One a killed pod left stays so until River's rescuer discards it, an hour on.
func runningJob(startedAgo time.Duration) riverJobs {
	attemptedAt := time.Now().Add(-startedAgo)
	return riverJobs{{Kind: OnboardingArgs{}.Kind(), State: rivertype.JobStateRunning, AttemptedAt: &attemptedAt}}
}

type mintTest struct {
	t        *testing.T
	ctx      context.Context
	pdb      *db.Store
	settings config.Settings
	ws       service.SDWalletsAPI
	logs     *bytes.Buffer
}

func newMintTest(t *testing.T) *mintTest {
	pdb, settings := startTestDatabase(t)
	settings.EnableMintingWithConnectionTokenID = true
	settings.ConnectionTokenID = "1"

	return &mintTest{
		t: t, ctx: context.Background(), pdb: pdb, settings: settings, logs: new(bytes.Buffer),
		ws: service.NewSDWalletsService(context.Background(), zerolog.Nop(), config.Settings{SDWalletsSeed: sdWalletsSeed}),
	}
}

// in is the test for the subtest t.
func (k *mintTest) in(t *testing.T) *mintTest {
	sub := *k
	sub.t = t
	return &sub
}

// recoveryOn is the test's mint recovery reading the chain.
func (k *mintTest) recoveryOn(chain *fakeChain) *MintRecovery {
	logger := zerolog.New(k.logs)
	return NewMintRecovery(logger, chain, k.ws, service.NewVehicleService(k.pdb, &logger))
}

func (k *mintTest) worker(tr mintTransactor, chain *fakeChain) *OnboardingWorker {
	return &OnboardingWorker{
		settings: &k.settings,
		logger:   zerolog.Nop(),
		identity: fakeIdentity{},
		dbs:      k.pdb,
		tr:       tr,
		chain:    chain,
		ws:       k.ws,
	}
}

func (k *mintTest) insert(vin string, vehicleTokenID null.Int64) OnboardingArgs {
	owner := common.HexToAddress("0x0000000000000000000000000000000000000def")
	record := dbmodels.Vin{
		Vin:                vin,
		VehicleTokenID:     vehicleTokenID,
		OnboardingStatus:   OnboardingStatusVendorValidationSuccess,
		DeviceDefinitionID: null.StringFrom(testDeviceDefinitionID),
		OwnerAddress:       null.StringFrom(owner.Hex()),
	}
	require.NoError(k.t, record.Insert(k.ctx, k.pdb.DBS().Writer, boil.Infer()))
	return OnboardingArgs{VIN: vin, Owner: owner, Signature: []byte{1}}
}

func (k *mintTest) record(vin string) *dbmodels.Vin {
	return findRecord(k.t, k.pdb, vin)
}

func (k *mintTest) restore(record *dbmodels.Vin) {
	_, err := record.Update(k.ctx, k.pdb.DBS().Writer, boil.Infer())
	require.NoError(k.t, err)
}

func (k *mintTest) work(w *OnboardingWorker, args OnboardingArgs) error {
	return w.Work(k.ctx, &river.Job[OnboardingArgs]{Args: args})
}

// killAtSend runs a mint job killed as it sends its mint, which lands if lands is
// set, and returns the record as the kill left it: as it was when the mint was
// sent, since a killed pod writes nothing after.
func (k *mintTest) killAtSend(args OnboardingArgs, chain *fakeChain, lands bool) (*dbmodels.Vin, common.Address) {
	var atSend *dbmodels.Vin
	tr := &chainTransactor{chain: chain, kill: true, land: lands, onSend: func(common.Address) {
		atSend = k.record(args.VIN)
	}}
	require.PanicsWithValue(k.t, errKilled, func() { _ = k.work(k.worker(tr, chain), args) })
	require.Len(k.t, tr.sent, 1)
	k.restore(atSend)
	return atSend, tr.sent[0]
}

// requireMintedOnce checks the record has the one mint on chain for its SD address.
func (k *mintTest) requireMintedOnce(vin string, chain *fakeChain, sdAddress common.Address) {
	record := k.record(vin)
	require.Equal(k.t, OnboardingStatusMintSuccess, record.OnboardingStatus)
	require.Len(k.t, chain.mints, 1, "one vehicle and SD minted")
	mint := chain.mints[sdAddress]
	require.Equal(k.t, mint.VehicleTokenID, record.VehicleTokenID.Int64)
	require.Equal(k.t, mint.SyntheticTokenID, record.SyntheticTokenID.Int64)
	address, err := k.ws.GetAddress(uint32(record.WalletIndex.Int64))
	require.NoError(k.t, err)
	require.Equal(k.t, sdAddress, address, "the record's wallet index is the minted SD's")
}

// TestMintWithLostResult: the mint was sent but its result didn't come back. The
// worker used to dereference the nil result and panic. Now the job fails once,
// and the record is parked at MintUnknown, which is never resubmitted, with the SD
// wallet index saved so the minted SD can be found by its address.
func TestMintWithLostResult(t *testing.T) {
	parent := newMintTest(t)

	testCases := []struct {
		name           string
		vin            string
		vehicleTokenID null.Int64
		sacd           *OnboardingSacd
	}{
		{name: "vehicle and SD", vin: "ABCDEFG1234500001"},
		{name: "vehicle and SD with SACD", vin: "ABCDEFG1234500002", sacd: &OnboardingSacd{
			Grantee: common.HexToAddress("0x0000000000000000000000000000000000000abc"), Permissions: big.NewInt(1), Expiration: big.NewInt(1),
		}},
		{name: "SD only", vin: "ABCDEFG1234500003", vehicleTokenID: null.Int64From(189017)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			k := parent.in(t)
			args := k.insert(tc.vin, tc.vehicleTokenID)
			args.Sacd = tc.sacd

			tr := &lostReceiptTransactor{}
			var err error
			require.NotPanics(t, func() { err = k.work(k.worker(tr, newFakeChain()), args) })
			require.ErrorIs(t, err, errMintResultUnknown)
			require.Equal(t, 1, tr.calls)

			saved := k.record(tc.vin)
			require.Equal(t, OnboardingStatusMintUnknown, saved.OnboardingStatus)
			require.True(t, saved.WalletIndex.Valid, "SD wallet index must be saved to find the minted SD")
			require.False(t, saved.SyntheticTokenID.Valid)
		})
	}
}

// TestMintKilledBeforeSending: a pod killed while its mint job waited for the mint
// lock left the record at ConnectSuccess, which looked like a mint in progress
// forever. Nothing was sent, and the record now says so: no SD wallet index, no
// MintPending. Recovery marks it failed once the job is dead, and the VIN mints.
func TestMintKilledBeforeSending(t *testing.T) {
	k := newMintTest(t)
	args := k.insert("ABCDEFG1234500101", null.Int64{})
	chain := newFakeChain()

	// The job connects, then waits for the lock another mint holds; the pod is
	// killed then. The job sends nothing once it gets the lock, and it's put back.
	w := k.worker(&chainTransactor{chain: chain, kill: true}, chain)
	w.m.Lock()
	done := make(chan any)
	go func() {
		defer func() { done <- recover() }()
		_ = k.work(w, args)
	}()
	require.Eventually(t, func() bool {
		return k.record(args.VIN).OnboardingStatus == OnboardingStatusConnectSuccess
	}, 5*time.Second, 10*time.Millisecond)
	killed := k.record(args.VIN)
	w.m.Unlock()
	require.Equal(t, errKilled, <-done)
	k.restore(killed)
	require.False(t, killed.WalletIndex.Valid, "a job waiting for the lock has no SD wallet index")

	recovery := k.recoveryOn(chain)
	require.NoError(t, recovery.Recover(k.ctx, runningJob(time.Minute), killed))
	require.Equal(t, OnboardingStatusConnectSuccess, k.record(args.VIN).OnboardingStatus, "a live job's mint is left alone")

	// The periodic job finds it once the job is dead.
	require.NoError(t, recovery.RecoverAll(k.ctx, runningJob(50*time.Minute)))
	require.Equal(t, OnboardingStatusMintFailure, k.record(args.VIN).OnboardingStatus, "the VIN can be minted again")
	require.Contains(t, k.logs.String(), "Mint job died before sending its mint")
	require.Contains(t, k.logs.String(), args.VIN)

	tr := &chainTransactor{chain: chain}
	require.NoError(t, k.work(k.worker(tr, chain), args))
	require.Len(t, tr.sent, 1)
	k.requireMintedOnce(args.VIN, chain, tr.sent[0])
}

// TestMintKilledAfterSending: a pod killed after its mint job sent the mint's user
// operation. The record says so, MintPending with the SD wallet index, so recovery
// looks the mint up on chain by the SD's address: it records a mint that landed,
// and lets the VIN mint again if none did. A mint of the VIN sends the same SD
// address every time, and the registry mints an address once, so the VIN never
// mints twice, even when the killed job's mint lands late.
func TestMintKilledAfterSending(t *testing.T) {
	parent := newMintTest(t)

	kinds := []struct {
		name   string
		sdOnly bool
	}{
		{name: "vehicle and SD"},
		{name: "SD only", sdOnly: true},
	}

	records := 0
	for _, kind := range kinds {
		// newRecord inserts a record ready to mint, with a vehicle for an SD only mint.
		newRecord := func(k *mintTest) (OnboardingArgs, null.Int64) {
			records++
			var vehicleTokenID null.Int64
			if kind.sdOnly {
				vehicleTokenID = null.Int64From(int64(189000 + records))
			}
			return k.insert(fmt.Sprintf("ABCDEFG1234%06d", 200+records), vehicleTokenID), vehicleTokenID
		}

		t.Run(kind.name+": the mint landed", func(t *testing.T) {
			k := parent.in(t)
			args, _ := newRecord(k)
			chain := newFakeChain()
			killed, sdAddress := k.killAtSend(args, chain, true)

			require.Equal(t, OnboardingStatusMintPending, killed.OnboardingStatus, "marked sent before sending")
			require.True(t, killed.WalletIndex.Valid, "SD wallet index saved before sending")
			address, err := k.ws.GetAddress(uint32(killed.WalletIndex.Int64))
			require.NoError(t, err)
			require.Equal(t, sdAddress, address, "the saved wallet index is the sent SD's")

			require.NoError(t, k.recoveryOn(chain).Recover(k.ctx, runningJob(50*time.Minute), killed))
			k.requireMintedOnce(args.VIN, chain, sdAddress)
			require.Contains(t, k.logs.String(), "Mint job died after sending its mint, and the mint landed")

			// A job submitted anyway sends nothing.
			tr := &chainTransactor{chain: chain}
			require.NoError(t, k.work(k.worker(tr, chain), args))
			require.Empty(t, tr.sent)
			k.requireMintedOnce(args.VIN, chain, sdAddress)
		})

		t.Run(kind.name+": the mint landed, and the next job finds it", func(t *testing.T) {
			k := parent.in(t)
			args, _ := newRecord(k)
			chain := newFakeChain()
			_, sdAddress := k.killAtSend(args, chain, true)

			tr := &chainTransactor{chain: chain}
			require.NoError(t, k.work(k.worker(tr, chain), args))
			require.Empty(t, tr.sent, "the mint on chain is recorded, not sent again")
			k.requireMintedOnce(args.VIN, chain, sdAddress)
		})

		t.Run(kind.name+": the mint didn't land", func(t *testing.T) {
			k := parent.in(t)
			args, _ := newRecord(k)
			chain := newFakeChain()
			killed, sdAddress := k.killAtSend(args, chain, false)

			recovery := k.recoveryOn(chain)
			require.NoError(t, recovery.Recover(k.ctx, runningJob(time.Minute), killed))
			require.Equal(t, OnboardingStatusMintPending, k.record(args.VIN).OnboardingStatus, "a live job's mint is left alone")

			require.NoError(t, recovery.Recover(k.ctx, runningJob(50*time.Minute), killed))
			recovered := k.record(args.VIN)
			require.Equal(t, OnboardingStatusMintFailure, recovered.OnboardingStatus, "the VIN can be minted again")
			require.Equal(t, killed.WalletIndex, recovered.WalletIndex, "with the same SD wallet index")
			require.Contains(t, k.logs.String(), "Mint job died after sending its mint, and the mint isn't on chain")

			tr := &chainTransactor{chain: chain}
			require.NoError(t, k.work(k.worker(tr, chain), args))
			require.Equal(t, []common.Address{sdAddress}, tr.sent, "the next mint sends the same SD address")
			k.requireMintedOnce(args.VIN, chain, sdAddress)
		})

		t.Run(kind.name+": the mint lands after recovery", func(t *testing.T) {
			k := parent.in(t)
			args, vehicleTokenID := newRecord(k)
			chain := newFakeChain()
			killed, sdAddress := k.killAtSend(args, chain, false)
			require.NoError(t, k.recoveryOn(chain).Recover(k.ctx, runningJob(50*time.Minute), killed))
			require.Equal(t, OnboardingStatusMintFailure, k.record(args.VIN).OnboardingStatus)

			// The killed job's user operation lands late, before the next mint.
			_, err := chain.land(sdAddress, vehicleNode(vehicleTokenID))
			require.NoError(t, err)

			tr := &chainTransactor{chain: chain}
			require.NoError(t, k.work(k.worker(tr, chain), args))
			require.Empty(t, tr.sent, "the late mint is recorded, not sent again")
			k.requireMintedOnce(args.VIN, chain, sdAddress)
		})

		t.Run(kind.name+": the mint lands as the next one is sent", func(t *testing.T) {
			k := parent.in(t)
			args, vehicleTokenID := newRecord(k)
			chain := newFakeChain()
			killed, sdAddress := k.killAtSend(args, chain, false)
			require.NoError(t, k.recoveryOn(chain).Recover(k.ctx, runningJob(50*time.Minute), killed))

			// The killed job's user operation lands between the next job's chain
			// check and its send: the registry rejects the second mint of the address.
			tr := &chainTransactor{chain: chain, onSend: func(sdAddress common.Address) {
				_, err := chain.land(sdAddress, vehicleNode(vehicleTokenID))
				require.NoError(t, err)
			}}
			require.NoError(t, k.work(k.worker(tr, chain), args))
			require.Equal(t, []common.Address{sdAddress}, tr.sent)
			k.requireMintedOnce(args.VIN, chain, sdAddress)
		})
	}
}

// signHookWallets runs onSign as a mint's SD signs it: once the mint has its SD
// wallet index, before it's marked sent.
type signHookWallets struct {
	service.SDWalletsAPI
	onSign func()
}

func (w signHookWallets) SignTypedData(data signer.TypedData, index uint32) ([]byte, error) {
	w.onSign()
	return w.SDWalletsAPI.SignTypedData(data, index)
}

// TestMintRecoveryWithNoWalletIndex: a record marked sent with no SD wallet index
// was left as it was, logged every recovery run, forever. A mint job saves the
// index before it marks a mint sent, so no mint was sent with an address to look
// up: the record is marked failed, and the VIN can be minted again.
func TestMintRecoveryWithNoWalletIndex(t *testing.T) {
	k := newMintTest(t)
	recovery := k.recoveryOn(newFakeChain())

	for i, status := range []int{OnboardingStatusMintPending, OnboardingStatusMintUnknown} {
		args := k.insert(fmt.Sprintf("ABCDEFG1234500%03d", 701+i), null.Int64{})
		record := k.record(args.VIN)
		record.OnboardingStatus = status
		k.restore(record)

		require.NoError(t, recovery.Recover(k.ctx, riverJobs{}, record))
		require.Equal(t, OnboardingStatusMintFailure, k.record(args.VIN).OnboardingStatus)
	}
	require.Contains(t, k.logs.String(), "saved no SD wallet index")
}

// TestMintLostReceiptRecovered: a mint whose receipt was lost is parked at
// MintUnknown, and recovery records it once it's on chain.
func TestMintLostReceiptRecovered(t *testing.T) {
	k := newMintTest(t)
	args := k.insert("ABCDEFG1234500301", null.Int64{})
	chain := newFakeChain()

	tr := &lostReceiptTransactor{}
	require.ErrorIs(t, k.work(k.worker(tr, chain), args), errMintResultUnknown)
	parked := k.record(args.VIN)
	require.Equal(t, OnboardingStatusMintUnknown, parked.OnboardingStatus)

	sdAddress, err := k.ws.GetAddress(uint32(parked.WalletIndex.Int64))
	require.NoError(t, err)
	_, err = chain.land(sdAddress, nil)
	require.NoError(t, err)

	// The job is done, so no mint job for the VIN is listed.
	require.NoError(t, k.recoveryOn(chain).Recover(k.ctx, riverJobs{}, parked))
	k.requireMintedOnce(args.VIN, chain, sdAddress)
	require.Contains(t, k.logs.String(), "Mint job sent its mint but lost the receipt, and the mint landed")
}

// TestMintRecoveryReadsRiverJobs runs recovery against River's own job table: a
// mint job counts as live while it's queued or running, and as dead once it has
// been running past its timeout, as a job a killed pod left does.
func TestMintRecoveryReadsRiverJobs(t *testing.T) {
	k := newMintTest(t)
	pool, err := pgxpool.New(k.ctx, k.settings.DB.BuildConnectionString(true))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{SkipUnknownJobCheck: true})
	require.NoError(t, err)

	args := k.insert("ABCDEFG1234500401", null.Int64{})
	other := k.insert("ABCDEFG1234500402", null.Int64{})
	record := k.record(args.VIN)
	record.OnboardingStatus = OnboardingStatusConnectSuccess
	k.restore(record)

	job, err := client.Insert(k.ctx, args, nil)
	require.NoError(t, err)
	_, err = client.Insert(k.ctx, other, nil)
	require.NoError(t, err)

	recovery := k.recoveryOn(newFakeChain())
	require.NoError(t, recovery.Recover(k.ctx, client, record))
	require.Equal(t, OnboardingStatusConnectSuccess, k.record(args.VIN).OnboardingStatus, "a queued job is live")

	setRunning := func(startedAgo time.Duration) {
		_, err := k.pdb.DBS().Writer.ExecContext(k.ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_at = $1 WHERE id = $2`,
			time.Now().Add(-startedAgo), job.Job.ID)
		require.NoError(t, err)
	}

	setRunning(time.Minute)
	require.NoError(t, recovery.Recover(k.ctx, client, record))
	require.Equal(t, OnboardingStatusConnectSuccess, k.record(args.VIN).OnboardingStatus, "a running job is live")

	setRunning(50 * time.Minute)
	require.NoError(t, recovery.Recover(k.ctx, client, record))
	require.Equal(t, OnboardingStatusMintFailure, k.record(args.VIN).OnboardingStatus, "a job running past its timeout is dead")
}

// TestStaleMintJobKeepsTheMint: a second mint job for a VIN read the record before
// the first job minted it. When it failed before its mint reloaded the record, its
// saves wrote what it had read over the mint: no vehicle, no SD, no SD wallet
// index, and a failed status. A next mint then got a new SD wallet index, so a new
// SD address the registry didn't refuse: a second vehicle for the VIN. Its saves
// now leave the token IDs and wallet index alone, and a minted record at
// MintSuccess.
func TestStaleMintJobKeepsTheMint(t *testing.T) {
	parent := newMintTest(t)
	parent.settings.EnableVendorConnection = true

	testCases := []struct {
		name string
		vin  string
		// fail makes the stale job fail after the first job minted the VIN.
		fail func(k *mintTest, vendor *fakeVendor)
	}{
		{
			name: "it fails before its mint reloads the record",
			vin:  "ABCDEFG1234500501",
			fail: func(k *mintTest, _ *fakeVendor) {
				// identity-api has no device definition for the record.
				record := k.record("ABCDEFG1234500501")
				record.DeviceDefinitionID = null.StringFrom("unknown_definition")
				k.restore(record)
			},
		},
		{
			name: "its vendor connection fails",
			vin:  "ABCDEFG1234500502",
			fail: func(_ *mintTest, vendor *fakeVendor) {
				vendor.connectErr = errors.New("vendor unavailable")
			},
		},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			k := parent.in(t)
			args := k.insert(tc.vin, null.Int64{})

			// The first job mints the VIN while the second one connects it.
			var minted *dbmodels.Vin
			vendor := &fakeVendor{onConnect: func() {
				minted = k.record(tc.vin)
				minted.OnboardingStatus = OnboardingStatusMintSuccess
				minted.VehicleTokenID = null.Int64From(int64(189600 + i))
				minted.SyntheticTokenID = null.Int64From(int64(589600 + i))
				minted.WalletIndex = null.Int64From(int64(9600 + i))
				k.restore(minted)
			}}
			tc.fail(k, vendor)
			chain := newFakeChain()
			tr := &chainTransactor{chain: chain}
			w := k.worker(tr, chain)
			w.vendor = vendor

			require.Error(t, k.work(w, args))

			saved := k.record(tc.vin)
			require.Equal(t, OnboardingStatusMintSuccess, saved.OnboardingStatus)
			require.Equal(t, minted.VehicleTokenID, saved.VehicleTokenID)
			require.Equal(t, minted.SyntheticTokenID, saved.SyntheticTokenID)
			require.Equal(t, minted.WalletIndex, saved.WalletIndex, "a next mint sends the minted SD's address")
			require.Empty(t, tr.sent)
		})
	}
}

// TestTakeoverCancelsAStartedMint: a mint job checked the onboarding was its
// owner's only when it started. Another wallet could take the onboarding over in
// the moments after, and the job then minted the VIN to the first wallet on a
// record the second one owned. The job now checks again once its mint reloaded
// the record, and saves nothing, the SD wallet index included, for a record that
// isn't its owner's.
func TestTakeoverCancelsAStartedMint(t *testing.T) {
	k := newMintTest(t)
	k.settings.EnableVendorConnection = true
	logger := zerolog.Nop()
	vs := service.NewVehicleService(k.pdb, &logger)

	t.Run("a takeover while the job connects the VIN", func(t *testing.T) {
		k := k.in(t)
		args := k.insert("ABCDEFG1234500601", null.Int64{})

		// Wallet B takes the onboarding over once the job is past its start.
		vendor := &fakeVendor{onConnect: func() {
			claimed, err := vs.ClaimVin(k.ctx, k.record(args.VIN), walletB, OnboardingStatusSubmitUnknown)
			require.NoError(t, err)
			require.True(t, claimed)
		}}
		chain := newFakeChain()
		tr := &chainTransactor{chain: chain}
		w := k.worker(tr, chain)
		w.vendor = vendor

		err := k.work(w, args)

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		require.Empty(t, tr.sent, "nothing is minted")
		record := k.record(args.VIN)
		require.Equal(t, walletB.Hex(), record.OwnerAddress.String)
		require.Equal(t, OnboardingStatusSubmitUnknown, record.OnboardingStatus, "the new owner's onboarding is left as it is")
		require.False(t, record.WalletIndex.Valid)
		require.False(t, record.VehicleTokenID.Valid)
	})

	t.Run("a takeover that lets a failed mint's SD wallet index go, before the retry is sent", func(t *testing.T) {
		k := k.in(t)
		args := k.insert("ABCDEFG1234500603", null.Int64{})
		record := k.record(args.VIN)
		record.OnboardingStatus = OnboardingStatusMintFailure
		record.WalletIndex = null.Int64From(9700)
		k.restore(record)

		// Wallet B takes the onboarding over once the retry has its SD wallet index.
		chain := newFakeChain()
		tr := &chainTransactor{chain: chain}
		w := k.worker(tr, chain)
		w.vendor = &fakeVendor{}
		w.ws = signHookWallets{SDWalletsAPI: k.ws, onSign: func() {
			claimed, err := vs.ClaimVin(k.ctx, k.record(args.VIN), walletB, OnboardingStatusSubmitUnknown)
			require.NoError(t, err)
			require.True(t, claimed)
		}}

		err := k.work(w, args)

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		require.Empty(t, tr.sent, "nothing is minted")
		record = k.record(args.VIN)
		require.Equal(t, walletB.Hex(), record.OwnerAddress.String)
		require.Equal(t, OnboardingStatusSubmitUnknown, record.OnboardingStatus)
		require.False(t, record.WalletIndex.Valid)
	})

	t.Run("an SD wallet index isn't saved for another wallet's onboarding", func(t *testing.T) {
		k := k.in(t)
		args := k.insert("ABCDEFG1234500602", null.Int64{})
		read := k.record(args.VIN)
		claimed, err := vs.ClaimVin(k.ctx, k.record(args.VIN), walletB, OnboardingStatusSubmitUnknown)
		require.NoError(t, err)
		require.True(t, claimed)

		_, err = k.worker(nil, nil).sdWalletIndex(k.ctx, read, args)

		var cancelled *river.JobCancelError
		require.ErrorAs(t, err, &cancelled)
		require.False(t, k.record(args.VIN).WalletIndex.Valid)
	})
}

// TestMintJobTakenForDeadMintsOnce: a live mint job can outlast MintJobDeadAfter,
// polling for the receipt of a mint it sent just before its timeout, and be taken
// for dead. That's safe, on two guarantees: a job sends no mint once River has
// cancelled it at its timeout, and a record whose mint may have been sent keeps its
// SD wallet index, so a later mint finds the late one on chain instead of minting
// again.
func TestMintJobTakenForDeadMintsOnce(t *testing.T) {
	parent := newMintTest(t)

	t.Run("no mint is sent once the job is cancelled at its timeout", func(t *testing.T) {
		k := parent.in(t)
		args := k.insert("ABCDEFG1234501201", null.Int64{})
		chain := newFakeChain()
		tr := &chainTransactor{chain: chain}
		w := k.worker(tr, chain)

		// The job waits for the mint lock another mint holds until River cancels it.
		ctx, cancel := context.WithCancel(k.ctx)
		w.m.Lock()
		done := make(chan error, 1)
		go func() { done <- w.Work(ctx, &river.Job[OnboardingArgs]{Args: args}) }()
		require.Eventually(t, func() bool {
			return k.record(args.VIN).OnboardingStatus == OnboardingStatusConnectSuccess
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		w.m.Unlock()

		require.Error(t, <-done)
		require.Empty(t, tr.sent)
	})

	t.Run("a mint that lands after its job was taken for dead is the VIN's only mint", func(t *testing.T) {
		k := parent.in(t)
		args := k.insert("ABCDEFG1234501202", null.Int64{})
		chain := newFakeChain()
		atSend, sdAddress := k.killAtSend(args, chain, false)
		require.NoError(t, k.recoveryOn(chain).Recover(k.ctx, runningJob(MintJobDeadAfter+time.Minute), atSend))
		recovered := k.record(args.VIN)
		require.Equal(t, OnboardingStatusMintFailure, recovered.OnboardingStatus)
		require.Equal(t, atSend.WalletIndex, recovered.WalletIndex, "the SD wallet index is kept")

		// The job's mint lands late; the next mint finds it.
		_, err := chain.land(sdAddress, nil)
		require.NoError(t, err)
		tr := &chainTransactor{chain: chain}
		require.NoError(t, k.work(k.worker(tr, chain), args))
		require.Empty(t, tr.sent)
		k.requireMintedOnce(args.VIN, chain, sdAddress)
	})

	require.Greater(t, WalletIndexCoolDown, MintJobDeadAfter)
}

// TestMintSaveFailureFailsTheJob: a mint that landed but whose final save failed
// dropped the save's error and succeeded, with the record still saying its mint
// was sent. The job fails now; the record says the mint was sent, with its SD
// wallet index, so mint recovery finds the mint on chain.
func TestMintSaveFailureFailsTheJob(t *testing.T) {
	parent := newMintTest(t)
	refuseStatus(t, parent.pdb, OnboardingStatusMintSuccess)

	testCases := []struct {
		name           string
		vin            string
		vehicleTokenID null.Int64
	}{
		{name: "vehicle and SD", vin: "ABCDEFG1234500901"},
		{name: "SD only", vin: "ABCDEFG1234500902", vehicleTokenID: null.Int64From(189901)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			k := parent.in(t)
			args := k.insert(tc.vin, tc.vehicleTokenID)
			chain := newFakeChain()
			tr := &chainTransactor{chain: chain}

			err := k.work(k.worker(tr, chain), args)

			require.ErrorContains(t, err, "status refused")
			require.Len(t, tr.sent, 1)
			record := k.record(tc.vin)
			require.Equal(t, OnboardingStatusMintPending, record.OnboardingStatus)
			require.True(t, record.WalletIndex.Valid)
		})
	}
}

// TestReconnectMintKeepsADisconnect: a mint job that reconnects a minted VIN whose
// vendor connection failed read the record before a disconnect burned its SD, and
// saved MintSuccess over the burn. Until its mint reloads the record, a mint
// job's saves leave a disconnected or burned record as it is.
func TestReconnectMintKeepsADisconnect(t *testing.T) {
	k := newMintTest(t)
	k.settings.EnableVendorConnection = true
	args := k.insert("ABCDEFG1234501101", null.Int64From(189701))
	record := k.record(args.VIN)
	record.OnboardingStatus = OnboardingStatusMintSuccess
	record.SyntheticTokenID = null.Int64From(589701)
	record.WalletIndex = null.Int64From(9701)
	record.ConnectionStatus = null.StringFrom("failed")
	k.restore(record)

	// A disconnect burns the SD while the mint job reconnects the vendor.
	vendor := &fakeVendor{onConnect: func() { burned(t, k.pdb, args.VIN) }}
	chain := newFakeChain()
	tr := &chainTransactor{chain: chain}
	w := k.worker(tr, chain)
	w.vendor = vendor

	require.NoError(t, k.work(w, args))

	require.Empty(t, tr.sent)
	record = k.record(args.VIN)
	require.Equal(t, OnboardingStatusBurnSDSuccess, record.OnboardingStatus)
	require.False(t, record.SyntheticTokenID.Valid)
	require.False(t, record.WalletIndex.Valid)
}

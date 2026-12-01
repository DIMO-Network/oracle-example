package onboarding

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/DIMO-Network/go-zerodev"
	"github.com/DIMO-Network/oracle-example/internal/config"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// TestRPCCallsTimeOut: go-zerodev calls the RPC node, the bundler and the
// paymaster with no timeout, so a mint sent to a node that stopped answering hung
// for good, past the time recovery and the SD wallet index cool-down allow a mint
// job. Every call is bounded by rpcTimeout now.
func TestRPCCallsTimeOut(t *testing.T) {
	// A node that never answers, until the test ends. It reads the request first:
	// the server notices a client hanging up only once it has.
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })
	endpoint, err := url.Parse(hung.URL)
	require.NoError(t, err)

	saved := rpcTimeout
	rpcTimeout = 200 * time.Millisecond
	t.Cleanup(func() { rpcTimeout = saved })

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	tr, err := NewTransactionsClient(&config.Settings{
		RPCURL:                   *endpoint,
		PaymasterURL:             *endpoint,
		BundlerURL:               *endpoint,
		ChainID:                  137,
		DeveloperAAWalletAddress: common.HexToAddress("0x0000000000000000000000000000000000000aa1"),
		DeveloperPK:              common.Bytes2Hex(crypto.FromECDSA(key)),
	})
	require.NoError(t, err)

	calls := map[string]func() error{
		"RPC node": func() error {
			_, err := tr.ZerodevClient.EntryPoint.GetNonce(common.HexToAddress("0x0000000000000000000000000000000000000aa1"))
			return err
		},
		"bundler": func() error {
			_, err := tr.ZerodevClient.BundlerClient.GetUserOperationGasPrice()
			return err
		},
		"paymaster": func() error {
			_, err := tr.ZerodevClient.PaymasterClient.SponsorUserOperation(&zerodev.UserOperation{})
			return err
		},
		"signer": func() error {
			var chainID hexutil.Big
			return tr.ZerodevSigner.Client.CallContext(context.Background(), &chainID, "eth_chainId")
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- call() }()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the call didn't time out")
			}
		})
	}
}

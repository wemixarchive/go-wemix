// Regression for the local-only effectiveGasTip check in validateTx.
//
// In upstream go-ethereum a local transaction (RPC, or a sender listed in
// --txpool.locals) goes around the pool's pricing constraints. validateTx used
// to do the opposite for locals only: it rejected a local transaction whose
// effectiveGasTip at the current baseFee was below the minimum tip, while every
// other local branch (Pending, eviction, journal, miner ordering) exempted it.
// The same local mark was a penalty at entry and a privilege everywhere else,
// and the --txpool.locals price exemption never worked.
//
// Locals must enter below the minimum tip again. Remote entry keeps the
// effectiveGasTip check at params.MinBaseFee, and --txpool.nolocals still sends
// RPC transactions through it.
//
// A local still needs a gasFeeCap of at least params.MinBaseFee once EIP-1559
// is active. Below it the transaction fails the state transition at every
// baseFee, so it would never be mined and would block the sender's later
// nonces.
package core

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
)

// localTipTestMinTip is the pool's minimum tip in these tests.
const localTipTestMinTip = 100

// localTipEntry says how a transaction reaches the pool.
type localTipEntry int

const (
	entryRPC localTipEntry = iota // AddLocal: eth_sendRawTransaction
	entryP2P                      // AddRemote: a transaction relayed by a peer
)

func TestLocalTxExemptFromMinTip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// lockedSender lists the sender under --txpool.locals.
		lockedSender bool
		noLocals     bool
		// preLondon runs the pool on a chain without EIP-1559.
		preLondon bool
		entry     localTipEntry
		// build makes a transaction the pool's minimum tip rejects on the
		// remote path.
		build func(key *ecdsa.PrivateKey) *types.Transaction
		want  error
	}{
		{
			name:  "rpc legacy below min tip",
			entry: entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(localTipTestMinTip/2), key)
			},
			want: nil,
		},
		{
			name:  "rpc dynamic fee tip == feeCap == min tip",
			entry: entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, 100000, big.NewInt(localTipTestMinTip), big.NewInt(localTipTestMinTip), key)
			},
			want: nil,
		},
		{
			name:         "txpool.locals sender relayed by p2p",
			lockedSender: true,
			entry:        entryP2P,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(localTipTestMinTip/2), key)
			},
			want: nil,
		},
		{
			name:  "remote below min tip",
			entry: entryP2P,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(localTipTestMinTip/2), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:  "remote dynamic fee un-mineable at min base fee",
			entry: entryP2P,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, 100000, big.NewInt(localTipTestMinTip), big.NewInt(localTipTestMinTip), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:     "rpc under txpool.nolocals is remote",
			noLocals: true,
			entry:    entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, 100000, big.NewInt(localTipTestMinTip), big.NewInt(localTipTestMinTip), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:  "rpc legacy zero gas price",
			entry: entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(0), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:  "rpc dynamic fee feeCap below min base fee",
			entry: entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, 100000, big.NewInt(params.MinBaseFee-1), big.NewInt(0), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:  "rpc dynamic fee feeCap == min base fee with zero tip",
			entry: entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, 100000, big.NewInt(params.MinBaseFee), big.NewInt(0), key)
			},
			want: nil,
		},
		{
			name:         "txpool.locals sender zero gas price relayed by p2p",
			lockedSender: true,
			entry:        entryP2P,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(0), key)
			},
			want: ErrUnderpriced,
		},
		{
			name:      "rpc legacy zero gas price before london",
			preLondon: true,
			entry:     entryRPC,
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, 100000, big.NewInt(0), key)
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			key, _ := crypto.GenerateKey()
			sender := crypto.PubkeyToAddress(key.PublicKey)

			config := testTxPoolConfig
			config.NoLocals = tt.noLocals
			if tt.lockedSender {
				config.Locals = []common.Address{sender}
			}
			statedb, _ := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
			chainConfig := eip1559Config
			if tt.preLondon {
				cpy := *eip1559Config
				cpy.LondonBlock = nil
				chainConfig = &cpy
			}
			pool := NewTxPool(config, chainConfig, &testBlockChain{10000000, statedb, new(event.Feed)})
			defer pool.Stop()
			<-pool.initDoneCh

			// The test chain's head carries no base fee, so the pool's pending
			// base fee is nil. A live London chain always has one of at least
			// params.MinBaseFee; set it so the local path sees real conditions.
			if !tt.preLondon {
				pool.mu.Lock()
				pool.priced.SetBaseFee(big.NewInt(params.MinBaseFee))
				pool.mu.Unlock()
			}
			pool.SetGasPrice(big.NewInt(localTipTestMinTip))
			testAddBalance(pool, sender, new(big.Int).Mul(big.NewInt(1e18), big.NewInt(1e6)))

			tx := tt.build(key)
			var err error
			switch tt.entry {
			case entryRPC:
				err = pool.AddLocal(tx)
			case entryP2P:
				err = pool.addRemoteSync(tx)
			}
			if err != tt.want {
				t.Fatalf("add: got err %v, want %v", err, tt.want)
			}
			if tt.want == nil && pool.Get(tx.Hash()) == nil {
				t.Fatalf("accepted tx is not in the pool")
			}
			if err := validateTxPoolInternals(pool); err != nil {
				t.Fatalf("pool internal state corrupted: %v", err)
			}
		})
	}
}

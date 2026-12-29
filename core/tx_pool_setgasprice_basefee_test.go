// Reproduction for SetGasPrice keeping remote txs that can no longer be mined.
//
// Remote entry rejects a tx whose effectiveGasTip at the minimum baseFee
// (params.MinBaseFee) is below pool.gasPrice. SetGasPrice used to prune only by
// GasTipCap, so raising the minimum tip to exactly a tx's GasTipCap kept txs
// with GasFeeCap == GasTipCap. Those are un-mineable at any baseFee >= 1 and
// block every later nonce of the same account. The prune must use the same
// criterion as remote entry.
package core

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

const (
	pruneTestOldTip = 100
	pruneTestNewTip = 110
	pruneTestGas    = 100000
)

type pruneCase struct {
	name     string
	build    func(key *ecdsa.PrivateKey) *types.Transaction
	wantKept bool
}

// runPruneCases adds every case as a remote tx at pruneTestOldTip, raises the
// minimum tip to pruneTestNewTip, and checks which txs survive.
func runPruneCases(t *testing.T, config *params.ChainConfig, cases []pruneCase) {
	t.Helper()

	pool, _ := setupTxPoolWithConfig(config)
	defer pool.Stop()

	// The remote gate is governed by params.DropUnderPriced, which the test init
	// turns off. Turn it on for this case and restore it.
	prev := params.DropUnderPriced
	params.DropUnderPriced = true
	defer func() { params.DropUnderPriced = prev }()

	pool.SetGasPrice(big.NewInt(pruneTestOldTip))

	fund := new(big.Int).Mul(big.NewInt(1e18), big.NewInt(1e6))
	txs := make([]*types.Transaction, len(cases))
	for i, tc := range cases {
		key, _ := crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), fund)
		txs[i] = tc.build(key)
		if err := pool.addRemoteSync(txs[i]); err != nil {
			t.Fatalf("%s: remote add at tip %d: %v", tc.name, pruneTestOldTip, err)
		}
	}

	pool.SetGasPrice(big.NewInt(pruneTestNewTip))

	for i, tc := range cases {
		kept := pool.Get(txs[i].Hash()) != nil
		if kept != tc.wantKept {
			t.Errorf("%s: kept=%v, want %v", tc.name, kept, tc.wantKept)
		}
	}
	if err := validateTxPoolInternals(pool); err != nil {
		t.Fatalf("pool internal state corrupted: %v", err)
	}
}

func TestSetGasPricePrunesRemotesUnmineableAtMinBaseFee(t *testing.T) {
	// No t.Parallel(): flips the package global params.DropUnderPriced.
	runPruneCases(t, eip1559Config, []pruneCase{
		{
			name: "dynamic fee tip == feeCap == new tip",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, pruneTestGas, big.NewInt(pruneTestNewTip), big.NewInt(pruneTestNewTip), key)
			},
			wantKept: false,
		},
		{
			name: "legacy gasPrice == new tip",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, pruneTestGas, big.NewInt(pruneTestNewTip), key)
			},
			wantKept: false,
		},
		{
			name: "dynamic fee tip below new tip",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, pruneTestGas, big.NewInt(pruneTestNewTip+100), big.NewInt(pruneTestNewTip-1), key)
			},
			wantKept: false,
		},
		{
			name: "dynamic fee mineable at min baseFee",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return dynamicFeeTx(0, pruneTestGas, big.NewInt(pruneTestNewTip+params.MinBaseFee), big.NewInt(pruneTestNewTip), key)
			},
			wantKept: true,
		},
		{
			name: "legacy mineable at min baseFee",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, pruneTestGas, big.NewInt(pruneTestNewTip+params.MinBaseFee), key)
			},
			wantKept: true,
		},
	})
}

// Before London there is no baseFee and the miner compares the tip alone, so a
// legacy tx priced exactly at the new tip is still mineable and must stay.
func TestSetGasPriceKeepsTipOnlyMineableBeforeLondon(t *testing.T) {
	// No t.Parallel(): flips the package global params.DropUnderPriced.
	preLondon := *params.TestChainConfig
	preLondon.LondonBlock = nil
	runPruneCases(t, &preLondon, []pruneCase{
		{
			name: "legacy gasPrice == new tip",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, pruneTestGas, big.NewInt(pruneTestNewTip), key)
			},
			wantKept: true,
		},
		{
			name: "legacy gasPrice below new tip",
			build: func(key *ecdsa.PrivateKey) *types.Transaction {
				return pricedTransaction(0, pruneTestGas, big.NewInt(pruneTestNewTip-1), key)
			},
			wantKept: false,
		},
	})
}

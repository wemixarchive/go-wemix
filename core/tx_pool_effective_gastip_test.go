// Reproduction for the NoLocals effectiveGasTip bypass.
//
// validateTx checked effectiveGasTip (tip measured against baseFee) only on the
// local path. With --txpool.nolocals, an RPC transaction is handled as remote,
// so the only entry check was GasTipCap >= pool.gasPrice, which ignores baseFee.
// A tx with GasTipCap == GasFeeCap == pool.gasPrice passes that check but can
// never be mined, because the miner's effectiveGasTip = min(tip, feeCap-baseFee)
// stays below pool.gasPrice for any baseFee >= 1. Such a tx sat pending forever.
//
// This test adds such a tx on the remote path and expects it rejected at entry.
// It fails (RED) before the remote effectiveGasTip check is added and passes
// (GREEN) after. A control tx that can be mined must still be accepted.
package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func TestRemoteTxRejectedWhenUnmineableAtMinBaseFee(t *testing.T) {
	// No t.Parallel(): this test flips the package global params.DropUnderPriced,
	// so it must run in the sequential phase and restore it before the parallel
	// tests start.
	pool, _ := setupTxPoolWithConfig(eip1559Config)
	defer pool.Stop()

	// The effectiveGasTip gate is governed by params.DropUnderPriced, which the
	// test init turns off. Turn it on for this case and restore it.
	prev := params.DropUnderPriced
	params.DropUnderPriced = true
	defer func() { params.DropUnderPriced = prev }()

	pool.SetGasPrice(big.NewInt(100)) // pool.gasPrice = maxPriorityFeePerGas

	fund := new(big.Int).Mul(big.NewInt(1e18), big.NewInt(1e6))

	// Un-mineable: GasFeeCap == GasTipCap == pool.gasPrice. At the minimum
	// baseFee (1 wei) effectiveGasTip = min(100, 100-1) = 99 < 100, so it can
	// never be mined. The remote path must reject it at entry.
	badKey, _ := crypto.GenerateKey()
	testAddBalance(pool, crypto.PubkeyToAddress(badKey.PublicKey), fund)
	bad := dynamicFeeTx(0, 100000, big.NewInt(100), big.NewInt(100), badKey)
	if err := pool.AddRemote(bad); err != ErrUnderpriced {
		t.Fatalf("un-mineable remote tx: got err %v, want %v", err, ErrUnderpriced)
	}

	// Control, mineable: GasFeeCap high enough that effectiveGasTip at baseFee=1
	// is min(100, 201-1) = 100, which clears pool.gasPrice. Must be accepted.
	goodKey, _ := crypto.GenerateKey()
	testAddBalance(pool, crypto.PubkeyToAddress(goodKey.PublicKey), fund)
	good := dynamicFeeTx(0, 100000, big.NewInt(201), big.NewInt(100), goodKey)
	if err := pool.AddRemote(good); err != nil {
		t.Fatalf("mineable remote tx wrongly rejected: %v", err)
	}
}

// Before London there is no baseFee: the miner compares the tip alone, so a
// legacy tx priced exactly at pool.gasPrice is mineable and must still enter on
// the remote path. The minimum-baseFee gate must not apply here.
func TestRemoteLegacyTxAcceptedAtPoolPriceBeforeLondon(t *testing.T) {
	// No t.Parallel(): flips params.DropUnderPriced, see the test above.
	preLondon := *params.TestChainConfig
	preLondon.LondonBlock = nil
	pool, _ := setupTxPoolWithConfig(&preLondon)
	defer pool.Stop()

	prev := params.DropUnderPriced
	params.DropUnderPriced = true
	defer func() { params.DropUnderPriced = prev }()

	pool.SetGasPrice(big.NewInt(100))

	fund := new(big.Int).Mul(big.NewInt(1e18), big.NewInt(1e6))

	tests := []struct {
		name     string
		gasPrice int64
		want     error
	}{
		{name: "at pool price is mineable", gasPrice: 100, want: nil},
		{name: "below pool price", gasPrice: 99, want: ErrUnderpriced},
	}
	for _, tc := range tests {
		key, _ := crypto.GenerateKey()
		testAddBalance(pool, crypto.PubkeyToAddress(key.PublicKey), fund)
		tx := pricedTransaction(0, 100000, big.NewInt(tc.gasPrice), key)
		if err := pool.AddRemote(tx); err != tc.want {
			t.Errorf("%s: got err %v, want %v", tc.name, err, tc.want)
		}
	}
}

package misc

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// TestCalcBaseFeeWemixFloor pins the decrease path of the non-PoW CalcBaseFee
// to params.MinBaseFee. The txpool rejects remote transactions that cannot be
// mined at this floor, so the floor and that check must agree.
func TestCalcBaseFeeWemixFloor(t *testing.T) {
	// No t.Parallel(): this test swaps package globals and restores them.
	prevMethod := params.ConsensusMethod
	prevParams := wemixminer.GetBlockBuildParametersFunc
	defer func() {
		params.ConsensusMethod = prevMethod
		wemixminer.GetBlockBuildParametersFunc = prevParams
	}()
	params.ConsensusMethod = params.ConsensusETCD

	const (
		gasLimit            = 20000000
		gasTargetPercentage = 50 // gas target = 10,000,000
	)
	maxBaseFee := new(big.Int).Mul(big.NewInt(5000), big.NewInt(params.GWei))

	tests := []struct {
		name          string
		parentBaseFee int64
		changeRate    int64 // baseFeeMaxChangeRate, percent
		want          int64
	}{
		// An empty parent at a 100% change rate subtracts the whole base fee.
		{name: "clamped up to the floor", parentBaseFee: 1000, changeRate: 100, want: params.MinBaseFee},
		// The rounded delta is 0 and the parent is already at the floor.
		{name: "stays at the floor", parentBaseFee: params.MinBaseFee, changeRate: 50, want: params.MinBaseFee},
		// The rounded delta is 0 but the parent is above the floor, so it steps down by 1.
		{name: "steps down to the floor", parentBaseFee: params.MinBaseFee + 1, changeRate: 10, want: params.MinBaseFee},
	}
	for _, tc := range tests {
		rate := tc.changeRate
		wemixminer.GetBlockBuildParametersFunc = func(*big.Int, common.Hash) (int64, *big.Int, *big.Int, int64, int64, error) {
			return 15, maxBaseFee, big.NewInt(gasLimit), rate, gasTargetPercentage, nil
		}
		parent := &types.Header{
			Number:   common.Big32,
			GasLimit: gasLimit,
			GasUsed:  0,
			BaseFee:  big.NewInt(tc.parentBaseFee),
		}
		if have, want := CalcBaseFee(config(), parent), big.NewInt(tc.want); have.Cmp(want) != 0 {
			t.Errorf("%s: have %d, want %d", tc.name, have, want)
		}
	}
}

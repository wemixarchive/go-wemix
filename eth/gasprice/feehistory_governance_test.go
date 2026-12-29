// Reproduction for the fee-history governance fan-out (resource-exhaustion DoS).
//
// processBlock computed each block's nextBaseFee with misc.CalcBaseFee, which on
// Wemix (PoA) reads governance parameters. A wide eth_feeHistory range therefore
// called governance once per block, so a single request over N blocks fanned out
// into N governance reads. Because a historical block's nextBaseFee is already
// the next block's recorded BaseFee, the fix reads that header instead and only
// the newest block (no next header yet) still recomputes.
//
// This test drives FeeHistory with ConsensusMethod=PoA and a counting
// GetBlockBuildParameters hook. It fails (RED) before the fix because a historical
// range calls governance once per block, and passes (GREEN) after because a
// historical range calls it zero times and a head-ending range calls it exactly
// once (only the newest block). A second test checks that a next header from
// another fork (its ParentHash is not this block's hash) is not used.
package gasprice

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// stubGovernance switches CalcBaseFee to its governance branch and counts the
// governance reads until the test ends. The globals are package-wide, so tests
// using it must not call t.Parallel().
func stubGovernance(t *testing.T) *int64 {
	t.Helper()
	prevConsensus := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoA
	t.Cleanup(func() { params.ConsensusMethod = prevConsensus })

	var calls int64
	prevFn := wemixminer.GetBlockBuildParametersFunc
	wemixminer.GetBlockBuildParametersFunc = func(height *big.Int, hash common.Hash) (int64, *big.Int, *big.Int, int64, int64, error) {
		atomic.AddInt64(&calls, 1)
		return 15, big.NewInt(1e18), big.NewInt(0), 0, 100, nil
	}
	t.Cleanup(func() { wemixminer.GetBlockBuildParametersFunc = prevFn })
	return &calls
}

// forkedHeaderBackend serves the header at forkedNumber as if a reorg had
// replaced it: same fields, but a ParentHash from another fork.
type forkedHeaderBackend struct {
	*testBackend
	forkedNumber rpc.BlockNumber
}

func (b *forkedHeaderBackend) HeaderByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Header, error) {
	header, err := b.testBackend.HeaderByNumber(ctx, number)
	if err != nil || header == nil || number != b.forkedNumber {
		return header, err
	}
	forked := types.CopyHeader(header)
	forked.ParentHash = common.Hash{0x01}
	return forked, nil
}

func TestFeeHistoryHistoricalRangeAvoidsGovernance(t *testing.T) {
	// Build the chain in the default (PoW) mode; generating blocks under PoA
	// would require the governance/reward hooks this package does not wire up.
	backend := newTestBackend(t, big.NewInt(16), false)
	oracle := NewOracle(backend, Config{MaxHeaderHistory: 1000, MaxBlockHistory: 1000})

	// Flip the globals that gate CalcBaseFee's governance branch only for the
	// FeeHistory calls below.
	govCalls := stubGovernance(t)

	// A historical range (last < head). Every block's next header exists, so the
	// fix never calls governance. Before the fix each of the 10 blocks did.
	atomic.StoreInt64(govCalls, 0)
	first, _, baseFee, _, err := oracle.FeeHistory(context.Background(), 10, rpc.BlockNumber(30), nil)
	if err != nil {
		t.Fatalf("historical FeeHistory: %v", err)
	}
	if got := atomic.LoadInt64(govCalls); got != 0 {
		t.Fatalf("historical range called governance %d times; want 0 (next header supplies nextBaseFee)", got)
	}
	// Correctness: baseFee[i] is block (first+i)'s recorded BaseFee, and the
	// trailing entry is the next block's recorded BaseFee. 10 blocks -> 11 entries.
	if len(baseFee) != 11 {
		t.Fatalf("baseFee length = %d, want 11", len(baseFee))
	}
	for i, bf := range baseFee {
		if bf == nil {
			t.Fatalf("baseFee[%d] is nil", i)
		}
		want := backend.GetBlockByNumber(first.Uint64() + uint64(i)).BaseFee()
		if bf.Cmp(want) != 0 {
			t.Fatalf("baseFee[%d] = %s, want %s (header BaseFee)", i, bf, want)
		}
	}

	// A range ending at head: only the newest block (no next header yet) still
	// recomputes, so governance is called exactly once regardless of range width.
	atomic.StoreInt64(govCalls, 0)
	if _, _, _, _, err := oracle.FeeHistory(context.Background(), 10, rpc.LatestBlockNumber, nil); err != nil {
		t.Fatalf("head FeeHistory: %v", err)
	}
	if got := atomic.LoadInt64(govCalls); got != 1 {
		t.Fatalf("head-ending range called governance %d times; want 1 (only the newest block)", got)
	}
}

func TestFeeHistoryIgnoresNextHeaderFromAnotherFork(t *testing.T) {
	// Block 26 looks like it came from another fork, so block 25 must not take
	// its next base fee from it and recomputes instead. Percentiles make each
	// block's own header come from BlockByNumber, so only the next-header
	// lookups see the forked header.
	backend := &forkedHeaderBackend{
		testBackend:  newTestBackend(t, big.NewInt(16), false),
		forkedNumber: 26,
	}
	oracle := NewOracle(backend, Config{MaxHeaderHistory: 1000, MaxBlockHistory: 1000})
	govCalls := stubGovernance(t)

	if _, _, _, _, err := oracle.FeeHistory(context.Background(), 10, rpc.BlockNumber(30), []float64{50}); err != nil {
		t.Fatalf("FeeHistory: %v", err)
	}
	if got := atomic.LoadInt64(govCalls); got != 1 {
		t.Fatalf("range with one forked next header called governance %d times; want 1 (only block 25 recomputes)", got)
	}
}

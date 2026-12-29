package ethash

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// spoaTestChain is a minimal consensus.ChainHeaderReader over an in-memory
// header set. verifyHeader only needs the chain config and the parent lookup.
type spoaTestChain struct {
	config  *params.ChainConfig
	headers map[common.Hash]*types.Header
}

func newSPoATestChain(config *params.ChainConfig, headers ...*types.Header) *spoaTestChain {
	c := &spoaTestChain{config: config, headers: make(map[common.Hash]*types.Header)}
	for _, h := range headers {
		c.headers[h.Hash()] = h
	}
	return c
}

func (c *spoaTestChain) Config() *params.ChainConfig  { return c.config }
func (c *spoaTestChain) CurrentHeader() *types.Header { return nil }
func (c *spoaTestChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	if h := c.headers[hash]; h != nil && h.Number.Uint64() == number {
		return h
	}
	return nil
}
func (c *spoaTestChain) GetHeaderByNumber(number uint64) *types.Header { return nil }
func (c *spoaTestChain) GetHeaderByHash(hash common.Hash) *types.Header {
	return c.headers[hash]
}
func (c *spoaTestChain) GetTd(hash common.Hash, number uint64) *big.Int { return nil }

var _ consensus.ChainHeaderReader = (*spoaTestChain)(nil)

// newSPoATestHeader builds a header that passes every verifyHeader check
// except the ones a test changes on purpose. The difficulty is 1, which is what
// SPoA expects.
func newSPoATestHeader(number uint64, parent *types.Header, time uint64) *types.Header {
	h := &types.Header{
		Number:     new(big.Int).SetUint64(number),
		Time:       time,
		Difficulty: big.NewInt(1),
		GasLimit:   10_000_000,
		BaseFee:    big.NewInt(0),
		Fees:       big.NewInt(0),
	}
	if parent != nil {
		h.ParentHash = parent.Hash()
	}
	return h
}

// setSPoATestGlobals switches the wemix miner globals to the given consensus
// method with a block signature check that always succeeds, and restores the
// previous values when the test ends. It must not be used by parallel tests.
func setSPoATestGlobals(t *testing.T, method int) {
	t.Helper()
	prevMethod := params.ConsensusMethod
	prevVerify := wemixminer.VerifyBlockSigFunc
	prevParams := wemixminer.GetBlockBuildParametersFunc
	t.Cleanup(func() {
		params.ConsensusMethod = prevMethod
		wemixminer.VerifyBlockSigFunc = prevVerify
		wemixminer.GetBlockBuildParametersFunc = prevParams
	})
	params.ConsensusMethod = method
	wemixminer.VerifyBlockSigFunc = func(*big.Int, common.Hash, common.Address, []byte, common.Hash, []byte, bool) (bool, error) {
		return true, nil
	}
	// Leaving the build parameters unset makes VerifyEip1559Header return early,
	// so the test does not need governance state for the gas limit and base fee.
	wemixminer.GetBlockBuildParametersFunc = nil
}

func newSPoATestConfig(dalgonaBlock *big.Int) *params.ChainConfig {
	return &params.ChainConfig{
		ChainID:      big.NewInt(1111),
		LondonBlock:  big.NewInt(0),
		DalgonaBlock: dalgonaBlock,
	}
}

// TestVerifyHeaderSPoATimestampLowerBound checks the timestamp lower bound that
// SPoA applies from the Dalgona fork on: a timestamp older than the parent's is
// rejected, an equal one is accepted, and blocks before the fork keep the old
// rule that accepts both.
func TestVerifyHeaderSPoATimestampLowerBound(t *testing.T) {
	const (
		forkBlock = 100
		// Larger than the biggest negative delta below, so that parentTime+delta
		// never goes below zero and wraps when converted to uint64.
		parentTime = 10_000
	)
	tests := []struct {
		name    string
		method  int
		fork    *big.Int
		number  uint64
		delta   int64 // child.Time - parent.Time
		wantErr error
	}{
		// Before the fork the old rule applies, so even an older timestamp passes.
		{name: "before fork, newer", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock - 1, delta: 1},
		{name: "before fork, equal", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock - 1, delta: 0},
		{name: "before fork, older", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock - 1, delta: -1},
		{name: "before fork, much older", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock - 1, delta: -3600},

		// The fork block is the first block the new rule applies to.
		{name: "fork block, newer", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock, delta: 1},
		{name: "fork block, equal", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock, delta: 0},
		{name: "fork block, older", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock, delta: -1, wantErr: errOlderBlockTime},
		{name: "fork block, much older", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock, delta: -3600, wantErr: errOlderBlockTime},

		{name: "after fork, newer", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock + 1, delta: 1},
		{name: "after fork, equal", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock + 1, delta: 0},
		{name: "after fork, older", method: params.ConsensusETCD, fork: big.NewInt(forkBlock), number: forkBlock + 1, delta: -1, wantErr: errOlderBlockTime},

		// Without a scheduled fork nothing changes for SPoA.
		{name: "no fork, older", method: params.ConsensusETCD, fork: nil, number: forkBlock + 1, delta: -1},
		{name: "no fork, equal", method: params.ConsensusETCD, fork: nil, number: forkBlock + 1, delta: 0},

		// The PoW rule does not depend on the fork and still rejects an equal timestamp.
		{name: "pow, equal", method: params.ConsensusPoW, fork: big.NewInt(forkBlock), number: forkBlock, delta: 0, wantErr: errOlderBlockTime},
		{name: "pow, older", method: params.ConsensusPoW, fork: big.NewInt(forkBlock), number: forkBlock, delta: -1, wantErr: errOlderBlockTime},
		{name: "pow, no fork, equal", method: params.ConsensusPoW, fork: nil, number: forkBlock, delta: 0, wantErr: errOlderBlockTime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setSPoATestGlobals(t, tc.method)

			parent := newSPoATestHeader(tc.number-1, nil, parentTime)
			header := newSPoATestHeader(tc.number, parent, uint64(parentTime+tc.delta))
			chain := newSPoATestChain(newSPoATestConfig(tc.fork), parent)

			err := NewFaker().verifyHeader(chain, header, parent, false, false, parentTime)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("verifyHeader() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestVerifyHeaderSPoAFutureBoundKept checks that the future timestamp limit
// still applies to SPoA blocks on both sides of the Dalgona fork.
func TestVerifyHeaderSPoAFutureBoundKept(t *testing.T) {
	const (
		forkBlock  = 100
		parentTime = 1000
		now        = 2000
	)
	// ModeFake skips the future check, so the test needs a normal-mode engine.
	engine := &Ethash{config: Config{PowMode: ModeNormal}}

	tests := []struct {
		name    string
		number  uint64
		time    int64
		wantErr error
	}{
		{name: "before fork, within limit", number: forkBlock - 1, time: now + allowedFutureBlockTimeSeconds},
		{name: "before fork, over limit", number: forkBlock - 1, time: now + allowedFutureBlockTimeSeconds + 1, wantErr: consensus.ErrFutureBlock},
		{name: "fork block, within limit", number: forkBlock, time: now + allowedFutureBlockTimeSeconds},
		{name: "fork block, over limit", number: forkBlock, time: now + allowedFutureBlockTimeSeconds + 1, wantErr: consensus.ErrFutureBlock},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setSPoATestGlobals(t, params.ConsensusETCD)

			parent := newSPoATestHeader(tc.number-1, nil, parentTime)
			header := newSPoATestHeader(tc.number, parent, uint64(tc.time))
			chain := newSPoATestChain(newSPoATestConfig(big.NewInt(forkBlock)), parent)

			err := engine.verifyHeader(chain, header, parent, false, false, now)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("verifyHeader() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestVerifyHeadersSPoATimestampAcrossDalgona checks the batch path, where each
// header is verified against the previous header of the batch. The old rule
// holds until the fork block and the new rule starts at it.
func TestVerifyHeadersSPoATimestampAcrossDalgona(t *testing.T) {
	const forkBlock = 100
	setSPoATestGlobals(t, params.ConsensusETCD)

	p98 := newSPoATestHeader(forkBlock-2, nil, 1000)
	h99 := newSPoATestHeader(forkBlock-1, p98, 990)   // older than parent, before the fork
	h100 := newSPoATestHeader(forkBlock, h99, 990)    // equal to parent, at the fork
	h101 := newSPoATestHeader(forkBlock+1, h100, 989) // older than parent, after the fork
	h102 := newSPoATestHeader(forkBlock+2, h101, 989) // equal to parent, but its parent is invalid

	headers := []*types.Header{h99, h100, h101, h102}
	chain := newSPoATestChain(newSPoATestConfig(big.NewInt(forkBlock)), p98)

	abort, results := NewFaker().VerifyHeaders(chain, headers, make([]bool, len(headers)))
	defer close(abort)

	want := []error{nil, nil, errOlderBlockTime, nil}
	for i, w := range want {
		if err := <-results; !errors.Is(err, w) {
			t.Errorf("header %d (number %d): error = %v, want %v", i, headers[i].Number, err, w)
		}
	}
}

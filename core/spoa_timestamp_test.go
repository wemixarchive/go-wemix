package core

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// setSPoAChainTestGlobals switches the wemix miner globals to SPoA with a block
// signature that always verifies, and restores the previous values when the
// test ends. It must not be used by parallel tests.
func setSPoAChainTestGlobals(t *testing.T) {
	t.Helper()
	prevMethod := params.ConsensusMethod
	prevSign := wemixminer.SignBlockFunc
	prevVerify := wemixminer.VerifyBlockSigFunc
	prevParams := wemixminer.GetBlockBuildParametersFunc
	t.Cleanup(func() {
		params.ConsensusMethod = prevMethod
		wemixminer.SignBlockFunc = prevSign
		wemixminer.VerifyBlockSigFunc = prevVerify
		wemixminer.GetBlockBuildParametersFunc = prevParams
	})
	params.ConsensusMethod = params.ConsensusETCD
	wemixminer.SignBlockFunc = func(height *big.Int, parentHash, hash common.Hash) (common.Address, []byte, error) {
		return common.Address{0x01}, []byte{0x01}, nil
	}
	wemixminer.VerifyBlockSigFunc = func(*big.Int, common.Hash, common.Address, []byte, common.Hash, []byte, bool) (bool, error) {
		return true, nil
	}
	// Leaving the build parameters unset makes the gas limit and base fee checks
	// return early, so the test does not need governance state.
	wemixminer.GetBlockBuildParametersFunc = nil
}

// TestInsertChainSPoATimestampFromDalgona imports whole chains through
// BlockChain.InsertChain and checks the SPoA timestamp rule end to end: blocks
// before the Dalgona fork keep the old rule, so a chain that already holds a
// block older than its parent can still be synced from scratch, while from the
// fork block on an older block is rejected and an equal one is accepted.
func TestInsertChainSPoATimestampFromDalgona(t *testing.T) {
	const forkBlock = 3
	const noFailure = -1

	tests := []struct {
		name      string
		fork      *big.Int
		times     []uint64 // timestamps of blocks 1..n
		wantHead  uint64
		wantIndex int // index of the block InsertChain rejects, or noFailure
	}{
		{
			// Block 2 is older than block 1, which the canonical chain already has.
			name:      "older block before the fork is still imported",
			fork:      big.NewInt(forkBlock),
			times:     []uint64{100, 90, 95, 95, 96},
			wantHead:  5,
			wantIndex: noFailure,
		},
		{
			name:      "older block at the fork block is rejected",
			fork:      big.NewInt(forkBlock),
			times:     []uint64{100, 110, 105},
			wantHead:  2,
			wantIndex: 2,
		},
		{
			name:      "older block after the fork block is rejected",
			fork:      big.NewInt(forkBlock),
			times:     []uint64{100, 110, 120, 119},
			wantHead:  3,
			wantIndex: 3,
		},
		{
			// A producer that is behind schedule builds blocks with the same timestamp.
			name:      "equal timestamps from the fork block on are accepted",
			fork:      big.NewInt(forkBlock),
			times:     []uint64{100, 110, 110, 110, 111},
			wantHead:  5,
			wantIndex: noFailure,
		},
		{
			name:      "older block is accepted while no fork is scheduled",
			fork:      nil,
			times:     []uint64{100, 110, 105, 104},
			wantHead:  4,
			wantIndex: noFailure,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setSPoAChainTestGlobals(t)

			config := new(params.ChainConfig)
			*config = *params.TestChainConfig
			config.DalgonaBlock = tc.fork
			gspec := &Genesis{Config: config}

			engine := ethash.NewFaker()
			defer engine.Close()

			genDb := rawdb.NewMemoryDatabase()
			genesis := gspec.MustCommit(genDb)
			blocks, _ := GenerateChain(config, genesis, engine, genDb, len(tc.times), func(i int, b *BlockGen) {
				// OffsetTime refuses a timestamp that is not newer than the parent's, so set it directly.
				b.header.Time = tc.times[i]
			})

			chainDb := rawdb.NewMemoryDatabase()
			gspec.MustCommit(chainDb)
			chain, err := NewBlockChain(chainDb, nil, config, engine, vm.Config{}, nil, nil)
			if err != nil {
				t.Fatalf("failed to create chain: %v", err)
			}
			defer chain.Stop()

			index, err := chain.InsertChain(blocks)
			if tc.wantIndex == noFailure {
				if err != nil {
					t.Fatalf("InsertChain() failed at block index %d: %v", index, err)
				}
			} else {
				if err == nil {
					t.Fatalf("InsertChain() accepted the whole chain, want block index %d rejected", tc.wantIndex)
				}
				if !strings.Contains(err.Error(), "timestamp older than parent") {
					t.Errorf("InsertChain() error = %v, want timestamp older than parent", err)
				}
				if index != tc.wantIndex {
					t.Errorf("InsertChain() rejected block index %d, want %d", index, tc.wantIndex)
				}
			}
			if head := chain.CurrentBlock().NumberU64(); head != tc.wantHead {
				t.Errorf("head = %d, want %d", head, tc.wantHead)
			}
		})
	}
}

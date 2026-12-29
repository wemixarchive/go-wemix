// governance_state.go

package wemix

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	gov "github.com/ethereum/go-ethereum/wemix/bind"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

const (
	// governanceCallGas caps the gas of one governance call. It is a constant, so
	// the result of a call depends on the state only and not on the parent's
	// header. The value is the default of --rpc.gascap, which caps these calls
	// before the Dalgona fork.
	governanceCallGas = 105_000_000

	// governanceStateCacheSize is the number of blocks whose governance data is
	// kept. A lookup is repeated for the header check, the block check, the
	// transaction pool and block production, all near the head of the chain.
	governanceStateCacheSize = 128
)

// governanceChain is the block chain that governance data is read from.
type governanceChain interface {
	consensus.ChainHeaderReader

	// StateAt opens the state with the given root.
	StateAt(root common.Hash) (*state.StateDB, error)
}

// governanceState is the governance data after one block that the next block is
// verified and built with. It is shared by all readers and must not be modified.
type governanceState struct {
	// established is false until the governance contracts are deployed and have a
	// member. Any node may mine until then.
	established bool

	// members is the member list. If membersErr is not nil, the contracts do not
	// return a usable list and no block is valid on top of this state.
	members    *coinbaseEnodeEntry
	membersErr error

	// buildParams is nil if the contracts do not provide the parameters.
	buildParams *blockBuildParameters
}

// governanceReader reads governance data from the state after a given block,
// which can be on any branch. The result depends on nothing but that block.
type governanceReader struct {
	chain  governanceChain
	owner  common.Address // owner of the governance registry
	states *lru.LruCache  // block hash => *governanceState
}

func newGovernanceReader(chain governanceChain, owner common.Address) *governanceReader {
	return &governanceReader{
		chain:  chain,
		owner:  owner,
		states: lru.NewLruCache(governanceStateCacheSize, true),
	}
}

// readsParentState reports whether the governance data for the block at height is
// read from the state after its parent. It is so from the Dalgona fork on. Earlier
// blocks, and light clients at any height, look it up by block number through RPC.
func (ma *wemixAdmin) readsParentState(height *big.Int) bool {
	return ma.governance != nil && ma.governance.chain.Config().IsDalgona(height)
}

// stateAfter returns the governance data after the block (number, hash). The error
// wraps ErrStateUnavailable if this node does not hold the block or its state.
// Failures are not cached, since the state can become available later.
func (r *governanceReader) stateAfter(number *big.Int, hash common.Hash) (*governanceState, error) {
	if gs, ok := r.states.Get(hash).(*governanceState); ok {
		return gs, nil
	}
	header := r.chain.GetHeader(hash, number.Uint64())
	if header == nil {
		return nil, fmt.Errorf("%w: missing block %v %x", wemixminer.ErrStateUnavailable, number, hash)
	}
	statedb, err := r.chain.StateAt(header.Root)
	if err != nil {
		return nil, fmt.Errorf("%w: block %v %x: %v", wemixminer.ErrStateUnavailable, number, hash, err)
	}
	caller := newBlockStateCaller(r.chain, header, statedb)
	caller.gasCap = governanceCallGas
	gs := readGovernanceState(caller, header.Number, r.owner)
	// A failed read of the local database looks like a failed contract call to the
	// bindings. Report it, or the block would be judged by data this node misses.
	if err := statedb.Error(); err != nil {
		return nil, fmt.Errorf("%w: block %v %x: %v", wemixminer.ErrStateUnavailable, number, hash, err)
	}
	r.states.Put(hash, gs)
	return gs, nil
}

// readGovernanceState reads the governance data at number through caller. A call
// that fails is part of the result, as it fails on every node with that state.
func readGovernanceState(caller bind.ContractCaller, number *big.Int, owner common.Address) *governanceState {
	gs := &governanceState{}
	opts := &bind.CallOpts{Context: context.Background(), BlockNumber: number}
	contracts, err := gov.GetGovCallersByOwner(opts, caller, owner)
	if err != nil {
		return gs
	}
	count, err := contracts.GovImp.GetMemberLength(opts)
	if err == nil && count.Sign() == 0 {
		return gs
	}
	gs.established = true
	if err != nil {
		gs.membersErr = err
		return gs
	}
	if modifiedBlock, err := contracts.GovImp.ModifiedBlock(opts); err != nil {
		gs.membersErr = err
	} else if modifiedBlock.Sign() == 0 {
		gs.membersErr = wemixminer.ErrNotInitialized
	} else {
		gs.members, gs.membersErr = readCoinbaseEnodeEntry(opts, contracts.GovImp, modifiedBlock)
	}
	if p, err := readBlockBuildParameters(opts, contracts.EnvStorageImp); err == nil {
		p.height = number.Uint64()
		gs.buildParams = p
	}
	return gs
}

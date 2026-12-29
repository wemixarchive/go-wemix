// miner_limit.go

package wemix

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	wemixapi "github.com/ethereum/go-ethereum/wemix/api"
	gov "github.com/ethereum/go-ethereum/wemix/bind"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// collect mining peers states
func (ma *wemixAdmin) collectMinerStates(height *big.Int, hash common.Hash) []*wemixapi.WemixMinerStatus {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	e, err := ma.membersAt(ctx, height, hash)
	if err != nil {
		return nil
	}

	var states []*wemixapi.WemixMinerStatus
	for _, n := range e.nodes {
		if s, ok := miningPeers.Load(n.Name); ok {
			if status, ok := s.(*wemixapi.WemixMinerStatus); ok {
				states = append(states, status)
			}
		}
	}
	return states
}

// membersAt returns the governance members after the block (height, hash). They
// decide who may mine the next block, so the next height selects the lookup:
// the state after that very block from the Dalgona fork on, eth_call by number
// before it.
func (ma *wemixAdmin) membersAt(ctx context.Context, height *big.Int, hash common.Hash) (*coinbaseEnodeEntry, error) {
	if ma.readsParentState(new(big.Int).Add(height, common.Big1)) {
		gs, err := ma.governance.stateAfter(height, hash)
		if err != nil {
			return nil, err
		}
		if !gs.established {
			return nil, wemixminer.ErrNotInitialized
		}
		return gs.members, gs.membersErr
	}
	contracts, err := ma.getRegGovEnvContracts(ctx, height)
	if err != nil {
		return nil, wemixminer.ErrNotInitialized
	}
	return getCoinbaseEnodeCache(ctx, height, contracts.GovImp)
}

// get governance nodes at modifiedBlock at height
func getCoinbaseEnodeCache(ctx context.Context, height *big.Int, gov *gov.GovImp) (*coinbaseEnodeEntry, error) {
	opts := &bind.CallOpts{Context: ctx, BlockNumber: height}
	modifiedBlock, err := gov.ModifiedBlock(opts)
	if err != nil {
		return nil, err
	}
	if modifiedBlock.Sign() == 0 {
		return nil, wemixminer.ErrNotInitialized
	}

	// if found in cache, use it
	if e, ok := coinbaseEnodeCache.Load(modifiedBlock.Int64()); ok {
		return e.(*coinbaseEnodeEntry), nil
	}
	// otherwise, load it from the governance
	e, err := readCoinbaseEnodeEntry(opts, &gov.GovImpCaller, modifiedBlock)
	if err != nil {
		return nil, err
	}
	coinbaseEnodeCache.Store(modifiedBlock.Int64(), e)
	return e, nil
}

// readCoinbaseEnodeEntry reads the member list with opts.
func readCoinbaseEnodeEntry(opts *bind.CallOpts, gov *gov.GovImpCaller, modifiedBlock *big.Int) (*coinbaseEnodeEntry, error) {
	var (
		err         error
		count       *big.Int
		addr        common.Address
		name, enode []byte
		e           = &coinbaseEnodeEntry{
			modifiedBlock:  modifiedBlock,
			coinbase2enode: map[string][]byte{},
			enode2index:    map[string]int{},
		}
	)
	if count, err = gov.GetNodeLength(opts); err != nil {
		return nil, err
	}
	// do not cache an empty node list
	if count.Sign() <= 0 || !count.IsInt64() {
		return nil, wemixminer.ErrNotInitialized
	}
	for i := int64(1); i <= count.Int64(); i++ {
		ix := big.NewInt(i)
		if addr, err = gov.GetReward(opts, ix); err != nil {
			return nil, err
		}

		if output, err := gov.GetNode(opts, ix); err != nil {
			return nil, err
		} else {
			name, enode = output.Name, output.Enode
		}

		idv4, _ := toIdv4(hex.EncodeToString(enode))
		e.nodes = append(e.nodes, &wemixNode{
			Name:  string(name),
			Enode: string(enode), // note that this is not in hex unlike wemixAdmin
			Id:    idv4,
			Addr:  addr,
		})
		e.coinbase2enode[string(addr[:])] = enode
		e.enode2index[string(enode)] = int(i) // 1-based, not 0-based
	}
	return e, nil
}

// returns the reward address of the member with the given enode
func (e *coinbaseEnodeEntry) enodeExists(enode []byte) (common.Address, error) {
	ix, ok := e.enode2index[string(enode)]
	if !ok {
		return common.Address{}, ethereum.NotFound
	}
	return e.nodes[ix-1].Addr, nil
}

// returns wemix nodes after the block (height, hash)
func getNodesAt(height *big.Int, hash common.Hash) ([]*wemixNode, error) {
	e, err := admin.membersAt(context.Background(), height, hash)
	if err != nil {
		return nil, err
	}
	return e.nodes, nil
}

// minerOf returns the node id of the member that mined block, nil if its miner
// is not in e.
func (e *coinbaseEnodeEntry) minerOf(block *types.Header) []byte {
	if len(block.MinerNodeId) == 0 {
		return e.coinbase2enode[string(block.Coinbase[:])]
	}
	if _, ok := e.enode2index[string(block.MinerNodeId)]; !ok {
		return nil
	}
	return block.MinerNodeId
}

// return block's miner node id
func getBlockMiner(ctx context.Context, cli *ethclient.Client, entry *coinbaseEnodeEntry, height *big.Int) ([]byte, error) {
	// if already cached, use it
	if enode := height2enode.Get(height.Uint64()); enode != nil {
		return enode.([]byte), nil
	}
	block, err := cli.HeaderByNumber(ctx, height)
	if err != nil {
		return nil, err
	}
	enode := entry.minerOf(block)
	if enode != nil {
		height2enode.Put(height.Uint64(), enode)
	}
	return enode, nil
}

// minersBefore returns a function that reports the miner of the block
// (height, hash) on the first call and the miner of the next older block on
// every later call. If the block after (height, hash) is in the Dalgona fork,
// the blocks are the ancestors linked by parent hash; before it, they are the
// canonical blocks at each height.
func (ma *wemixAdmin) minersBefore(ctx context.Context, e *coinbaseEnodeEntry, height *big.Int, hash common.Hash) func() ([]byte, error) {
	if !ma.readsParentState(new(big.Int).Add(height, common.Big1)) {
		h := new(big.Int).Set(height)
		return func() ([]byte, error) {
			enode, err := getBlockMiner(ctx, ma.cli, e, h)
			h.Sub(h, common.Big1)
			return enode, err
		}
	}
	number := height.Uint64()
	return func() ([]byte, error) {
		block := ma.governance.chain.GetHeader(hash, number)
		if block == nil {
			return nil, fmt.Errorf("%w: missing block %d %x", wemixminer.ErrStateUnavailable, number, hash)
		}
		hash, number = block.ParentHash, number-1
		return e.minerOf(block), nil
	}
}

// A miner can mine one or less block within (member count / 2 + 1) blocks.
// It's reset when governance gets updated, i.e. search doesn't go back
// beyond modifiedBlock + 1.
// Not enforced if member count <= 2.
//
// withinMinerLimit reports whether enode may mine the block at height on top of
// parentHash. e holds the members after the parent block.
func (ma *wemixAdmin) withinMinerLimit(ctx context.Context, e *coinbaseEnodeEntry, height *big.Int, parentHash common.Hash, enode []byte) (bool, error) {
	// if count <= 2, not enforced
	if len(e.nodes) <= 2 {
		return true, nil
	}
	// the enode should not appear within the last (member count / 2) blocks
	limit := len(e.nodes) / 2
	if limit > int(height.Int64()-e.modifiedBlock.Int64()-1) {
		limit = int(height.Int64() - e.modifiedBlock.Int64() - 1)
	}
	nextMiner := ma.minersBefore(ctx, e, new(big.Int).Sub(height, common.Big1), parentHash)
	for ; limit > 0; limit-- {
		blockMinerEnode, err := nextMiner()
		if err != nil {
			return false, err
		}
		if bytes.Equal(enode[:], blockMinerEnode[:]) {
			return false, nil
		}
	}
	return true, nil
}

// check if self is eligible to mine height block on top of parentHash
func (ma *wemixAdmin) isEligibleMiner(height *big.Int, parentHash common.Hash) (bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	enode, err := hex.DecodeString(ma.self.Enode)
	if err != nil {
		return false, wemixminer.ErrNotInitialized
	}
	e, err := ma.membersAt(ctx, new(big.Int).Sub(height, common.Big1), parentHash)
	if err != nil {
		return false, err
	}
	return ma.withinMinerLimit(ctx, e, height, parentHash, enode)
}

// It's reset when governance gets updated, i.e. search doesn't go back
// beyond modifiedBlock + 1.
// Not enforced if member count <= 2.
func (ma *wemixAdmin) nextMinerCandidates(height *big.Int, hash common.Hash) ([]*wemixNode, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	e, err := ma.membersAt(ctx, height, hash)
	if err != nil {
		return nil, err
	}

	m := map[string]float64{}
	dix := (int(height.Int64()) + 1) % len(e.nodes) // default miner = height % member count
	for i, n := range e.nodes {
		if i < dix {
			i += len(e.nodes)
		}
		// score, the closer to the default miner, the lower the score
		m[n.Enode] = float64(len(e.nodes)-(i-dix)) / float64(2*len(e.nodes))
	}
	limit := len(e.nodes) / 2
	if len(e.nodes) <= 2 {
		limit = 0
	} else if limit > int(height.Int64()-e.modifiedBlock.Int64()-1) {
		limit = int(height.Int64() - e.modifiedBlock.Int64() - 1)
	}
	tooBig := float64(1000000000.0)
	nextMiner := ma.minersBefore(ctx, e, height, hash)
	for ix := 0; ix < len(e.nodes); ix++ {
		blockMinerEnode, err := nextMiner()
		if err != nil {
			continue
		}
		senode := string(blockMinerEnode)
		score := 1.0
		if ix < limit {
			score = tooBig
		}
		m[senode] += score
	}

	var keys []string
	for k, v := range m {
		if v <= tooBig {
			keys = append(keys, k)
		}
	}
	sort.SliceStable(keys, func(i, j int) bool {
		return m[keys[i]] < m[keys[j]]
	})
	var miners []*wemixNode
	for _, k := range keys {
		if nix, ok := e.enode2index[k]; !ok || nix <= 0 {
			continue
		} else {
			miners = append(miners, e.nodes[nix-1])
		}
	}
	return miners, nil
}

// elect the most eligible candidate as the next leader
func (ma *wemixAdmin) electNextMiner(height *big.Int, hash common.Hash) error {
	tstart := time.Now()
	enode, err := hex.DecodeString(ma.self.Enode)
	if err != nil {
		return wemixminer.ErrNotInitialized
	}
	candidates, err := ma.nextMinerCandidates(height, hash)
	if err != nil {
		return err
	}
	// miningPeers map
	peers := ma.collectMinerStates(height, hash)
	closeEnough := int64(2)
	peersMap := map[string]*wemixapi.WemixMinerStatus{}
	if len(peers) > 0 {
		for _, p := range peers {
			if p.Status == "up" && height.Int64()-p.LatestBlockHeight.Int64() <= closeEnough {
				peersMap[p.NodeName] = p
			}
		}
	}

	for _, next := range candidates {
		if bytes.Equal(enode, []byte(next.Enode)) {
			return nil
		}
		if len(peers) > 0 {
			if _, ok := peersMap[next.Name]; !ok {
				continue
			}
		} else if !admin.isPeerUp(next.Id) {
			continue
		}
		if err = admin.etcdMoveLeader(next.Name); err == nil {
			log.Debug("new miner elected", "leader", next.Name, "height", height.Uint64()+1, "took", time.Since(tstart))
			return nil
		}
	}
	log.Error("failed to elect a new miner", "height", height.Uint64()+1, "took", time.Since(tstart))
	return nil
}

// refreshCoinbaseEnodeCache loads the governance data for the block after head.
func refreshCoinbaseEnodeCache(head *types.Header) {
	_, _ = admin.nextMinerCandidates(head.Number, head.Hash())
}

// EOF

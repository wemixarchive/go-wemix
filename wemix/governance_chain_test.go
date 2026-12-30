// governance_chain_test.go

// Tests of the governance rules on a real block chain: blocks are produced by one
// node and imported by another one, and governance changes are transactions.
package wemix

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// testNetwork is the genesis and the members that the nodes of a test share.
type testNetwork struct {
	t       *testing.T
	genesis *core.Genesis
	members map[string]*stubMember
	list    []*stubMember
}

// newTestNetwork starts with the first count of the named members.
func newTestNetwork(t *testing.T, dalgona int64, count int, names ...string) *testNetwork {
	t.Helper()
	setGovernanceHooks(t)
	config := *params.TestChainConfig
	config.LondonBlock = common.Big0
	config.PangyoBlock = common.Big0 // the miner limit
	config.DalgonaBlock = big.NewInt(dalgona)
	n := &testNetwork{
		t:       t,
		members: map[string]*stubMember{},
		list:    newStubMembers(t, names...),
		genesis: &core.Genesis{
			Config:     &config,
			GasLimit:   stubGasLimit,
			BaseFee:    big.NewInt(stubBaseFee),
			Difficulty: common.Big1,
			Alloc:      core.GenesisAlloc{},
		},
	}
	for _, m := range n.list {
		n.members[m.name] = m
		n.genesis.Alloc[m.coinbase] = core.GenesisAccount{Balance: big.NewInt(params.Ether * 9)}
	}
	// revision 0 means that the governance is not initialized
	initial := &stubGovernance{modifiedBlock: 1, members: n.list[:count], changeRate: 55}
	for addr, slots := range initial.storage(t) {
		n.genesis.Alloc[addr] = core.GenesisAccount{Code: stubCode, Storage: slots, Balance: common.Big0}
	}
	return n
}

// testNode is a node with its own database and governance cache.
type testNode struct {
	net   *testNetwork
	db    ethdb.Database
	chain *core.BlockChain
	api   *testEthAPI
	admin *wemixAdmin
}

func (n *testNetwork) node() *testNode {
	n.t.Helper()
	db := rawdb.NewMemoryDatabase()
	n.genesis.MustCommit(db)
	// the engine as gwemix sets it up, with faked PoW
	chain, err := core.NewBlockChain(db, nil, n.genesis.Config, beacon.New(ethash.NewFaker()), vm.Config{}, nil, nil)
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(chain.Stop)

	api := &testEthAPI{chain: chain}
	server := rpc.NewServer()
	n.t.Cleanup(server.Stop)
	if err := server.RegisterName("eth", api); err != nil {
		n.t.Fatal(err)
	}
	client := rpc.DialInProc(server)
	n.t.Cleanup(client.Close)
	return &testNode{
		net:   n,
		db:    db,
		chain: chain,
		api:   api,
		admin: &wemixAdmin{
			lock:        &sync.Mutex{},
			bootAccount: stubOwner,
			rpcCli:      client,
			cli:         ethclient.NewClient(client),
			governance:  newGovernanceReader(chain, stubOwner),
		},
	}
}

// testEthAPI is the part of a node's RPC that the lookups by number use.
type testEthAPI struct {
	chain    *core.BlockChain
	requests int32
}

func (api *testEthAPI) header(number rpc.BlockNumber) (*types.Header, error) {
	atomic.AddInt32(&api.requests, 1)
	if number == rpc.LatestBlockNumber {
		return api.chain.CurrentHeader(), nil
	}
	if h := api.chain.GetHeaderByNumber(uint64(number)); h != nil {
		return h, nil
	}
	return nil, ethereum.NotFound
}

type testCallArgs struct {
	To   *common.Address `json:"to"`
	Data hexutil.Bytes   `json:"data"`
}

func (api *testEthAPI) Call(ctx context.Context, args testCallArgs, number rpc.BlockNumber) (hexutil.Bytes, error) {
	h, err := api.header(number)
	if err != nil {
		return nil, err
	}
	statedb, err := api.chain.StateAt(h.Root)
	if err != nil {
		return nil, err
	}
	return newBlockStateCaller(api.chain, h, statedb).CallContract(ctx, ethereum.CallMsg{To: args.To, Data: args.Data}, nil)
}

func (api *testEthAPI) GetBlockByNumber(number rpc.BlockNumber, _ bool) (*types.Header, error) {
	return api.header(number)
}

func (n *testNode) insert(blocks ...*types.Block) (int, error) {
	admin = n.admin
	return n.chain.InsertChain(blocks)
}

func (n *testNode) mustInsert(blocks ...*types.Block) {
	n.net.t.Helper()
	if i, err := n.insert(blocks...); err != nil {
		n.net.t.Fatalf("block %d: %v", blocks[i].Number(), err)
	}
	if head, want := n.chain.CurrentBlock(), blocks[len(blocks)-1]; head.Hash() != want.Hash() {
		n.net.t.Fatalf("head = %d %x, want %d %x", head.Number(), head.Hash(), want.Number(), want.Hash())
	}
}

// build makes a block by miner on the node's head without importing it.
func (n *testNode) build(miner string, gen func(*core.BlockGen)) *types.Block {
	n.net.t.Helper()
	admin = n.admin
	m := n.net.members[miner]
	wemixminer.SignBlockFunc = makeSignBlockFunc(m.key)
	blocks, _ := core.GenerateChain(n.net.genesis.Config, n.chain.CurrentBlock(), n.chain.Engine(), n.db, 1, func(_ int, b *core.BlockGen) {
		b.SetCoinbase(m.coinbase)
		if gen != nil {
			gen(b)
		}
	})
	return blocks[0]
}

// mine extends the node's chain with one block by each miner.
func (n *testNode) mine(miners ...string) []*types.Block {
	n.net.t.Helper()
	var blocks []*types.Block
	for _, miner := range miners {
		block := n.build(miner, nil)
		n.mustInsert(block)
		blocks = append(blocks, block)
	}
	return blocks
}

// change extends the node's chain with a block by miner that changes the
// governance contracts to g.
func (n *testNode) change(miner string, g *stubGovernance) *types.Block {
	n.net.t.Helper()
	t, m := n.net.t, n.net.members[miner]
	block := n.build(miner, func(b *core.BlockGen) {
		for addr, slots := range g.storage(t) {
			keys := make([]common.Hash, 0, len(slots))
			for key := range slots {
				keys = append(keys, key)
			}
			sort.Slice(keys, func(i, j int) bool { return keys[i].Big().Cmp(keys[j].Big()) < 0 })
			var data []byte
			for _, key := range keys {
				data = append(append(data, key[:]...), slots[key].Bytes()...)
			}
			to := addr
			tx, err := types.SignNewTx(m.key, types.LatestSigner(n.net.genesis.Config), &types.LegacyTx{
				Nonce: b.TxNonce(m.coinbase), To: &to, Gas: 8_000_000, GasPrice: b.BaseFee(), Data: data,
			})
			if err != nil {
				t.Fatal(err)
			}
			b.AddTx(tx)
		}
	})
	n.mustInsert(block)
	return block
}

// Two branches fork at block 3. Block 4 changes the governance on both, so both
// revisions carry the same number: one removes D, the other one changes the base
// fee parameters. A node that switches between them in batches accepts both.
func TestImportSwitchesBetweenBranches(t *testing.T) {
	net := newTestNetwork(t, 0, 4, "A", "B", "C", "D")
	x, y := net.node(), net.node()
	common3 := x.mine("A", "B", "C")
	y.mustInsert(common3...)

	bx := []*types.Block{x.change("A", &stubGovernance{modifiedBlock: 4, members: net.list[:3], changeRate: 55})}
	bx = append(bx, x.mine("B", "C", "B", "A")...)
	by := []*types.Block{y.change("D", &stubGovernance{modifiedBlock: 4, members: net.list, changeRate: 10})}
	by = append(by, y.mine("D", "A", "C", "D", "B", "A")...)
	bx = append(bx, x.mine("C", "B", "A", "C")...)

	if _, err := x.insert(x.build("D", nil)); !errors.Is(err, consensus.ErrUnauthorized) {
		t.Fatalf("D is no member on X, got %v", err)
	}

	node := net.node()
	node.mustInsert(common3...)
	node.mustInsert(bx[:5]...) // head on X, block 8
	node.mustInsert(by...)     // reorg to Y, block 10
	node.mustInsert(bx...)     // and back to X, block 12

	// Rewind to the fork point and follow Y with everything cached for X.
	admin = node.admin
	if err := node.chain.SetHead(3); err != nil {
		t.Fatal(err)
	}
	node.mustInsert(by...)
}

// Within a batch the state after a block's parent does not exist yet when the
// headers are checked. The block must still be rejected before it is executed.
func TestImportChecksEveryBlockOfBatch(t *testing.T) {
	net := newTestNetwork(t, 0, 4, "A", "B", "C", "D", "E")
	producer := net.node()
	blocks := producer.mine("A", "B", "C")
	// a valid sibling of block 3
	uncle := blocks[2].Header()
	uncle.Time++
	for _, tc := range []struct {
		name  string
		block *types.Block
		want  string
	}{
		{"no member", producer.build("E", nil), consensus.ErrUnauthorized.Error()},
		{"miner limit", producer.build("B", nil), consensus.ErrUnauthorized.Error()},
		{"base fee", resign(t, net.members["D"], producer.build("D", nil), func(h *types.Header) { h.BaseFee.Add(h.BaseFee, common.Big1) }), "invalid baseFee"},
		{"no base fee", resign(t, net.members["D"], producer.build("D", nil), func(h *types.Header) { h.BaseFee = nil }), "missing baseFee"},
		{"uncle", types.NewBlock(producer.build("D", nil).Header(), nil, []*types.Header{uncle}, nil, trie.NewStackTrie(nil)), "uncles are not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := net.node()
			i, err := node.insert(append(append([]*types.Block{}, blocks...), tc.block)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("import = %v, want %q", err, tc.want)
			}
			if i != 3 {
				t.Errorf("failed at block index %d, want 3", i)
			}
			if tc.name != "no base fee" && node.chain.CurrentBlock().NumberU64() != 3 {
				t.Errorf("head = %d, want 3", node.chain.CurrentBlock().NumberU64())
			}
			// On top of a known state the header check alone rejects it, except for
			// the uncle, which is not part of the header.
			if err := producer.chain.Engine().VerifyHeader(producer.chain, tc.block.Header(), true); tc.name != "uncle" && err == nil {
				t.Error("the header passed on top of a known state")
			}
		})
	}
}

// A propagated block is checked alone with VerifyHeader before it is relayed. If
// the parent's state is missing here, as for a parent kept on a side branch
// without state, the rules that read it cannot be decided. VerifyHeader must say
// so instead of passing the header, or the block fetcher relays an unchecked
// block. A batch keeps passing such headers; the block validator decides them.
func TestVerifyHeaderReportsUndecided(t *testing.T) {
	net := newTestNetwork(t, 0, 4, "A", "B", "C", "D", "E")
	producer := net.node()
	blocks := producer.mine("A", "B")
	// a transfer, so that the parent's state root differs from its parent's
	c := net.members["C"]
	parent := producer.build("C", func(b *core.BlockGen) {
		tx, err := types.SignNewTx(c.key, types.LatestSigner(net.genesis.Config), &types.LegacyTx{
			Nonce: b.TxNonce(c.coinbase), To: &net.members["A"].coinbase, Value: common.Big1, Gas: params.TxGas, GasPrice: b.BaseFee(),
		})
		if err != nil {
			t.Fatal(err)
		}
		b.AddTx(tx)
	})
	producer.mustInsert(parent)
	blocks = append(blocks, parent)
	outsider, member := producer.build("E", nil), producer.build("D", nil)

	node := net.node()
	node.mustInsert(blocks[:2]...)
	// the parent of the new blocks, stored without its state
	rawdb.WriteBlock(node.db, blocks[2])
	admin = node.admin
	engine := node.chain.Engine()
	for _, block := range []*types.Block{outsider, member} {
		if err := engine.VerifyHeader(node.chain, block.Header(), true); !errors.Is(err, consensus.ErrUndecidedHeader) {
			t.Errorf("block %d by %x: VerifyHeader = %v without the parent state, want ErrUndecidedHeader", block.NumberU64(), block.Coinbase(), err)
		}
		abort, results := engine.VerifyHeaders(node.chain, []*types.Header{block.Header()}, []bool{true})
		if err := <-results; err != nil {
			t.Errorf("block %d by %x: VerifyHeaders = %v, want nil", block.NumberU64(), block.Coinbase(), err)
		}
		close(abort)
	}
	// With the parent state the same check decides.
	admin = producer.admin
	if err := engine.VerifyHeader(producer.chain, outsider.Header(), true); !errors.Is(err, consensus.ErrUnauthorized) {
		t.Errorf("VerifyHeader on top of the state = %v, want ErrUnauthorized", err)
	}
	if err := engine.VerifyHeader(producer.chain, member.Header(), true); err != nil {
		t.Errorf("VerifyHeader of a member's block = %v, want nil", err)
	}
}

// resign returns block with a changed header, signed again by m.
func resign(t *testing.T, m *stubMember, block *types.Block, change func(*types.Header)) *types.Block {
	t.Helper()
	h := block.Header()
	change(h)
	_, sig, err := makeSignBlockFunc(m.key)(h.Number, h.ParentHash, h.Root)
	if err != nil {
		t.Fatal(err)
	}
	h.MinerNodeSig = sig
	return block.WithSeal(h)
}

// The fork block is the first one that is checked against its parent's state.
// Blocks before it are looked up by number through RPC, from it on RPC is not used.
func TestImportAcrossForkBlock(t *testing.T) {
	net := newTestNetwork(t, 3, 4, "A", "B", "C", "D", "E")
	producer := net.node()
	before := producer.mine("A", "B")
	if atomic.LoadInt32(&producer.api.requests) == 0 {
		t.Error("the blocks before the fork were not looked up through RPC")
	}
	atomic.StoreInt32(&producer.api.requests, 0)
	fork, bad := producer.build("C", nil), producer.build("E", nil)
	producer.mustInsert(fork)
	after := producer.mine("D", "A")
	if n := atomic.LoadInt32(&producer.api.requests); n != 0 {
		t.Errorf("%d RPC requests for blocks from the fork on", n)
	}

	node := net.node()
	if i, err := node.insert(append(append([]*types.Block{}, before...), bad)...); i != 2 || !errors.Is(err, consensus.ErrUnauthorized) {
		t.Fatalf("fork block by E = %d, %v, want 2, ErrUnauthorized", i, err)
	}
	node.mustInsert(append([]*types.Block{fork}, after...)...)
}

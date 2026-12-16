// Copyright 2018 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package miner

import (
	"errors"
	"math/big"
	"math/rand"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

const (
	// testCode is the testing contract binary code which will initialises some
	// variables in constructor
	testCode = "0x60806040527fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff0060005534801561003457600080fd5b5060fc806100436000396000f3fe6080604052348015600f57600080fd5b506004361060325760003560e01c80630c4dae8814603757806398a213cf146053575b600080fd5b603d607e565b6040518082815260200191505060405180910390f35b607c60048036036020811015606757600080fd5b81019080803590602001909291905050506084565b005b60005481565b806000819055507fe9e44f9f7da8c559de847a3232b57364adc0354f15a2cd8dc636d54396f9587a6000546040518082815260200191505060405180910390a15056fea265627a7a723058208ae31d9424f2d0bc2a3da1a5dd659db2d71ec322a17db8f87e19e209e3a1ff4a64736f6c634300050a0032"

	// testGas is the gas required for contract deployment.
	testGas = 144109
)

var (
	// Test chain configurations
	testTxPoolConfig  core.TxPoolConfig
	ethashChainConfig *params.ChainConfig
	cliqueChainConfig *params.ChainConfig

	// Test accounts
	testBankKey, _  = crypto.GenerateKey()
	testBankAddress = crypto.PubkeyToAddress(testBankKey.PublicKey)
	testBankFunds   = big.NewInt(1000000000000000000)

	testUserKey, _  = crypto.GenerateKey()
	testUserAddress = crypto.PubkeyToAddress(testUserKey.PublicKey)

	// Test transactions
	pendingTxs []*types.Transaction
	newTxs     []*types.Transaction

	testConfig = &Config{
		Recommit: time.Second,
		GasCeil:  params.GenesisGasLimit,
	}
)

func init() {
	testTxPoolConfig = core.DefaultTxPoolConfig
	testTxPoolConfig.Journal = ""
	ethashChainConfig = new(params.ChainConfig)
	*ethashChainConfig = *params.TestChainConfig
	cliqueChainConfig = new(params.ChainConfig)
	*cliqueChainConfig = *params.TestChainConfig
	cliqueChainConfig.Clique = &params.CliqueConfig{
		Period: 10,
		Epoch:  30000,
	}

	signer := types.LatestSigner(params.TestChainConfig)
	tx1 := types.MustSignNewTx(testBankKey, signer, &types.AccessListTx{
		ChainID:  params.TestChainConfig.ChainID,
		Nonce:    0,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	pendingTxs = append(pendingTxs, tx1)

	tx2 := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce:    1,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	newTxs = append(newTxs, tx2)

	rand.Seed(time.Now().UnixNano())
}

// testWorkerBackend implements worker.Backend interfaces and wraps all information needed during the testing.
type testWorkerBackend struct {
	db         ethdb.Database
	txPool     *core.TxPool
	chain      *core.BlockChain
	testTxFeed event.Feed
	genesis    *core.Genesis
	uncleBlock *types.Block
}

func newTestWorkerBackend(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, n int) *testWorkerBackend {
	return newTestWorkerBackendWithCache(t, &core.CacheConfig{TrieDirtyDisabled: true}, chainConfig, engine, db, n)
}

// newTestWorkerBackendWithCache is newTestWorkerBackend with a caller-supplied
// cache config, e.g. to enable snapshots so that StateDB runs a trie prefetcher.
func newTestWorkerBackendWithCache(t *testing.T, cacheConfig *core.CacheConfig, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, n int) *testWorkerBackend {
	var gspec = core.Genesis{
		Config: chainConfig,
		Alloc:  core.GenesisAlloc{testBankAddress: {Balance: testBankFunds}},
	}

	switch e := engine.(type) {
	case *clique.Clique:
		gspec.ExtraData = make([]byte, 32+common.AddressLength+crypto.SignatureLength)
		copy(gspec.ExtraData[32:32+common.AddressLength], testBankAddress.Bytes())
		e.Authorize(testBankAddress, func(account accounts.Account, s string, data []byte) ([]byte, error) {
			return crypto.Sign(crypto.Keccak256(data), testBankKey)
		})
	case *ethash.Ethash:
	default:
		t.Fatalf("unexpected consensus engine type: %T", engine)
	}
	genesis := gspec.MustCommit(db)

	chain, _ := core.NewBlockChain(db, cacheConfig, gspec.Config, engine, vm.Config{}, nil, nil)
	txpool := core.NewTxPool(testTxPoolConfig, chainConfig, chain)

	// Generate a small n-block chain and an uncle block for it
	if n > 0 {
		blocks, _ := core.GenerateChain(chainConfig, genesis, engine, db, n, func(i int, gen *core.BlockGen) {
			gen.SetCoinbase(testBankAddress)
		})
		if _, err := chain.InsertChain(blocks); err != nil {
			t.Fatalf("failed to insert origin chain: %v", err)
		}
	}
	parent := genesis
	if n > 0 {
		parent = chain.GetBlockByHash(chain.CurrentBlock().ParentHash())
	}
	blocks, _ := core.GenerateChain(chainConfig, parent, engine, db, 1, func(i int, gen *core.BlockGen) {
		gen.SetCoinbase(testUserAddress)
	})

	return &testWorkerBackend{
		db:         db,
		chain:      chain,
		txPool:     txpool,
		genesis:    &gspec,
		uncleBlock: blocks[0],
	}
}

func (b *testWorkerBackend) BlockChain() *core.BlockChain { return b.chain }
func (b *testWorkerBackend) TxPool() *core.TxPool         { return b.txPool }
func (b *testWorkerBackend) StateAtBlock(block *types.Block, reexec uint64, base *state.StateDB, checkLive bool, preferDisk bool) (statedb *state.StateDB, err error) {
	return nil, errors.New("not supported")
}

func (b *testWorkerBackend) newRandomUncle() *types.Block {
	var parent *types.Block
	cur := b.chain.CurrentBlock()
	if cur.NumberU64() == 0 {
		parent = b.chain.Genesis()
	} else {
		parent = b.chain.GetBlockByHash(b.chain.CurrentBlock().ParentHash())
	}
	blocks, _ := core.GenerateChain(b.chain.Config(), parent, b.chain.Engine(), b.db, 1, func(i int, gen *core.BlockGen) {
		var addr = make([]byte, common.AddressLength)
		rand.Read(addr)
		gen.SetCoinbase(common.BytesToAddress(addr))
	})
	return blocks[0]
}

func (b *testWorkerBackend) newRandomTx(creation bool) *types.Transaction {
	var tx *types.Transaction
	gasPrice := big.NewInt(10 * params.InitialBaseFee)
	if creation {
		tx, _ = types.SignTx(types.NewContractCreation(b.txPool.Nonce(testBankAddress), big.NewInt(0), testGas, gasPrice, common.FromHex(testCode)), types.HomesteadSigner{}, testBankKey)
	} else {
		tx, _ = types.SignTx(types.NewTransaction(b.txPool.Nonce(testBankAddress), testUserAddress, big.NewInt(1000), params.TxGas, gasPrice, nil), types.HomesteadSigner{}, testBankKey)
	}
	return tx
}

func newTestWorker(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, blocks int) (*worker, *testWorkerBackend) {
	backend := newTestWorkerBackend(t, chainConfig, engine, db, blocks)
	backend.txPool.AddLocals(pendingTxs)
	w := newWorker(testConfig, chainConfig, engine, backend, new(event.TypeMux), nil, false)
	w.setEtherbase(testBankAddress)
	return w, backend
}

func TestGenerateBlockAndImportEthash(t *testing.T) {
	testGenerateBlockAndImport(t, false)
}

func TestGenerateBlockAndImportClique(t *testing.T) {
	testGenerateBlockAndImport(t, true)
}

func testGenerateBlockAndImport(t *testing.T, isClique bool) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	var (
		engine      consensus.Engine
		chainConfig *params.ChainConfig
		db          = rawdb.NewMemoryDatabase()
	)
	if isClique {
		chainConfig = params.AllCliqueProtocolChanges
		chainConfig.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
		engine = clique.New(chainConfig.Clique, db)
	} else {
		chainConfig = params.AllEthashProtocolChanges
		engine = ethash.NewFaker()
	}

	chainConfig.LondonBlock = big.NewInt(0)
	w, b := newTestWorker(t, chainConfig, engine, db, 0)
	defer w.close()

	// This test chain imports the mined blocks.
	db2 := rawdb.NewMemoryDatabase()
	b.genesis.MustCommit(db2)
	chain, _ := core.NewBlockChain(db2, nil, b.chain.Config(), engine, vm.Config{}, nil, nil)
	defer chain.Stop()

	// Ignore empty commit here for less noise.
	w.skipSealHook = func(task *task) bool {
		return len(task.receipts) == 0
	}

	// Wait for mined blocks.
	sub := w.mux.Subscribe(core.NewMinedBlockEvent{})
	defer sub.Unsubscribe()

	// Start mining!
	w.start()

	for i := 0; i < 5; i++ {
		b.txPool.AddLocal(b.newRandomTx(true))
		b.txPool.AddLocal(b.newRandomTx(false))
		w.postSideBlock(core.ChainSideEvent{Block: b.newRandomUncle()})
		w.postSideBlock(core.ChainSideEvent{Block: b.newRandomUncle()})

		select {
		case ev := <-sub.Chan():
			block := ev.Data.(core.NewMinedBlockEvent).Block
			if _, err := chain.InsertChain([]*types.Block{block}); err != nil {
				t.Fatalf("failed to insert new mined block %d: %v", block.NumberU64(), err)
			}
		case <-time.After(3 * time.Second): // Worker needs 1s to include new changes.
			t.Fatalf("timeout")
		}
	}
}

func TestEmptyWorkEthash(t *testing.T) {
	testEmptyWork(t, ethashChainConfig, ethash.NewFaker())
}
func TestEmptyWorkClique(t *testing.T) {
	testEmptyWork(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testEmptyWork(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	defer engine.Close()

	w, _ := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var (
		taskIndex int
		taskCh    = make(chan struct{}, 2)
	)
	checkEqual := func(t *testing.T, task *task, index int) {
		// The first empty work without any txs included
		receiptLen, balance := 0, big.NewInt(0)
		if index == 1 {
			// The second full work with 1 tx included
			receiptLen, balance = 1, big.NewInt(1000)
		}
		if len(task.receipts) != receiptLen {
			t.Fatalf("receipt number mismatch: have %d, want %d", len(task.receipts), receiptLen)
		}
		if task.state.GetBalance(testUserAddress).Cmp(balance) != 0 {
			t.Fatalf("account balance mismatch: have %d, want %d", task.state.GetBalance(testUserAddress), balance)
		}
	}
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 1 {
			checkEqual(t, task, taskIndex)
			taskIndex += 1
			taskCh <- struct{}{}
		}
	}
	w.skipSealHook = func(task *task) bool { return true }
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	w.start() // Start mining!
	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(3 * time.Second).C:
			t.Error("new task timeout")
		}
	}
}

func TestStreamUncleBlock(t *testing.T) {
	if wemixminer.IsPoW() {
		// wemix: no uncle block handling
		return
	}
	ethash := ethash.NewFaker()
	defer ethash.Close()

	w, b := newTestWorker(t, ethashChainConfig, ethash, rawdb.NewMemoryDatabase(), 1)
	defer w.close()

	var taskCh = make(chan struct{})

	taskIndex := 0
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 2 {
			// The first task is an empty task, the second
			// one has 1 pending tx, the third one has 1 tx
			// and 1 uncle.
			if taskIndex == 2 {
				have := task.block.Header().UncleHash
				want := types.CalcUncleHash([]*types.Header{b.uncleBlock.Header()})
				if have != want {
					t.Errorf("uncle hash mismatch: have %s, want %s", have.Hex(), want.Hex())
				}
			}
			taskCh <- struct{}{}
			taskIndex += 1
		}
	}
	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	w.start()

	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(time.Second).C:
			t.Error("new task timeout")
		}
	}

	w.postSideBlock(core.ChainSideEvent{Block: b.uncleBlock})

	select {
	case <-taskCh:
	case <-time.NewTimer(time.Second).C:
		t.Error("new task timeout")
	}
}

func TestRegenerateMiningBlockEthash(t *testing.T) {
	testRegenerateMiningBlock(t, ethashChainConfig, ethash.NewFaker())
}

func TestRegenerateMiningBlockClique(t *testing.T) {
	testRegenerateMiningBlock(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testRegenerateMiningBlock(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	defer engine.Close()

	w, b := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var taskCh = make(chan struct{}, 3)

	taskIndex := 0
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 1 {
			// The first task is an empty task, the second
			// one has 1 pending tx, the third one has 2 txs
			if taskIndex == 2 {
				receiptLen, balance := 2, big.NewInt(2000)
				if len(task.receipts) != receiptLen {
					t.Errorf("receipt number mismatch: have %d, want %d", len(task.receipts), receiptLen)
				}
				if task.state.GetBalance(testUserAddress).Cmp(balance) != 0 {
					t.Errorf("account balance mismatch: have %d, want %d", task.state.GetBalance(testUserAddress), balance)
				}
			}
			taskCh <- struct{}{}
			taskIndex += 1
		}
	}
	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}

	w.start()
	// Ignore the first two works
	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(time.Second).C:
			t.Error("new task timeout")
		}
	}
	b.txPool.AddLocals(newTxs)
	time.Sleep(time.Second)

	select {
	case <-taskCh:
	case <-time.NewTimer(time.Second).C:
		t.Error("new task timeout")
	}
}

func TestAdjustIntervalEthash(t *testing.T) {
	testAdjustInterval(t, ethashChainConfig, ethash.NewFaker())
}

func TestAdjustIntervalClique(t *testing.T) {
	testAdjustInterval(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testAdjustInterval(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	defer engine.Close()

	w, _ := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	var (
		progress = make(chan struct{}, 10)
		result   = make([]float64, 0, 10)
		index    = 0
		start    uint32
	)
	w.resubmitHook = func(minInterval time.Duration, recommitInterval time.Duration) {
		// Short circuit if interval checking hasn't started.
		if atomic.LoadUint32(&start) == 0 {
			return
		}
		var wantMinInterval, wantRecommitInterval time.Duration

		switch index {
		case 0:
			wantMinInterval, wantRecommitInterval = 3*time.Second, 3*time.Second
		case 1:
			origin := float64(3 * time.Second.Nanoseconds())
			estimate := origin*(1-intervalAdjustRatio) + intervalAdjustRatio*(origin/0.8+intervalAdjustBias)
			wantMinInterval, wantRecommitInterval = 3*time.Second, time.Duration(estimate)*time.Nanosecond
		case 2:
			estimate := result[index-1]
			min := float64(3 * time.Second.Nanoseconds())
			estimate = estimate*(1-intervalAdjustRatio) + intervalAdjustRatio*(min-intervalAdjustBias)
			wantMinInterval, wantRecommitInterval = 3*time.Second, time.Duration(estimate)*time.Nanosecond
		case 3:
			wantMinInterval, wantRecommitInterval = time.Second, time.Second
		}

		// Check interval
		if minInterval != wantMinInterval {
			t.Errorf("resubmit min interval mismatch: have %v, want %v ", minInterval, wantMinInterval)
		}
		if recommitInterval != wantRecommitInterval {
			t.Errorf("resubmit interval mismatch: have %v, want %v", recommitInterval, wantRecommitInterval)
		}
		result = append(result, float64(recommitInterval.Nanoseconds()))
		index += 1
		progress <- struct{}{}
	}
	w.start()

	time.Sleep(time.Second) // Ensure two tasks have been summitted due to start opt
	atomic.StoreUint32(&start, 1)

	w.setRecommitInterval(3 * time.Second)
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.resubmitAdjustCh <- &intervalAdjust{inc: true, ratio: 0.8}
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.resubmitAdjustCh <- &intervalAdjust{inc: false}
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.setRecommitInterval(500 * time.Millisecond)
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}
}

func TestGetSealingWorkEthash(t *testing.T) {
	testGetSealingWork(t, ethashChainConfig, ethash.NewFaker(), false)
}

func TestGetSealingWorkClique(t *testing.T) {
	testGetSealingWork(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()), false)
}

func TestGetSealingWorkPostMerge(t *testing.T) {
	local := new(params.ChainConfig)
	*local = *ethashChainConfig
	local.TerminalTotalDifficulty = big.NewInt(0)
	testGetSealingWork(t, local, ethash.NewFaker(), true)
}

func testGetSealingWork(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, postMerge bool) {
	defer engine.Close()

	w, b := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	w.setExtra([]byte{0x01, 0x02})
	w.postSideBlock(core.ChainSideEvent{Block: b.uncleBlock})

	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	timestamp := uint64(time.Now().Unix())
	assertBlock := func(block *types.Block, number uint64, coinbase common.Address, random common.Hash) {
		if block.Time() != timestamp {
			// Sometime the timestamp will be mutated if the timestamp
			// is even smaller than parent block's. It's OK.
			t.Logf("Invalid timestamp, want %d, get %d", timestamp, block.Time())
		}
		if len(block.Uncles()) != 0 {
			t.Error("Unexpected uncle block")
		}
		_, isClique := engine.(*clique.Clique)
		if !isClique {
			if len(block.Extra()) != 0 {
				t.Error("Unexpected extra field")
			}
			if block.Coinbase() != coinbase {
				t.Errorf("Unexpected coinbase got %x want %x", block.Coinbase(), coinbase)
			}
		} else {
			if block.Coinbase() != (common.Address{}) {
				t.Error("Unexpected coinbase")
			}
		}
		if !isClique {
			if block.MixDigest() != random {
				t.Error("Unexpected mix digest")
			}
		}
		if block.Nonce() != 0 {
			t.Error("Unexpected block nonce")
		}
		if block.NumberU64() != number {
			t.Errorf("Mismatched block number, want %d got %d", number, block.NumberU64())
		}
	}
	var cases = []struct {
		parent       common.Hash
		coinbase     common.Address
		random       common.Hash
		expectNumber uint64
		expectErr    bool
	}{
		{
			b.chain.Genesis().Hash(),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			uint64(1),
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.Address{},
			common.HexToHash("0xcafebabe"),
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.Address{},
			common.Hash{},
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			common.HexToHash("0xdeadbeef"),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			0,
			true,
		},
	}

	// This API should work even when the automatic sealing is not enabled
	for _, c := range cases {
		resChan, errChan, _ := w.getSealingBlock(c.parent, timestamp, c.coinbase, c.random, false)
		block := <-resChan
		err := <-errChan
		if c.expectErr {
			if err == nil {
				t.Error("Expect error but get nil")
			}
		} else {
			if err != nil {
				t.Errorf("Unexpected error %v", err)
			}
			assertBlock(block, c.expectNumber, c.coinbase, c.random)
		}
	}

	// This API should work even when the automatic sealing is enabled
	w.start()
	for _, c := range cases {
		resChan, errChan, _ := w.getSealingBlock(c.parent, timestamp, c.coinbase, c.random, false)
		block := <-resChan
		err := <-errChan
		if c.expectErr {
			if err == nil {
				t.Error("Expect error but get nil")
			}
		} else {
			if err != nil {
				t.Errorf("Unexpected error %v", err)
			}
			assertBlock(block, c.expectNumber, c.coinbase, c.random)
		}
	}
}

func TestCommitTransactionsBlockSizeLimit(t *testing.T) {
	testCommitBlockSizeLimit(t, func(w *worker, env *environment, pending map[common.Address]types.Transactions) {
		txs := types.NewTransactionsByPriceAndNonce(env.signer, pending, env.header.BaseFee)
		// committedTxs may be nil: commitTransactions nil-checks before writing.
		if err := w.commitTransactions(env, txs, nil, nil, nil); err != nil {
			t.Fatalf("commitTransactions failed: %v", err)
		}
	})
}

func TestCommitTransactionsSimpleBlockSizeLimit(t *testing.T) {
	testCommitBlockSizeLimit(t, func(w *worker, env *environment, pending map[common.Address]types.Transactions) {
		// committedTxs must be non-nil: MarkCommitted writes to it unconditionally.
		txs := NewTxOrderer(pending, make(map[common.Hash]*types.Transaction))
		if err := w.commitTransactionsSimple(env, txs, nil, nil); err != nil {
			t.Fatalf("commitTransactionsSimple failed: %v", err)
		}
	})
}

// testCommitBlockSizeLimit feeds an oversized set of pending transactions into the
// given commit loop and asserts packing stops before the block exceeds the size limit.
func testCommitBlockSizeLimit(t *testing.T, commit func(w *worker, env *environment, pending map[common.Address]types.Transactions)) {
	w, b := newTestWorker(t, ethashChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var (
		limit  = uint64(params.MaxBlockSize - maxBlockSizeBufferZone)
		key, _ = crypto.GenerateKey()
		addr   = crypto.PubkeyToAddress(key.PublicKey)
	)

	// Gas limit set high enough that packing stops on block size, not gas.
	header := &types.Header{
		Number:     big.NewInt(1),
		Difficulty: big.NewInt(1),
		GasLimit:   105_000_000,
		BaseFee:    big.NewInt(params.InitialBaseFee),
		Fees:       new(big.Int),
		Time:       1000,
	}
	env, err := w.makeEnv(b.chain.CurrentBlock(), header, testBankAddress)
	if err != nil {
		t.Fatalf("failed to make env: %v", err)
	}
	env.state.SetBalance(addr, math.MaxBig256)

	// Emit txs until their total exceeds the limit so packing stops on size, not
	// tx count; nonces < 128 keep every tx's RLP size identical.
	payload200KB := make([]byte, 200*1024)
	pending := make(map[common.Address]types.Transactions)
	for size := uint64(header.Size()); size <= limit; {
		tx := types.MustSignNewTx(key, env.signer, &types.LegacyTx{
			Nonce:    uint64(len(pending[addr])),
			To:       &testUserAddress,
			Value:    big.NewInt(1),
			Gas:      5_000_000,
			GasPrice: big.NewInt(10 * params.InitialBaseFee),
			Data:     payload200KB,
		})
		pending[addr] = append(pending[addr], tx)
		size += uint64(tx.Size())
	}
	txSize := uint64(pending[addr][0].Size())

	commit(w, env, pending)

	// The block stays under the limit, and one more tx would exceed it: size (not
	// gas or tx exhaustion) stopped packing.
	if env.size >= limit {
		t.Fatalf("packed block size (%d) reached or exceeded the limit (%d)", env.size, limit)
	}
	if env.size+txSize < limit {
		t.Fatalf("packing stopped early, another tx would still fit (size=%d, txSize=%d, limit=%d)", env.size, txSize, limit)
	}
}

func TestTimeItTimestampLowerBound(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	engine := ethash.NewFaker()
	defer engine.Close()

	w, b := newTestWorker(t, ethashChainConfig, engine, db, 0)
	defer w.close()

	// case 1: normal clock — insert a block at current time, then verify timestamp follows nowInSeconds
	blocks, _ := core.GenerateChain(ethashChainConfig, b.chain.Genesis(), engine, db, 1, func(i int, gen *core.BlockGen) {
		// makeHeader sets header.Time = parent.Time() + 10 by default; subtract that base and an extra 5s
		// to set the block timestamp slightly in the past, ensuring timestamp > parent.Time().
		gen.OffsetTime(time.Now().Unix() - int64(b.chain.Genesis().Time()) - 10 - 5)
	})
	if _, err := b.chain.InsertChain(blocks); err != nil {
		t.Fatalf("failed to insert block: %v", err)
	}

	parent := w.chain.CurrentBlock()
	if timestamp, _ := w.timeIt(1000); timestamp <= parent.Time() {
		t.Errorf("normal clock: timestamp %d should be greater than parent.Time %d", timestamp, parent.Time())
	}

	// case 2: parent timestamp in the future (simulates clock drift) — timestamp must be floored to parent.Time
	futureBlocks, _ := core.GenerateChain(ethashChainConfig, blocks[0], engine, db, 1, func(i int, gen *core.BlockGen) {
		gen.OffsetTime(3600)
	})
	if _, err := b.chain.InsertChain(futureBlocks); err != nil {
		t.Fatalf("failed to insert future block: %v", err)
	}

	parent = w.chain.CurrentBlock()
	if timestamp, _ := w.timeIt(1000); timestamp != parent.Time() {
		t.Errorf("future parent: timestamp %d should be floored to parent.Time %d", timestamp, parent.Time())
	}
}

// TestTimeItNotOlderThanParentFromDalgona pins the contract between block
// production and verification from the Dalgona fork on. verifyHeader rejects an
// SPoA block whose timestamp is older than its parent's, so timeIt must never
// return one. An equal timestamp is valid and is what a producer that is behind
// schedule uses to catch up, so the test does not require a strictly newer one.
func TestTimeItNotOlderThanParentFromDalgona(t *testing.T) {
	config := new(params.ChainConfig)
	*config = *ethashChainConfig
	config.DalgonaBlock = big.NewInt(1) // every block after the genesis is a Dalgona block

	tests := []struct {
		name         string
		parentOffset int64 // parent.Time relative to the current time, in seconds
	}{
		{name: "parent in the past", parentOffset: -5},
		{name: "parent at the current time", parentOffset: 0},
		{name: "parent one second ahead", parentOffset: 1},
		{name: "parent far ahead (clock drift)", parentOffset: 3600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			engine := ethash.NewFaker()
			defer engine.Close()

			w, b := newTestWorker(t, config, engine, db, 0)
			defer w.close()

			// makeHeader sets header.Time = parent.Time() + 10 by default, so subtract that base.
			target := time.Now().Unix() + tc.parentOffset
			blocks, _ := core.GenerateChain(config, b.chain.Genesis(), engine, db, 1, func(i int, gen *core.BlockGen) {
				gen.OffsetTime(target - int64(b.chain.Genesis().Time()) - 10)
			})
			if _, err := b.chain.InsertChain(blocks); err != nil {
				t.Fatalf("failed to insert block: %v", err)
			}

			parent := w.chain.CurrentBlock()
			if next := new(big.Int).Add(parent.Number(), common.Big1); !config.IsDalgona(next) {
				t.Fatalf("block %v should be a Dalgona block", next)
			}
			if timestamp, _ := w.timeIt(1000); timestamp < parent.Time() {
				t.Errorf("timestamp %d is older than parent.Time %d", timestamp, parent.Time())
			}
		})
	}
}

func TestSkipMiningTokenAcquisitionWhenWorkerStopped(t *testing.T) {
	oldConsensus := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoA
	defer func() { params.ConsensusMethod = oldConsensus }()

	cfg := new(params.ChainConfig)
	*cfg = *params.TestChainConfig
	cfg.ProvisionalWBFTBlock = nil

	w, _ := newTestWorker(t, cfg, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var acquired int32
	oldAcquireFunc := wemixminer.AcquireMiningTokenFunc
	wemixminer.AcquireMiningTokenFunc = func(height *big.Int, parentHash common.Hash) (bool, error) {
		atomic.AddInt32(&acquired, 1)
		return true, nil
	}
	defer func() { wemixminer.AcquireMiningTokenFunc = oldAcquireFunc }()

	// Case 1: When worker is stopped (!w.isRunning()), commitWork should skip token acquisition
	w.stop()
	w.commitWork(nil, false, time.Now().Unix())

	if atomic.LoadInt32(&acquired) != 0 {
		t.Errorf("AcquireMiningTokenFunc should NOT be called when worker is stopped, got count: %d", acquired)
	}

	// Case 2: When worker is running (w.isRunning()), commitWork should attempt token acquisition
	w.start()
	w.commitWork(nil, false, time.Now().Unix())

	if atomic.LoadInt32(&acquired) != 1 {
		t.Errorf("AcquireMiningTokenFunc SHOULD be called when worker is running, got count: %d", acquired)
	}
}

// TestCommitWorkCoinbaseRace reproduces the coinbase data race in commitWork:
// setEtherbase writes w.coinbase under w.mu while commitWork read it without
// the lock, so a concurrent miner_setEtherbase could hand prepareWork a torn
// [20]byte.
// The race detector is the oracle (go test -race); without -race the test
// still checks every produced header carries one of the two written addresses.
func TestCommitWorkCoinbaseRace(t *testing.T) {
	const rounds = 200
	var (
		addrA = common.HexToAddress("0x1111111111111111111111111111111111111111")
		addrB = common.HexToAddress("0x2222222222222222222222222222222222222222")
	)
	engine := ethash.NewFaker()
	defer engine.Close()

	w, _ := newTestWorker(t, ethashChainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var torn int32
	w.newTaskHook = func(task *task) {
		if cb := task.block.Coinbase(); cb != addrA && cb != addrB && cb != testBankAddress {
			atomic.StoreInt32(&torn, 1)
		}
	}
	w.skipSealHook = func(task *task) bool { return true }
	w.start()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < rounds; i++ {
			if i%2 == 0 {
				w.setEtherbase(addrA)
			} else {
				w.setEtherbase(addrB)
			}
		}
	}()
	for i := 0; i < rounds; i++ {
		w.commitWork(nil, true, time.Now().Unix())
	}
	<-done

	if atomic.LoadInt32(&torn) != 0 {
		t.Fatal("block built with a coinbase that was never set (torn read)")
	}
}

// TestCommitWorkPrefetcherCleanup checks that commitWork stops the trie
// prefetcher of its work in non-PoW mode. That work is sealed synchronously and
// never kept in w.current, so without discard every block leaked its subfetcher
// goroutines.
func TestCommitWorkPrefetcherCleanup(t *testing.T) {
	installMiningTokenHooks(t, &miningTokenModel{}, tokenHookOptions{})

	cfg := new(params.ChainConfig)
	*cfg = *params.TestChainConfig
	cfg.ProvisionalWBFTBlock = nil

	engine := ethash.NewFaker()
	defer engine.Close()

	// StateDB only starts a trie prefetcher when snapshots are enabled.
	cacheConfig := &core.CacheConfig{SnapshotLimit: 256, TrieDirtyDisabled: true}
	backend := newTestWorkerBackendWithCache(t, cacheConfig, cfg, engine, rawdb.NewMemoryDatabase(), 0)
	defer backend.chain.Stop()
	defer backend.txPool.Stop()

	w := newWorker(testConfig, cfg, engine, backend, new(event.TypeMux), nil, false)
	defer w.close()
	w.setEtherbase(testBankAddress)
	w.start()

	const rounds = 3
	for i := 0; i < rounds; i++ {
		if err := backend.txPool.AddLocal(backend.newRandomTx(false)); err != nil {
			t.Fatalf("round %d: failed to add tx: %v", i, err)
		}
		w.commitWork(nil, false, time.Now().Unix())
	}
	if head := w.chain.CurrentBlock().NumberU64(); head != rounds {
		t.Fatalf("head mismatch: have %d, want %d", head, rounds)
	}

	// discard waits for each subfetcher to signal termination, but the goroutine
	// may still be unwinding, so poll briefly instead of sampling once.
	deadline := time.Now().Add(time.Second)
	for {
		count := countSubfetcherGoroutines()
		if count == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d subfetcher goroutine(s) leaked after %d blocks", count, rounds)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countSubfetcherGoroutines returns the number of live trie prefetcher
// subfetcher goroutines.
func countSubfetcherGoroutines() int {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return strings.Count(string(buf), "state.(*subfetcher).loop")
}

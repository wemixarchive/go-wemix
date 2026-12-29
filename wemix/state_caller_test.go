package wemix

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/backends"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	gov "github.com/ethereum/go-ethereum/wemix/bind"
	"github.com/ethereum/go-ethereum/wemix/metclient"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
)

// autoCommitBackend seals a block per transaction so that gas is always
// estimated against the block the transaction lands in.
type autoCommitBackend struct {
	*backends.SimulatedBackend
}

func (b *autoCommitBackend) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	if err := b.SimulatedBackend.SendTransaction(ctx, tx); err != nil {
		return err
	}
	b.Commit()
	return nil
}

// deployGovForTest deploys and initializes the governance contracts on an
// in-memory chain, returning the backend and the registry owner.
func deployGovForTest(t *testing.T) (*backends.SimulatedBackend, common.Address) {
	t.Helper()

	// deploy on a plain chain; PoA would require the wemix admin to seal blocks
	orig := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoW
	t.Cleanup(func() { params.ConsensusMethod = orig })

	key, _ := crypto.GenerateKey()
	owner := crypto.PubkeyToAddress(key.PublicKey)
	balance := new(big.Int).Mul(big.NewInt(1e9), big.NewInt(params.Ether))
	sim := backends.NewSimulatedBackend(core.GenesisAlloc{owner: {Balance: balance}}, 1_000_000_000)
	t.Cleanup(func() { sim.Close() })

	opts, err := bind.NewKeyedTransactorWithChainID(key, params.AllEthashProtocolChanges.ChainID)
	if err != nil {
		t.Fatal(err)
	}

	backend := &autoCommitBackend{sim}
	contracts, err := gov.DeployGovContracts(opts, backend, map[string]common.Address{
		gov.DOMAIN_StakingReward: common.HexToAddress("0x1001"),
		gov.DOMAIN_Ecosystem:     common.HexToAddress("0x1002"),
		gov.DOMAIN_Maintenance:   common.HexToAddress("0x1003"),
		gov.DOMAIN_FeeCollector:  common.HexToAddress("0x1004"),
	})
	if err != nil {
		t.Fatal(err)
	}
	env := gov.DefaultInitEnvStorage
	members := gov.InitMembers{{
		Staker:  owner,
		Voter:   owner,
		Reward:  owner,
		Name:    "node1",
		Enode:   hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey)[1:]),
		Ip:      "127.0.0.1",
		Port:    8589,
		Deposit: env.STAKING_MIN,
	}}
	if err := gov.ExecuteInitialize(contracts, opts, backend, env.STAKING_MIN, env, members); err != nil {
		t.Fatal(err)
	}
	return sim, owner
}

func TestBlockStateCallerMatchesEthCall(t *testing.T) {
	sim, owner := deployGovForTest(t)
	head := sim.Blockchain().CurrentBlock().Header()
	headState, err := sim.Blockchain().StateAt(head.Root)
	if err != nil {
		t.Fatal(err)
	}

	// the simulated backend serves eth_call on the head block only
	want, err := (&wemixAdmin{bootAccount: owner}).getRewardParamsFromCaller(context.Background(), sim, head.Number)
	if err != nil {
		t.Fatal(err)
	}
	got, err := (&wemixAdmin{bootAccount: owner}).getRewardParamsFromCaller(context.Background(), newBlockStateCaller(sim.Blockchain(), head, headState), head.Number)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reward params mismatch\n got: %+v\nwant: %+v", got, want)
	}
	if len(got.members) != 1 || got.members[0].Stake.Cmp(gov.DefaultInitEnvStorage.STAKING_MIN) != 0 {
		t.Fatalf("unexpected members: %+v", got.members)
	}
	if got.feeCollector == nil || *got.feeCollector != common.HexToAddress("0x1004") {
		t.Fatalf("unexpected fee collector: %v", got.feeCollector)
	}
}

func TestBlockStateCallerRejectsOtherBlock(t *testing.T) {
	sim, owner := deployGovForTest(t)
	head := sim.Blockchain().CurrentBlock().Header()
	headState, err := sim.Blockchain().StateAt(head.Root)
	if err != nil {
		t.Fatal(err)
	}
	caller := newBlockStateCaller(sim.Blockchain(), head, headState)

	for _, height := range []*big.Int{nil, new(big.Int).Add(head.Number, common.Big1)} {
		_, err := (&wemixAdmin{bootAccount: owner}).getRewardParamsFromCaller(context.Background(), caller, height)
		if err == nil {
			t.Fatalf("height %v: expected an error", height)
		}
		if errors.Is(err, ErrStateRead) {
			t.Fatalf("height %v: block mismatch err = %v, must not match ErrStateRead", height, err)
		}
	}
}

type gasLimitParentChain struct {
	*dalgonaChain
	parent *types.Header
}

func (c *gasLimitParentChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	if number == c.parent.Number.Uint64() && hash == c.parent.Hash() {
		return c.parent
	}
	return c.dalgonaChain.GetHeader(hash, number)
}

func TestBlockStateCallerGasLimit(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	head := bc.CurrentBlock().Header()

	t.Run("call exceeding parent gas limit returns ErrOutOfGas", func(t *testing.T) {
		tightParent := types.CopyHeader(head)
		tightParent.GasLimit = 100
		st, err := bc.StateAt(head.Root)
		if err != nil {
			t.Fatal(err)
		}
		tightCaller := newBlockStateCaller(bc, tightParent, st)
		opts := &bind.CallOpts{Context: context.Background(), BlockNumber: tightParent.Number}
		_, err = gov.GetRegistryByAddress(opts, tightCaller, crypto.CreateAddress(owner, 0))
		if !errors.Is(err, vm.ErrOutOfGas) {
			t.Fatalf("err = %v, want ErrOutOfGas", err)
		}
	})

	t.Run("zero gas limit fails immediately", func(t *testing.T) {
		zeroParent := types.CopyHeader(head)
		zeroParent.GasLimit = 0
		st, err := bc.StateAt(head.Root)
		if err != nil {
			t.Fatal(err)
		}
		zeroCaller := newBlockStateCaller(bc, zeroParent, st)
		to := crypto.CreateAddress(owner, 0)
		if _, err := zeroCaller.CallContract(context.Background(), ethereum.CallMsg{To: &to}, zeroParent.Number); !errors.Is(err, vm.ErrOutOfGas) {
			t.Fatalf("err = %v, want ErrOutOfGas", err)
		}
	})

	t.Run("gas limit is independent per call", func(t *testing.T) {
		st, err := bc.StateAt(head.Root)
		if err != nil {
			t.Fatal(err)
		}
		// Deploy a contract that executes INVALID (0xfe), which consumes all gas
		// passed to a single StaticCall.
		badAddr := common.HexToAddress("0xbad0")
		st.SetCode(badAddr, []byte{byte(vm.INVALID)})

		caller := newBlockStateCaller(bc, head, st)
		if _, err := caller.CallContract(context.Background(), ethereum.CallMsg{To: &badAddr}, head.Number); err == nil {
			t.Fatal("expected INVALID contract call to fail")
		}
		// Subsequent governance lookup on the same caller must still get the full
		// parent.GasLimit and succeed.
		if _, err := (&wemixAdmin{bootAccount: owner}).getRewardParamsFromCaller(context.Background(), caller, head.Number); err != nil {
			t.Fatalf("subsequent lookup failed after INVALID call: %v", err)
		}
	})

	t.Run("calculateRewards falls back to ErrNotInitialized on out of gas", func(t *testing.T) {
		prevAdmin := admin
		admin = &wemixAdmin{bootAccount: owner}
		t.Cleanup(func() { admin = prevAdmin })

		tightParent := types.CopyHeader(head)
		tightParent.GasLimit = 100
		chain := &gasLimitParentChain{dalgonaChain: newDalgonaChain(bc, true), parent: tightParent}
		header := &types.Header{
			ParentHash: tightParent.Hash(),
			Number:     new(big.Int).Add(tightParent.Number, common.Big1),
			Fees:       big.NewInt(100),
		}
		_, err := calculateRewards(chain, header, bc.StateCache(), nil)
		if !errors.Is(err, wemixminer.ErrNotInitialized) {
			t.Fatalf("err = %v, want ErrNotInitialized", err)
		}
		if errors.Is(err, ErrStateRead) {
			t.Fatalf("err = %v, must not match ErrStateRead", err)
		}
	})
}

type credit struct {
	addr common.Address
	amt  *big.Int
}

func TestCalculateRewardsMatchesEthCall(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	parent := bc.CurrentBlock().Header()

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })
	header := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Fees: big.NewInt(12345)}

	// expected: reward parameters through the legacy eth_call path (GetGovContractsByOwner)
	contracts, err := gov.GetGovContractsByOwner(&bind.CallOpts{Context: context.Background(), BlockNumber: parent.Number}, sim, owner)
	if err != nil {
		t.Fatal(err)
	}
	rp, err := readRewardParams(context.Background(), &gov.GovCallers{
		Registry:         &contracts.Registry.RegistryCaller,
		GovImp:           &contracts.GovImp.GovImpCaller,
		StakingImp:       &contracts.StakingImp.StakingImpCaller,
		BallotStorageImp: &contracts.BallotStorageImp.BallotStorageImpCaller,
		EnvStorageImp:    &contracts.EnvStorageImp.EnvStorageImpCaller,
	}, parent.Number)
	if err != nil {
		t.Fatal(err)
	}
	var wantCredits []credit
	want, err := calculateRewardsWithParams(bc.Config(), rp, header.Number, header.Fees, func(a common.Address, v *big.Int) {
		wantCredits = append(wantCredits, credit{a, v})
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotCredits []credit
	got, err := calculateRewards(newDalgonaChain(bc, true), header, bc.StateCache(), func(a common.Address, v *big.Int) {
		gotCredits = append(gotCredits, credit{a, v})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("rewards mismatch\n got: %s\nwant: %s", got, want)
	}
	if !reflect.DeepEqual(gotCredits, wantCredits) {
		t.Fatalf("credits mismatch\n got: %v\nwant: %v", gotCredits, wantCredits)
	}
}

func TestCalculateRewardsWithoutParent(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })

	t.Run("missing parent header", func(t *testing.T) {
		header := &types.Header{ParentHash: common.HexToHash("0xdead"), Number: big.NewInt(2), Fees: common.Big0}
		_, err := calculateRewards(newDalgonaChain(bc, true), header, bc.StateCache(), nil)
		if !errors.Is(err, consensus.ErrUnknownAncestor) {
			t.Fatalf("err = %v, want ErrUnknownAncestor", err)
		}
		if errors.Is(err, ErrStateRead) || errors.Is(err, wemixminer.ErrNotInitialized) {
			t.Fatalf("err = %v, must not match ErrStateRead or ErrNotInitialized", err)
		}
	})

	t.Run("missing parent state root", func(t *testing.T) {
		parent := bc.CurrentBlock().Header()
		header := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Fees: common.Big0}
		emptyDB := state.NewDatabase(rawdb.NewMemoryDatabase())
		_, err := calculateRewards(newDalgonaChain(bc, true), header, emptyDB, nil)
		if err == nil || errors.Is(err, wemixminer.ErrNotInitialized) {
			t.Fatalf("err = %v, want non-fallback trie open error", err)
		}
	})
}

func cloneDiskDB(t *testing.T, src ethdb.KeyValueStore) ethdb.Database {
	t.Helper()
	dst := rawdb.NewMemoryDatabase()
	it := src.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		if err := dst.Put(common.CopyBytes(it.Key()), common.CopyBytes(it.Value())); err != nil {
			t.Fatal(err)
		}
	}
	if err := it.Error(); err != nil {
		t.Fatal(err)
	}
	return dst
}

// deleteAccountTrieNode removes one non-root account trie node on the lookup
// path to addr so opening the state root succeeds while reading addr fails.
func deleteAccountTrieNode(t *testing.T, disk ethdb.Database, root common.Hash, addr common.Address) ([]byte, []byte) {
	t.Helper()
	tr, err := state.NewDatabase(disk).OpenTrie(root)
	if err != nil {
		t.Fatal(err)
	}
	proof := memorydb.New()
	if err := tr.Prove(crypto.Keccak256(addr.Bytes()), 0, proof); err != nil {
		t.Fatal(err)
	}
	it := proof.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		if common.BytesToHash(it.Key()) == root {
			continue
		}
		k := common.CopyBytes(it.Key())
		v := common.CopyBytes(it.Value())
		if err := disk.Delete(k); err != nil {
			t.Fatal(err)
		}
		return k, v
	}
	t.Fatal("no non-root account trie node found for address")
	return nil, nil
}

type faultCaller struct {
	inner     *blockStateCaller
	failMatch []byte
	calls     int
	stateErr  error
}

func (f *faultCaller) CodeAt(ctx context.Context, contract common.Address, blockNumber *big.Int) ([]byte, error) {
	f.calls++
	return f.inner.CodeAt(ctx, contract, blockNumber)
}

func (f *faultCaller) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	f.calls++
	if len(f.failMatch) > 0 && bytes.Contains(call.Data, f.failMatch) {
		f.stateErr = errors.New("injected state read error")
		return nil, fmt.Errorf("%w: %v", ErrStateRead, f.stateErr)
	}
	return f.inner.CallContract(ctx, call, blockNumber)
}

func TestCalculateRewardsStateReadErrorAndEarlyAbort(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	parent := bc.CurrentBlock().Header()
	if err := bc.StateCache().TrieDB().Commit(parent.Root, false, nil); err != nil {
		t.Fatal(err)
	}
	srcDisk, ok := bc.StateCache().TrieDB().DiskDB().(ethdb.Database)
	if !ok {
		t.Fatal("expected ethdb.Database behind StateCache")
	}

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })

	t.Run("account trie read failure returns ErrStateRead", func(t *testing.T) {
		brokenDisk := cloneDiskDB(t, srcDisk)
		registryAddr := crypto.CreateAddress(owner, 0)
		deleteAccountTrieNode(t, brokenDisk, parent.Root, registryAddr)

		header := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Fees: big.NewInt(100)}
		_, err := calculateRewards(newDalgonaChain(bc, true), header, state.NewDatabase(brokenDisk), nil)
		if !errors.Is(err, ErrStateRead) {
			t.Fatalf("err = %v, want ErrStateRead", err)
		}
		if errors.Is(err, wemixminer.ErrNotInitialized) {
			t.Fatalf("err = %v, must not match ErrNotInitialized", err)
		}
	})

	t.Run("feeCollector lookup aborts immediately on ErrStateRead", func(t *testing.T) {
		parentState, err := bc.StateAt(parent.Root)
		if err != nil {
			t.Fatal(err)
		}
		baseCaller := newBlockStateCaller(bc, parent, parentState)
		domainBytes := metclient.ToBytes32(gov.DOMAIN_FeeCollector)
		fc := &faultCaller{inner: baseCaller, failMatch: domainBytes[:]}

		_, err = admin.getRewardParamsFromCaller(context.Background(), fc, parent.Number)
		if !errors.Is(err, ErrStateRead) {
			t.Fatalf("err = %v, want ErrStateRead", err)
		}
		if !strings.Contains(err.Error(), gov.DOMAIN_FeeCollector) {
			t.Fatalf("err = %v, want domain %q in error message", err, gov.DOMAIN_FeeCollector)
		}
		if fc.stateErr == nil {
			t.Fatal("expected faultCaller to trigger on FeeCollector lookup")
		}
		callsAtAbort := fc.calls
		// Verify that subsequent calls (GetBlocksPer, GetMemberLength, member queries) were skipped:
		// a full run makes at least 4 more calls after FeeCollector.
		fullState, err := bc.StateAt(parent.Root)
		if err != nil {
			t.Fatal(err)
		}
		fullCounter := &faultCaller{inner: newBlockStateCaller(bc, parent, fullState), failMatch: []byte("never-match-32-byte-domain-token!!")}
		if _, err := admin.getRewardParamsFromCaller(context.Background(), fullCounter, parent.Number); err != nil {
			t.Fatal(err)
		}
		if fullCounter.calls <= callsAtAbort {
			t.Fatalf("full calls (%d) <= aborted calls (%d); expected trailing calls to be skipped", fullCounter.calls, callsAtAbort)
		}
	})
}

func TestCalculateRewardsWithoutGovernanceFallback(t *testing.T) {
	key, _ := crypto.GenerateKey()
	owner := crypto.PubkeyToAddress(key.PublicKey)
	coinbase := common.HexToAddress("0xbeef")
	funds := new(big.Int).Mul(big.NewInt(1e6), big.NewInt(params.Ether))

	cfg := *params.AllEthashProtocolChanges
	cfg.DalgonaBlock = big.NewInt(0)

	db := rawdb.NewMemoryDatabase()
	gspec := &core.Genesis{
		Config: &cfg,
		Alloc:  core.GenesisAlloc{owner: {Balance: funds}},
	}
	genesis := gspec.MustCommit(db)

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })

	prevConsensus := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoA
	t.Cleanup(func() { params.ConsensusMethod = prevConsensus })

	prevSign := wemixminer.SignBlockFunc
	wemixminer.SignBlockFunc = func(height *big.Int, parentHash, hash common.Hash) (common.Address, []byte, error) {
		return coinbase, nil, nil
	}
	t.Cleanup(func() { wemixminer.SignBlockFunc = prevSign })

	prevVerify := wemixminer.VerifyBlockSigFunc
	wemixminer.VerifyBlockSigFunc = func(height *big.Int, parentHash common.Hash, cb common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error) {
		return true, nil
	}
	t.Cleanup(func() { wemixminer.VerifyBlockSigFunc = prevVerify })

	prevBuildParams := wemixminer.GetBlockBuildParametersFunc
	wemixminer.GetBlockBuildParametersFunc = nil
	t.Cleanup(func() { wemixminer.GetBlockBuildParametersFunc = prevBuildParams })

	bc, err := core.NewBlockChain(db, nil, &cfg, ethash.NewFaker(), vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Stop()

	header := &types.Header{ParentHash: genesis.Hash(), Number: big.NewInt(1), Fees: big.NewInt(500)}
	if _, err := calculateRewards(bc, header, bc.StateCache(), nil); !errors.Is(err, wemixminer.ErrNotInitialized) {
		t.Fatalf("err = %v, want ErrNotInitialized", err)
	}

	signer := types.LatestSigner(&cfg)
	tip := big.NewInt(1_000_000_000)
	blocks, _ := core.GenerateChain(&cfg, genesis, ethash.NewFaker(), db, 1, func(_ int, gen *core.BlockGen) {
		gen.SetCoinbase(coinbase)
		feeCap := new(big.Int).Add(gen.BaseFee(), tip)
		tx := types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:   cfg.ChainID,
			Nonce:     0,
			GasTipCap: tip,
			GasFeeCap: feeCap,
			Gas:       params.TxGas,
			To:        &owner,
			Value:     common.Big0,
		})
		gen.AddTx(tx)
	})
	if _, err := bc.InsertChain(blocks); err != nil {
		t.Fatalf("InsertChain: %v", err)
	}
	statedb, err := bc.StateAt(bc.CurrentBlock().Root())
	if err != nil {
		t.Fatal(err)
	}
	wantFees := new(big.Int).Mul(tip, big.NewInt(int64(params.TxGas)))
	if got := statedb.GetBalance(coinbase); got.Cmp(wantFees) != 0 {
		t.Fatalf("coinbase balance = %v, want fees-only %v", got, wantFees)
	}
}

func TestInsertChainParentStateReadError(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	parent := bc.CurrentBlock()
	if err := bc.StateCache().TrieDB().Commit(parent.Root(), false, nil); err != nil {
		t.Fatal(err)
	}
	srcDisk, ok := bc.StateCache().TrieDB().DiskDB().(ethdb.Database)
	if !ok {
		t.Fatal("expected ethdb.Database behind StateCache")
	}

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })

	prevConsensus := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoA
	t.Cleanup(func() { params.ConsensusMethod = prevConsensus })

	prevSign := wemixminer.SignBlockFunc
	wemixminer.SignBlockFunc = func(height *big.Int, parentHash, hash common.Hash) (common.Address, []byte, error) {
		return owner, nil, nil
	}
	t.Cleanup(func() { wemixminer.SignBlockFunc = prevSign })

	prevVerify := wemixminer.VerifyBlockSigFunc
	wemixminer.VerifyBlockSigFunc = func(height *big.Int, parentHash common.Hash, cb common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error) {
		return true, nil
	}
	t.Cleanup(func() { wemixminer.VerifyBlockSigFunc = prevVerify })

	prevBuildParams := wemixminer.GetBlockBuildParametersFunc
	wemixminer.GetBlockBuildParametersFunc = nil
	t.Cleanup(func() { wemixminer.GetBlockBuildParametersFunc = prevBuildParams })

	cfg := *bc.Config()
	cfg.DalgonaBlock = new(big.Int).Add(parent.Number(), common.Big1)

	blocks, _ := core.GenerateChain(&cfg, parent, ethash.NewFaker(), cloneDiskDB(t, srcDisk), 1, nil)

	// Corrupt a trie node for the Registry account in the verifier's disk DB.
	verifyDisk := cloneDiskDB(t, srcDisk)
	registryAddr := crypto.CreateAddress(owner, 0)
	deletedKey, deletedVal := deleteAccountTrieNode(t, verifyDisk, parent.Root(), registryAddr)

	cacheCfg := &core.CacheConfig{TrieDirtyDisabled: true}
	brokenChain, err := core.NewBlockChain(verifyDisk, cacheCfg, &cfg, ethash.NewFaker(), vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = brokenChain.InsertChain(blocks)
	if !errors.Is(err, ErrStateRead) {
		brokenChain.Stop()
		t.Fatalf("InsertChain with corrupted parent state: err = %v, want ErrStateRead", err)
	}
	if got := brokenChain.CurrentBlock().Hash(); got != parent.Hash() {
		brokenChain.Stop()
		t.Fatalf("head moved on failed import: got %v, want %v", got, parent.Hash())
	}
	brokenChain.Stop()

	// Restore the missing trie node and confirm the exact same block imports cleanly.
	if err := verifyDisk.Put(deletedKey, deletedVal); err != nil {
		t.Fatal(err)
	}
	healthyChain, err := core.NewBlockChain(verifyDisk, cacheCfg, &cfg, ethash.NewFaker(), vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer healthyChain.Stop()

	if _, err := healthyChain.InsertChain(blocks); err != nil {
		t.Fatalf("InsertChain after restoring state: %v", err)
	}
	if got, want := healthyChain.CurrentBlock().Root(), blocks[0].Root(); got != want {
		t.Fatalf("imported state root = %v, want %v", got, want)
	}
}

// dalgonaChain overrides the chain config so that the Dalgona fork is
// active from block 0 (active) or not scheduled (!active).
type dalgonaChain struct {
	*core.BlockChain
	cfg *params.ChainConfig
}

func (c *dalgonaChain) Config() *params.ChainConfig { return c.cfg }

func newDalgonaChain(bc *core.BlockChain, active bool) *dalgonaChain {
	cfg := *bc.Config()
	cfg.DalgonaBlock = nil
	if active {
		cfg.DalgonaBlock = big.NewInt(0)
	}
	return &dalgonaChain{bc, &cfg}
}

// calculateRewards must query the RPC client (eth_call) before Dalgona and
// must not touch it from Dalgona on.
func TestCalculateRewardsDalgonaGate(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	parent := bc.CurrentBlock().Header()
	header := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Fees: common.Big0}

	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"unavailable"}}`)
	}))
	defer srv.Close()
	cli, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner, cli: cli}
	t.Cleanup(func() { admin = prevAdmin })

	if _, err := calculateRewards(newDalgonaChain(bc, true), header, bc.StateCache(), nil); err != nil {
		t.Fatalf("post-fork: %v", err)
	}
	if n := atomic.LoadInt32(&requests); n != 0 {
		t.Fatalf("post-fork: %d RPC requests, want 0", n)
	}
	if _, err := calculateRewards(newDalgonaChain(bc, false), header, bc.StateCache(), nil); err != wemixminer.ErrNotInitialized {
		t.Fatalf("pre-fork: err = %v, want ErrNotInitialized", err)
	}
	if atomic.LoadInt32(&requests) == 0 {
		t.Fatal("pre-fork: expected RPC requests")
	}
}

// GenerateChain with multiple blocks must resolve each block's parent header
// through fakeChainReader without falling back to rawdb.
func TestGenerateChainRewardsWithDalgona(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	parent := bc.CurrentBlock()
	db, ok := bc.StateCache().TrieDB().DiskDB().(ethdb.Database)
	if !ok {
		t.Fatal("expected ethdb.Database behind StateCache")
	}
	if err := bc.StateCache().TrieDB().Commit(parent.Root(), false, nil); err != nil {
		t.Fatal(err)
	}

	prevAdmin := admin
	admin = &wemixAdmin{bootAccount: owner}
	t.Cleanup(func() { admin = prevAdmin })

	prevConsensus := params.ConsensusMethod
	params.ConsensusMethod = params.ConsensusPoA
	t.Cleanup(func() { params.ConsensusMethod = prevConsensus })

	prevSign := wemixminer.SignBlockFunc
	wemixminer.SignBlockFunc = func(height *big.Int, parentHash, hash common.Hash) (common.Address, []byte, error) {
		return owner, nil, nil
	}
	t.Cleanup(func() { wemixminer.SignBlockFunc = prevSign })

	prevBuildParams := wemixminer.GetBlockBuildParametersFunc
	wemixminer.GetBlockBuildParametersFunc = nil
	t.Cleanup(func() { wemixminer.GetBlockBuildParametersFunc = prevBuildParams })

	cfg := *bc.Config()
	cfg.DalgonaBlock = big.NewInt(0)

	blocks, _ := core.GenerateChain(&cfg, parent, ethash.NewFaker(), db, 2, nil)
	if len(blocks) != 2 {
		t.Fatalf("generated %d blocks, want 2", len(blocks))
	}
	for i, blk := range blocks {
		if blk == nil {
			t.Fatalf("block %d is nil", i)
		}
		if len(blk.Header().Rewards) == 0 {
			t.Fatalf("block %d (num=%v): empty Rewards", i, blk.Number())
		}
	}
}

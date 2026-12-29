// governance_state_test.go

// Tests that a block's verdict from the Dalgona fork on is a function of the
// block and its own ancestors. The governance contracts are stubs whose answers
// live in contract storage, so each branch carries its own answers in its state
// and the code under test reads them the way it reads the real contracts.
package wemix

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	gov "github.com/ethereum/go-ethereum/wemix/bind"
	"github.com/ethereum/go-ethereum/wemix/metclient"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
	wemixrewards "github.com/ethereum/go-ethereum/wemix/rewards"
)

const (
	stubGasLimit   = 30_000_000
	stubBaseFee    = 1_000_000_000_000
	stubMaxBaseFee = 50_000_000_000_000
	stubGasTarget  = 30
	stubPort       = 8589
)

var (
	stubOwner    = common.HexToAddress("0xb007")
	stubRegistry = crypto.CreateAddress(stubOwner, 0)
	stubGov      = common.HexToAddress("0x1001")
	stubEnv      = common.HexToAddress("0x1002")
	stubMagic    = new(big.Int).SetBytes([]byte("Wemix Registry"))

	// stubCode answers a call from storage. With h = keccak256(calldata), slot h
	// holds the length of the answer plus one and slots h+1, h+2, ... its words. A
	// call without an answer reverts. Calldata of (slot, value) pairs writes them.
	stubCode = common.FromHex("" +
		"36603f1615604457" + // a calldata length divisible by 64 is a write
		"366000600037" + // copy the calldata to memory
		"36600020" + // h = keccak256(calldata)
		"80548015603e5760019003" + // n = sload(h); revert if n == 0; n--
		"60005b81811015603957602081048301600101548152602001601f56" + // for i = 0; i < n; i += 32: mstore(i, sload(h+1+i/32))
		"5b506000f3" + // return n bytes
		"5b60006000fd" + // revert
		"5b60005b36811015605d5780602001358135556040016047565b00") // for each 64 bytes of calldata: sstore(slot, value)
)

type stubMember struct {
	name     string
	key      *ecdsa.PrivateKey
	coinbase common.Address
	enode    []byte
}

// stubGovernance is the content of the governance contracts after a block.
type stubGovernance struct {
	modifiedBlock int64
	members       []*stubMember
	changeRate    int64
	noMemberCount bool // the member count call reverts
}

func newStubMembers(t testing.TB, names ...string) []*stubMember {
	t.Helper()
	var members []*stubMember
	for _, name := range names {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, &stubMember{
			name:     name,
			key:      key,
			coinbase: crypto.PubkeyToAddress(key.PublicKey),
			enode:    crypto.FromECDSAPub(&key.PublicKey)[1:],
		})
	}
	return members
}

// stubStorage is the storage of the stub contracts.
type stubStorage map[common.Address]map[common.Hash]common.Hash

// answer makes contract return outputs for method(args...).
func (s stubStorage) answer(t testing.TB, contract common.Address, meta *bind.MetaData, method string, args, outputs []interface{}) {
	t.Helper()
	parsed, err := meta.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	calldata, err := parsed.Pack(method, args...)
	if err != nil {
		t.Fatalf("pack %s: %v", method, err)
	}
	output, err := parsed.Methods[method].Outputs.Pack(outputs...)
	if err != nil {
		t.Fatalf("pack %s outputs: %v", method, err)
	}
	if s[contract] == nil {
		s[contract] = map[common.Hash]common.Hash{}
	}
	slot := new(big.Int).SetBytes(crypto.Keccak256(calldata))
	s[contract][common.BigToHash(slot)] = common.BigToHash(big.NewInt(int64(len(output) + 1)))
	for i := 0; i < len(output); i += 32 {
		slot.Add(slot, common.Big1)
		s[contract][common.BigToHash(slot)] = common.BytesToHash(output[i : i+32])
	}
}

// storage returns the contracts' storage with the content of g.
func (g *stubGovernance) storage(t testing.TB) stubStorage {
	t.Helper()
	type list = []interface{}
	s := stubStorage{}
	s.answer(t, stubRegistry, gov.RegistryMetaData, "magic", nil, list{stubMagic})
	for domain, addr := range map[string]common.Address{
		gov.DOMAIN_Gov:           stubGov,
		gov.DOMAIN_Staking:       common.HexToAddress("0x1003"),
		gov.DOMAIN_BallotStorage: common.HexToAddress("0x1004"),
		gov.DOMAIN_EnvStorage:    stubEnv,
	} {
		s.answer(t, stubRegistry, gov.RegistryMetaData, "getContractAddress", list{metclient.ToBytes32(domain)}, list{addr})
	}
	count := big.NewInt(int64(len(g.members)))
	if !g.noMemberCount {
		s.answer(t, stubGov, gov.GovImpMetaData, "getMemberLength", nil, list{count})
	}
	s.answer(t, stubGov, gov.GovImpMetaData, "getNodeLength", nil, list{count})
	s.answer(t, stubGov, gov.GovImpMetaData, "modifiedBlock", nil, list{big.NewInt(g.modifiedBlock)})
	for i, m := range g.members {
		ix := big.NewInt(int64(i + 1))
		s.answer(t, stubGov, gov.GovImpMetaData, "getReward", list{ix}, list{m.coinbase})
		s.answer(t, stubGov, gov.GovImpMetaData, "getNode", list{ix}, list{[]byte(m.name), m.enode, []byte("127.0.0.1"), big.NewInt(stubPort)})
	}
	s.answer(t, stubEnv, gov.EnvStorageImpMetaData, "getBlockCreationTime", nil, list{big.NewInt(1000)})
	s.answer(t, stubEnv, gov.EnvStorageImpMetaData, "getGasLimitAndBaseFee", nil, list{big.NewInt(stubGasLimit), big.NewInt(g.changeRate), big.NewInt(stubGasTarget)})
	s.answer(t, stubEnv, gov.EnvStorageImpMetaData, "getMaxBaseFee", nil, list{big.NewInt(stubMaxBaseFee)})
	return s
}

// branchChain is a governanceChain holding blocks of several branches. Which
// branch is canonical is not even expressible: lookups by number fail the test.
type branchChain struct {
	t       testing.TB
	config  *params.ChainConfig
	db      state.Database
	headers map[common.Hash]*types.Header
	members map[string]*stubMember
}

func (c *branchChain) Config() *params.ChainConfig { return c.config }
func (c *branchChain) CurrentHeader() *types.Header {
	c.t.Error("read the canonical head")
	return nil
}
func (c *branchChain) GetHeaderByNumber(uint64) *types.Header {
	c.t.Error("read a block by number")
	return nil
}
func (c *branchChain) GetHeaderByHash(hash common.Hash) *types.Header { return c.headers[hash] }
func (c *branchChain) GetTd(common.Hash, uint64) *big.Int             { return nil }
func (c *branchChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	if h := c.headers[hash]; h != nil && h.Number.Uint64() == number {
		return h
	}
	return nil
}
func (c *branchChain) StateAt(root common.Hash) (*state.StateDB, error) {
	return state.New(root, c.db, nil)
}

var _ governanceChain = (*branchChain)(nil)

// newBranchChain returns a chain with Dalgona active from block 0 and makes it
// the chain of the package admin.
func newBranchChain(t testing.TB, members []*stubMember) *branchChain {
	t.Helper()
	config := *params.TestChainConfig
	config.LondonBlock = common.Big0
	config.DalgonaBlock = common.Big0
	c := &branchChain{
		t:       t,
		config:  &config,
		db:      state.NewDatabase(rawdb.NewMemoryDatabase()),
		headers: map[common.Hash]*types.Header{},
		members: map[string]*stubMember{},
	}
	for _, m := range members {
		c.members[m.name] = m
	}
	setGovernanceHooks(t)
	admin = &wemixAdmin{lock: &sync.Mutex{}, bootAccount: stubOwner, governance: newGovernanceReader(c, stubOwner)}
	return c
}

// setGovernanceHooks selects SPoA with the hooks of this package and empty caches,
// and restores the previous admin and hooks when the test ends.
func setGovernanceHooks(t testing.TB) {
	coinbaseEnodeCache = &sync.Map{}
	height2enode.Clear()
	blockBuildParamsLock.Lock()
	blockBuildParams = nil
	blockBuildParamsLock.Unlock()

	prevAdmin, prevMethod := admin, params.ConsensusMethod
	prevVerify, prevSign := wemixminer.VerifyBlockSigFunc, wemixminer.SignBlockFunc
	prevParams, prevRewards := wemixminer.GetBlockBuildParametersFunc, wemixrewards.CalculateRewardsFunc
	params.ConsensusMethod = params.ConsensusPoA
	wemixminer.VerifyBlockSigFunc = verifyBlockSig
	wemixminer.GetBlockBuildParametersFunc = getBlockBuildParameters
	wemixrewards.CalculateRewardsFunc = calculateRewards
	t.Cleanup(func() {
		admin, params.ConsensusMethod = prevAdmin, prevMethod
		wemixminer.VerifyBlockSigFunc, wemixminer.SignBlockFunc = prevVerify, prevSign
		wemixminer.GetBlockBuildParametersFunc, wemixrewards.CalculateRewardsFunc = prevParams, prevRewards
	})
}

// add appends a block mined by miner to parent. g is the governance after it; nil
// leaves the state without governance contracts.
func (c *branchChain) add(parent *types.Header, number int64, miner string, g *stubGovernance) *types.Header {
	c.t.Helper()
	st, err := state.New(common.Hash{}, c.db, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	if g != nil {
		for addr, slots := range g.storage(c.t) {
			st.SetCode(addr, stubCode)
			for slot, value := range slots {
				st.SetState(addr, slot, value)
			}
		}
	}
	root, err := st.Commit(true)
	if err != nil {
		c.t.Fatal(err)
	}
	h := c.child(parent, number, miner)
	h.Root = root
	c.headers[h.Hash()] = h
	return h
}

func (c *branchChain) child(parent *types.Header, number int64, miner string) *types.Header {
	m := c.members[miner]
	h := &types.Header{
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    m.coinbase,
		TxHash:      types.EmptyRootHash,
		ReceiptHash: types.EmptyRootHash,
		Difficulty:  common.Big1,
		Number:      big.NewInt(number),
		GasLimit:    stubGasLimit,
		BaseFee:     big.NewInt(stubBaseFee),
		MinerNodeId: m.enode,
	}
	if parent != nil {
		h.ParentHash = parent.Hash()
	}
	return h
}

// verdict checks a block by miner on top of parent as consensus does.
func (c *branchChain) verdict(parent *types.Header, miner string) (bool, error) {
	c.t.Helper()
	m := c.members[miner]
	root := crypto.Keccak256Hash([]byte(miner), parent.Hash().Bytes())
	sig, err := crypto.Sign(root.Bytes(), m.key)
	if err != nil {
		c.t.Fatal(err)
	}
	return verifyBlockSig(new(big.Int).Add(parent.Number, common.Big1), parent.Hash(), m.coinbase, m.enode, root, sig, true)
}

func (c *branchChain) expect(parent *types.Header, miner string, want bool, why string) {
	c.t.Helper()
	got, err := c.verdict(parent, miner)
	if err != nil {
		c.t.Errorf("block by %s on %d: %v, want verdict %v (%s)", miner, parent.Number, err, want, why)
	} else if got != want {
		c.t.Errorf("block by %s on %d: verdict %v, want %v (%s)", miner, parent.Number, got, want, why)
	}
}

// eligible asks whether member may mine the next block on top of parent.
func (c *branchChain) eligible(parent *types.Header, member string) bool {
	c.t.Helper()
	admin.self = &wemixNode{Name: member, Enode: hex.EncodeToString(c.members[member].enode)}
	defer func() { admin.self = nil }()
	ok, err := admin.isEligibleMiner(new(big.Int).Add(parent.Number, common.Big1), parent.Hash())
	if err != nil {
		c.t.Fatal(err)
	}
	return ok
}

// Four members, so a miner has to skip two blocks. X and Y share the parent
// mined by D. A mines X and B mines Y.
func TestMinerLimitFollowsBranch(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "D")
	c := newBranchChain(t, members)
	g := &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55}
	base := c.add(c.add(nil, 99, "C", g), 100, "D", g)
	x := c.add(base, 101, "A", g)
	y := c.add(base, 101, "B", g)

	// The order matters: each check runs after the other branch has been read.
	for i := 0; i < 2; i++ {
		c.expect(x, "A", false, "A mined X")
		c.expect(y, "A", true, "A did not mine on Y")
		c.expect(x, "B", true, "B did not mine on X")
		c.expect(y, "B", false, "B mined Y")
		c.expect(x, "D", false, "D mined the common parent")
		c.expect(x, "C", true, "C is outside the window")
	}
	if c.eligible(x, "A") || !c.eligible(y, "A") {
		t.Error("the producer's eligibility differs from the verdict on its block")
	}
}

// A governance change resets the window: only blocks after modifiedBlock count.
func TestMinerLimitStopsAtModifiedBlock(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "D")
	c := newBranchChain(t, members)
	before := &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55}
	after := &stubGovernance{modifiedBlock: 101, members: members, changeRate: 55}
	base := c.add(nil, 100, "D", before)
	x := c.add(base, 101, "A", after)
	c.expect(x, "A", true, "the window starts after block 101")
	x2 := c.add(x, 102, "B", after)
	c.expect(x2, "B", false, "B mined block 102")
	c.expect(x2, "A", true, "block 101 is outside the window")
}

// D leaves on Y. On X the governance is changed in the block at the same height,
// so both revisions carry the same modifiedBlock but different members.
func TestMembersFollowBranch(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "D")
	c := newBranchChain(t, members)
	g := &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55}
	base := c.add(nil, 100, "C", g)
	x := c.add(base, 101, "A", &stubGovernance{modifiedBlock: 101, members: members, changeRate: 40})
	y := c.add(base, 101, "B", &stubGovernance{modifiedBlock: 101, members: members[:3], changeRate: 40})

	for i := 0; i < 2; i++ {
		c.expect(x, "D", true, "D is a member on X")
		c.expect(y, "D", false, "D is no member on Y")
		c.expect(y, "C", true, "C is a member on Y")
	}
	for _, tc := range []struct {
		parent *types.Header
		want   int
	}{{x, 4}, {y, 3}} {
		nodes, err := getNodesAt(tc.parent.Number, tc.parent.Hash())
		if err != nil || len(nodes) != tc.want {
			t.Errorf("getNodesAt = %d nodes, %v, want %d", len(nodes), err, tc.want)
		}
	}
}

func stubNextBaseFee(rate int64) *big.Int {
	fee := big.NewInt(stubBaseFee)
	return fee.Sub(fee, big.NewInt(stubBaseFee/100*rate))
}

// Y changes the base fee parameters. The parents are empty blocks, so the base
// fee drops by the full change rate.
func TestBaseFeeFollowsBranch(t *testing.T) {
	members := newStubMembers(t, "A", "B")
	c := newBranchChain(t, members)
	g := &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55}
	base := c.add(nil, 100, "A", g)
	x := c.add(base, 101, "A", g)
	y := c.add(base, 101, "B", &stubGovernance{modifiedBlock: 10, members: members, changeRate: 10})

	for i := 0; i < 2; i++ {
		for _, tc := range []struct {
			parent *types.Header
			rate   int64
		}{{x, 55}, {y, 10}} {
			want := stubNextBaseFee(tc.rate)
			if got := misc.CalcBaseFee(c.config, tc.parent); got.Cmp(want) != 0 {
				t.Errorf("rate %d: base fee %v, want %v", tc.rate, got, want)
			}
			h := c.child(tc.parent, 102, "A")
			h.BaseFee = want
			if err := misc.VerifyEip1559Header(c.config, tc.parent, h); err != nil {
				t.Errorf("rate %d: %v", tc.rate, err)
			}
			h.BaseFee = stubNextBaseFee(65 - tc.rate) // the other branch's fee
			if err := misc.VerifyEip1559Header(c.config, tc.parent, h); err == nil {
				t.Errorf("rate %d: accepted the base fee of the other branch", tc.rate)
			}
		}
	}
}

// A missing block or state leaves the checks undecided. It must not be reported
// as "governance is not set up", which lets any block pass, and it must not be
// remembered once the state is there.
func TestMissingParentStateIsUndecided(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "D", "E")
	c := newBranchChain(t, members)
	g := &stubGovernance{modifiedBlock: 10, members: members[:4], changeRate: 55}
	base := c.add(nil, 100, "B", g)
	x := c.add(base, 101, "A", g)

	check := func(t *testing.T) {
		t.Helper()
		if ok, err := c.verdict(x, "E"); ok || !errors.Is(err, wemixminer.ErrStateUnavailable) {
			t.Errorf("verifyBlockSig = %v, %v, want ErrStateUnavailable", ok, err)
		}
		h := c.child(x, 102, "A")
		if err := misc.VerifyEip1559Header(c.config, x, h); !errors.Is(err, wemixminer.ErrStateUnavailable) {
			t.Errorf("VerifyEip1559Header = %v, want ErrStateUnavailable", err)
		}
		h.BaseFee = nil
		if err := misc.VerifyEip1559Header(c.config, x, h); err == nil || errors.Is(err, wemixminer.ErrStateUnavailable) {
			t.Errorf("VerifyEip1559Header without a base fee = %v, want a malformed header", err)
		}
		if got := misc.CalcBaseFee(c.config, x); got.Cmp(x.BaseFee) != 0 {
			t.Errorf("CalcBaseFee = %v, want the parent's %v", got, x.BaseFee)
		}
	}
	full := c.db
	c.db = state.NewDatabase(rawdb.NewMemoryDatabase())
	t.Run("no state", check)
	c.db = full

	delete(c.headers, x.Hash())
	t.Run("no block", check)
	c.headers[x.Hash()] = x

	c.expect(x, "E", false, "E is no member")
	c.expect(x, "C", true, "C is a member")

	t.Run("no ancestor", func(t *testing.T) {
		delete(c.headers, base.Hash())
		// A mined x, which is enough to reject A. C needs the block before it.
		c.expect(x, "A", false, "A mined X")
		if ok, err := c.verdict(x, "C"); ok || !errors.Is(err, wemixminer.ErrStateUnavailable) {
			t.Errorf("verifyBlockSig = %v, %v, want ErrStateUnavailable", ok, err)
		}
	})
}

func TestVerdictWithoutUsableGovernance(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "E")
	c := newBranchChain(t, members)
	c.expect(c.add(nil, 100, "A", nil), "E", true, "the contracts are not deployed")
	c.expect(c.add(nil, 101, "A", &stubGovernance{}), "E", true, "there is no member yet")
	c.expect(c.add(nil, 102, "A", &stubGovernance{modifiedBlock: 10, members: members[:3], noMemberCount: true}), "A", false, "the member count is unknown")
	c.expect(c.add(nil, 103, "A", &stubGovernance{members: members[:3]}), "A", false, "the member list has no revision")
}

// The lookup depends on the state after the parent, not on the gas limit in the
// parent's header.
func TestVerdictIgnoresParentGasLimit(t *testing.T) {
	members := newStubMembers(t, "A", "B", "C", "E")
	c := newBranchChain(t, members)
	parent := c.add(nil, 100, "A", &stubGovernance{modifiedBlock: 10, members: members[:3], changeRate: 55})
	delete(c.headers, parent.Hash())
	parent.GasLimit = 0
	c.headers[parent.Hash()] = parent
	c.expect(parent, "E", false, "E is no member")
	c.expect(parent, "B", true, "B is a member")
}

// The returned parameters are copies, so a caller cannot change what others read.
func TestBlockBuildParametersAreCopies(t *testing.T) {
	members := newStubMembers(t, "A")
	c := newBranchChain(t, members)
	parent := c.add(nil, 100, "A", &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55})
	for i := 0; i < 2; i++ {
		_, maxBaseFee, gasLimit, _, _, err := getBlockBuildParameters(parent.Number, parent.Hash())
		if err != nil {
			t.Fatal(err)
		}
		if maxBaseFee.Int64() != stubMaxBaseFee || gasLimit.Int64() != stubGasLimit {
			t.Fatalf("read %d: maxBaseFee %v, gasLimit %v", i, maxBaseFee, gasLimit)
		}
		maxBaseFee.SetInt64(1)
		gasLimit.SetInt64(1)
	}
}

// The reader returns for the real contracts what the bindings return over
// eth_call, which is how the values are read before the fork.
func TestGovernanceStateMatchesEthCall(t *testing.T) {
	sim, owner := deployGovForTest(t)
	bc := sim.Blockchain()
	head := bc.CurrentBlock().Header()

	want := readGovernanceState(sim, head.Number, owner)
	got, err := newGovernanceReader(bc, owner).stateAfter(head.Number, head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("governance state mismatch\n got: %+v\nwant: %+v", got, want)
	}
	if !got.established || got.membersErr != nil || len(got.members.nodes) != 1 || got.buildParams == nil {
		t.Fatalf("incomplete governance state: %+v", got)
	}
	if got.buildParams.gasLimit.Cmp(gov.DefaultInitEnvStorage.BLOCK_GASLIMIT) != 0 {
		t.Fatalf("gas limit = %v, want %v", got.buildParams.gasLimit, gov.DefaultInitEnvStorage.BLOCK_GASLIMIT)
	}
	if !bytes.Equal(got.members.coinbase2enode[string(owner[:])], []byte(got.members.nodes[0].Enode)) {
		t.Fatal("the owner is not the member")
	}
}

// The fork is decided by the block being built or checked, and only a node that
// holds the chain can read its state.
func TestReadsParentState(t *testing.T) {
	members := newStubMembers(t, "A")
	c := newBranchChain(t, members)
	c.config.DalgonaBlock = big.NewInt(100)
	for height, want := range map[int64]bool{99: false, 100: true, 101: true} {
		if got := admin.readsParentState(big.NewInt(height)); got != want {
			t.Errorf("block %d: %v, want %v", height, got, want)
		}
	}
	c.config.DalgonaBlock = nil
	if admin.readsParentState(big.NewInt(1 << 40)) {
		t.Error("the fork is not scheduled")
	}
	if (&wemixAdmin{}).readsParentState(big.NewInt(100)) {
		t.Error("a light client has no state to read")
	}
}

func BenchmarkGovernanceState(b *testing.B) {
	names := make([]string, 40)
	for i := range names {
		names[i] = "node" + hex.EncodeToString([]byte{byte(i)})
	}
	members := newStubMembers(b, names...)
	c := newBranchChain(b, members)
	parent := c.add(nil, 100, names[0], &stubGovernance{modifiedBlock: 10, members: members, changeRate: 55})
	b.Run("read", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := newGovernanceReader(c, stubOwner).stateAfter(parent.Number, parent.Hash()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := admin.governance.stateAfter(parent.Number, parent.Hash()); err != nil {
				b.Fatal(err)
			}
		}
	})
}

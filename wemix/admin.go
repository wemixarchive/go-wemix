/* admin.go */

package wemix

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/cmd/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	wemixapi "github.com/ethereum/go-ethereum/wemix/api"
	gov "github.com/ethereum/go-ethereum/wemix/bind"
	"github.com/ethereum/go-ethereum/wemix/metclient"
	wemixminer "github.com/ethereum/go-ethereum/wemix/miner"
	wemixrewards "github.com/ethereum/go-ethereum/wemix/rewards"
	"github.com/pkg/errors"
)

type wemixNode struct {
	Name  string         `json:"name"`
	Enode string         `json:"enode"`
	Id    string         `json:"id"`
	Ip    string         `json:"ip"`
	Port  int            `json:"port"`
	Addr  common.Address `json:"addr"`

	Status string `json:"status"`
	Miner  bool   `json:"miner"`
}

type wemixMember struct {
	Staker common.Address `json:"address"`
	Reward common.Address `json:"reward"`
	Stake  *big.Int       `json:"stake"`
}

type wemixAdmin struct {
	stack *node.Node

	bootNodeId  string // allowed to generate block without admin contract
	bootAccount common.Address
	governance  *governanceReader // nil if there is no local chain, i.e. in light mode
	nodeInfo    *p2p.NodeInfo
	contracts   *gov.GovContracts
	Updates     chan bool
	rpcCli      *rpc.Client
	cli         *ethclient.Client

	etcd        *embed.Etcd
	etcdCli     *clientv3.Client
	etcdDir     string
	etcdPort    int
	etcdTimeout time.Duration

	lastBlock     int64
	modifiedBlock int64

	blockInterval        int64
	blocksPer            int64
	blockReward          *big.Int
	maxPriorityFeePerGas *big.Int
	maxBaseFee           *big.Int
	gasLimit             *big.Int
	baseFeeMaxChangeRate int64
	gasTargetPercentage  int64

	self *wemixNode

	lock  *sync.Mutex
	nodes map[string]*wemixNode

	// # of blocks consecutively mined by this node
	blocksMined int64
}

// latest block generated
type wemixWork struct {
	Height int64       `json:"height"`
	Hash   common.Hash `json:"hash"`
}

// block build parameters for caching
type blockBuildParameters struct {
	height               uint64
	blockInterval        int64
	maxBaseFee           *big.Int
	gasLimit             *big.Int
	baseFeeMaxChangeRate int64
	gasTargetPercentage  int64
}

// reward related parameters
type rewardParameters struct {
	rewardAmount                                 *big.Int
	staker, ecoSystem, maintenance, feeCollector *common.Address
	members                                      []*wemixMember
	distributionMethod                           []*big.Int
	blocksPer                                    int64
}

const (
	// block build parameters used before the governance is set up
	defaultBlockInterval       = 15
	defaultGasTargetPercentage = 100
)

var (
	etcdClusterName           = "Wemix"
	big0                      = big.NewInt(0)
	nilAddress                = common.Address{}
	defaultBriocheBlockReward = big.NewInt(1e18)
	admin                     *wemixAdmin

	ErrAlreadyRunning = errors.New("already running")
	ErrExists         = errors.New("already exists")
	ErrIneligible     = errors.New("not eligible")
	ErrInvalidEnode   = errors.New("invalid enode")
	ErrInvalidToken   = errors.New("invalid token")
	ErrInvalidWork    = errors.New("invalid work")
	ErrNotFound       = errors.New("not found")
	ErrNotRunning     = errors.New("not running")

	// cached block build parameters
	blockBuildParamsLock = &sync.Mutex{}
	blockBuildParams     *blockBuildParameters

	// testnet block 94 rewards
	testnetBlock94Rewards       []reward
	testnetBlock94RewardsString = `[
		{ "addr": "0x6f488615e6b462ce8909e9cd34c3f103994ab2fb", "reward": 100000000000000000 },
		{ "addr": "0x6bd26c4a45e7d7cac2a389142f99f12e5713d719", "reward": 250000000000000000 },
		{ "addr": "0x816e30b6c314ba5d1a67b1b54be944ce4554ed87", "reward": 306213253695614752 }]`
)

func (n *wemixNode) eq(m *wemixNode) bool {
	return n.Name == m.Name && n.Id == m.Id && n.Ip == m.Ip && n.Port == m.Port
}

// convert v5 id to v4 id
func toIdv4(id string) (string, error) {
	if len(id) == 64 {
		return id, nil
	}
	if len(id) == 128 {
		idv4, err := enode.ParseV4(fmt.Sprintf("enode://%v@127.0.0.1:8589", id))
		if err != nil {
			return "", err
		}
		return idv4.ID().String(), nil
	}
	return "", fmt.Errorf("invalid V5 Identifier")
}

// returns
//  1. extradata of genesis block, which is the id of the node that is allowed
//     to generated blocks before admin contract is established.
//  2. returns the coinbase of genesis block, which should be the admin
//     contract creator
func (ma *wemixAdmin) getGenesisInfo() (string, common.Address, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block, err := ma.cli.HeaderByNumber(ctx, big0)
	if err != nil {
		return "", common.Address{}, err
	}
	var nodeId string
	if len(block.Extra) < 64 {
		return "", common.Address{}, fmt.Errorf("invalid bootnode id in the genesis block")
	} else if len(block.Extra) == 64 {
		nodeId = hex.EncodeToString(block.Extra)
	} else if len(block.Extra) <= 128 {
		return "", common.Address{}, fmt.Errorf("invalid bootnode id in the genesis block")
	} else {
		nodeId = string(block.Extra[len(block.Extra)-128:])
	}
	nodeId, _ = toIdv4(nodeId)
	return nodeId, block.Coinbase, nil
}

func (ma *wemixAdmin) getRegGovEnvContracts(ctx context.Context, height *big.Int) (*gov.GovContracts, error) {
	if ctx == nil {
		var cancel func()
		ctx, cancel = context.WithCancel(context.Background())
		defer cancel()
	}
	opts := &bind.CallOpts{Context: ctx, BlockNumber: height}
	return gov.GetGovContractsByOwner(opts, ma.cli, ma.bootAccount)
}

// returns []*wemixNode from map[string]*wemixNode
func (ma *wemixAdmin) getNodes() []*wemixNode {
	ma.lock.Lock()
	defer ma.lock.Unlock()

	var nodes []*wemixNode
	for _, i := range ma.nodes {
		nodes = append(nodes, i)
	}
	return nodes
}

// returns
//  1. currentMiner *wemixNode: the current leader
//  2. nextMiner *wemixNode: the most eligible miner for the given height,
//     which is up and running
//  3. nodes []*wemixNode: copies of map[string]*wemixNode, not references,
//     sorted by id, i.e. mining order
//
// 'locked' indicates whether ma.lock is held by the caller or not
func (ma *wemixAdmin) getMinerNodes(height int64, locked bool) (*wemixNode, *wemixNode, []*wemixNode) {
	var nodes []*wemixNode
	if !locked {
		ma.lock.Lock()
	}
	for _, i := range ma.nodes {
		n := new(wemixNode)
		*n = *i
		nodes = append(nodes, n)
	}
	if !locked {
		ma.lock.Unlock()
	}
	if len(nodes) == 0 {
		return nil, nil, nodes
	}

	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Name < nodes[j].Name
	})

	for _, n := range nodes {
		if (ma.self != nil && n.Id == ma.self.Id) || ma.isPeerUp(n.Id) {
			n.Status = "up"
		} else {
			n.Status = "down"
		}
	}

	_, leaderNode := ma.etcdLeader(locked)
	var miner, next *wemixNode
	ix := int(height/admin.blocksPer) % len(nodes)
	i := ix
	for j := 0; j < len(nodes); j++ {
		if miner != nil && next != nil {
			break
		}
		n := nodes[i]
		if miner == nil && leaderNode != nil && n.Name == leaderNode.Name {
			miner = n
			miner.Miner = true
		}
		if next == nil && n.Status == "up" {
			next = n
		}
		i = (i + 1) % len(nodes)
	}

	return miner, next, nodes
}

// get nodes from the Governance contract
func (ma *wemixAdmin) getWemixNodes(ctx context.Context, block *big.Int) ([]*wemixNode, error) {
	callOpts := &bind.CallOpts{Context: ctx, BlockNumber: block}
	nodes := make([]*wemixNode, 0)
	nodeLength, err := ma.contracts.GovImp.GetNodeLength(callOpts)
	if err != nil {
		return nil, err
	}
	count := nodeLength.Int64()
	for i := int64(1); i <= count; i++ {
		node, err := ma.contracts.GovImp.GetNode(callOpts, big.NewInt(i))
		if err != nil {
			return nil, err
		}
		member, err := ma.contracts.GovImp.GetMember(callOpts, big.NewInt(i))
		if err != nil {
			return nil, err
		}

		sid := hex.EncodeToString(node.Enode)
		if len(sid) != 128 {
			return nil, ErrInvalidEnode
		}
		idv4, _ := toIdv4(sid)
		nodes = append(nodes, &wemixNode{
			Name:  string(node.Name),
			Enode: sid,
			Ip:    string(node.Ip),
			Id:    idv4,
			Port:  int(node.Port.Int64()),
			Addr:  member,
		})
	}
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Name < nodes[j].Name
	})
	return nodes, err
}

// getRewardParams reads the reward parameters at height through the node's RPC client
// using the legacy contract lookup path (getRegGovEnvContracts).
func (ma *wemixAdmin) getRewardParams(ctx context.Context, height *big.Int) (*rewardParameters, error) {
	contracts, err := ma.getRegGovEnvContracts(ctx, height)
	if err != nil {
		return nil, err
	}
	callers := &gov.GovCallers{
		Registry:         &contracts.Registry.RegistryCaller,
		GovImp:           &contracts.GovImp.GovImpCaller,
		StakingImp:       &contracts.StakingImp.StakingImpCaller,
		BallotStorageImp: &contracts.BallotStorageImp.BallotStorageImpCaller,
		EnvStorageImp:    &contracts.EnvStorageImp.EnvStorageImpCaller,
	}
	return readRewardParams(ctx, callers, height)
}

// getRewardParamsFromCaller reads the reward parameters at height through caller.
func (ma *wemixAdmin) getRewardParamsFromCaller(ctx context.Context, caller bind.ContractCaller, height *big.Int) (*rewardParameters, error) {
	opts := &bind.CallOpts{Context: ctx, BlockNumber: height}
	contracts, err := gov.GetGovCallersByOwner(opts, caller, ma.bootAccount)
	if err != nil {
		return nil, err
	}
	return readRewardParams(ctx, contracts, height)
}

func readRewardParams(ctx context.Context, contracts *gov.GovCallers, height *big.Int) (*rewardParameters, error) {
	var err error
	rp := &rewardParameters{}
	opts := &bind.CallOpts{Context: ctx, BlockNumber: height}

	rp.rewardAmount, err = contracts.EnvStorageImp.GetBlockRewardAmount(opts)
	if err != nil {
		return nil, err
	}

	distributionMethod1, distributionMethod2, distributionMethod3, distributionMethod4, err := contracts.EnvStorageImp.GetBlockRewardDistributionMethod(opts)
	if err != nil {
		return nil, err
	}
	rp.distributionMethod = []*big.Int{distributionMethod1, distributionMethod2, distributionMethod3, distributionMethod4}

	staker, err := contracts.Registry.GetContractAddress(opts, metclient.ToBytes32(gov.DOMAIN_StakingReward))
	if err != nil {
		return nil, errors.Wrap(err, gov.DOMAIN_StakingReward)
	}
	rp.staker = &staker

	ecoSystem, err := contracts.Registry.GetContractAddress(opts, metclient.ToBytes32(gov.DOMAIN_Ecosystem))
	if err != nil {
		return nil, errors.Wrap(err, gov.DOMAIN_Ecosystem)
	}
	rp.ecoSystem = &ecoSystem

	maintenance, err := contracts.Registry.GetContractAddress(opts, metclient.ToBytes32(gov.DOMAIN_Maintenance))
	if err != nil {
		return nil, errors.Wrap(err, gov.DOMAIN_Maintenance)
	}
	rp.maintenance = &maintenance

	feeCollector, err := contracts.Registry.GetContractAddress(opts, metclient.ToBytes32(gov.DOMAIN_FeeCollector))
	if err != nil {
		if errors.Is(err, ErrStateRead) {
			return nil, errors.Wrap(err, gov.DOMAIN_FeeCollector)
		}
		rp.feeCollector = nil
	} else {
		rp.feeCollector = &feeCollector
	}

	blocksPer, err := contracts.EnvStorageImp.GetBlocksPer(opts)
	if err != nil {
		return nil, err
	}
	rp.blocksPer = blocksPer.Int64()

	countBig, err := contracts.GovImp.GetMemberLength(opts)
	if err != nil {
		return nil, err
	}
	count := countBig.Int64()
	for i := int64(1); i <= count; i++ {
		index := big.NewInt(i)
		member, err := contracts.GovImp.GetMember(opts, index)
		if err != nil {
			return nil, err
		}
		reward, err := contracts.GovImp.GetReward(opts, index)
		if err != nil {
			return nil, err
		}
		stake, err := contracts.StakingImp.LockedBalanceOf(opts, member)
		if err != nil {
			return nil, err
		}
		rp.members = append(rp.members, &wemixMember{
			Staker: member,
			Reward: reward,
			Stake:  stake,
		})
	}
	return rp, nil
}

// temporary internal structure to collect data from governance contracts
type govdata struct {
	blockNum, modifiedBlock                        int64
	blockInterval, blocksPer, maxIdleBlockInterval int64
	blockReward, maxPriorityFeePerGas              *big.Int
	maxBaseFee, gasLimit                           *big.Int
	baseFeeMaxChangeRate, gasTargetPercentage      int64
	nodes, addedNodes, updatedNodes, deletedNodes  []*wemixNode
}

func (ma *wemixAdmin) getGovData(refresh bool) (*govdata, error) {
	data := new(govdata)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block, err := ma.cli.HeaderByNumber(ctx, nil)
	if err != nil {
		return data, err
	}
	data.blockNum = block.Number.Int64()
	if !refresh && data.blockNum <= ma.lastBlock {
		return data, err
	}

	opts := &bind.CallOpts{Context: ctx, BlockNumber: block.Number}
	modifiedBlock, err := ma.contracts.GovImp.ModifiedBlock(opts)
	if err != nil {
		return data, err
	}
	data.modifiedBlock = modifiedBlock.Int64()

	if !refresh && ma.modifiedBlock == data.modifiedBlock {
		return data, nil
	}

	data.blockInterval = ma.blockInterval
	if blockInterval, err := ma.contracts.EnvStorageImp.GetBlockCreationTime(opts); err == nil {
		data.blockInterval = blockInterval.Int64()
	}

	data.blocksPer = ma.blocksPer
	if blocksPer, err := ma.contracts.EnvStorageImp.GetBlocksPer(opts); err == nil {
		data.blocksPer = blocksPer.Int64()
	}

	data.maxIdleBlockInterval = int64(params.MaxIdleBlockInterval)
	if maxIdleBlockInterval, err := ma.contracts.EnvStorageImp.GetMaxIdleBlockInterval(opts); err == nil {
		data.maxIdleBlockInterval = maxIdleBlockInterval.Int64()
	}

	blockReward, err := ma.contracts.EnvStorageImp.GetBlockRewardAmount(opts)
	if err != nil {
		return data, err
	}
	data.blockReward = blockReward

	maxPriorityFeePerGas, err := ma.contracts.EnvStorageImp.GetMaxPriorityFeePerGas(opts)
	if err != nil {
		return data, err
	}
	data.maxPriorityFeePerGas = maxPriorityFeePerGas

	gasLimit, baseFeeMaxChangeRate, gasTargetPercentage, err := ma.contracts.EnvStorageImp.GetGasLimitAndBaseFee(opts)
	if err != nil {
		return data, err
	}
	data.gasLimit = gasLimit
	data.baseFeeMaxChangeRate = baseFeeMaxChangeRate.Int64()
	data.gasTargetPercentage = gasTargetPercentage.Int64()

	maxBaseFee, err := ma.contracts.EnvStorageImp.GetMaxBaseFee(opts)
	if err != nil {
		return data, err
	}
	data.maxBaseFee = maxBaseFee

	data.nodes, err = ma.getWemixNodes(ctx, block.Number)
	if err != nil {
		return data, err
	}

	oldNodes := ma.getNodes()
	sort.Slice(oldNodes, func(i, j int) bool {
		return oldNodes[i].Name < oldNodes[j].Name
	})
	sort.Slice(data.nodes, func(i, j int) bool {
		return data.nodes[i].Name < data.nodes[j].Name
	})

	i, j := 0, 0
	for {
		if i >= len(oldNodes) || j >= len(data.nodes) {
			break
		}
		v := strings.Compare(oldNodes[i].Name, data.nodes[j].Name)
		if v == 0 {
			if !oldNodes[i].eq(data.nodes[j]) {
				data.updatedNodes = append(data.updatedNodes, data.nodes[j])
			}
			i++
			j++
		} else if v < 0 {
			data.deletedNodes = append(data.deletedNodes, oldNodes[i])
			i++
		} else if v > 0 {
			data.addedNodes = append(data.addedNodes, data.nodes[j])
			j++
		}
	}

	if i < len(oldNodes) {
		for ; i < len(oldNodes); i++ {
			data.deletedNodes = append(data.deletedNodes, oldNodes[i])
		}
	}
	if j < len(data.nodes) {
		for ; j < len(data.nodes); j++ {
			data.addedNodes = append(data.addedNodes, data.nodes[j])
		}
	}
	return data, nil
}

// StartAdmin starts the wemix admin on stack. chain is the node's block chain;
// it is nil in light mode, where governance is only read through RPC.
func StartAdmin(stack *node.Node, datadir string, chain *core.BlockChain) {
	if !(params.ConsensusMethod == params.ConsensusPoA ||
		params.ConsensusMethod == params.ConsensusETCD ||
		params.ConsensusMethod == params.ConsensusPBFT) {
		utils.Fatalf("Invalid Consensus Method: %d\n", params.ConsensusMethod)
	}

	rpcCli, err := stack.Attach()
	if err != nil {
		utils.Fatalf("Failed to attach to self: %v", err)
	}

	cli := ethclient.NewClient(rpcCli)
	ma := &wemixAdmin{
		stack:       stack,
		lock:        &sync.Mutex{},
		Updates:     make(chan bool, 10),
		rpcCli:      rpcCli,
		cli:         cli,
		blocksPer:   100,
		etcdDir:     path.Join(datadir, "etcd"),
		etcdTimeout: 30 * time.Second,
	}

	// Blocks can arrive already. Publish the admin only after the registry owner is
	// known, or governance would look as if it were not deployed.
	ma.bootNodeId, ma.bootAccount, err = ma.getGenesisInfo()
	if err == nil && chain != nil {
		ma.governance = newGovernanceReader(chain, ma.bootAccount)
	}
	admin = ma
	if err != nil {
		return
	}

	go admin.run()
	go admin.handleNewBlocks()
	go func() {
		for {
			time.Sleep(time.Duration(SyncIdleThreshold/2) * time.Second)
			syncCheck()
		}
	}()
}

func (ma *wemixAdmin) addPeer(node *wemixNode) error {
	if ma.nodeInfo == nil || node.Id == ma.nodeInfo.ID || ma.self == nil {
		return nil
	}

	var ok bool
	ctx, cancel := context.WithCancel(context.Background())
	id := fmt.Sprintf("enode://%s@%s:%d", node.Enode, node.Ip, node.Port)
	// TODO: trusted peers need more work
	//e := ma.rpcCli.CallContext(ctx, &ok, "admin_addTrustedPeer", id)
	e := ma.rpcCli.CallContext(ctx, &ok, "admin_addPeer", id)
	cancel()
	if e != nil || !ok {
		log.Error(fmt.Sprintf("Cannot add peer %s: %v", id, e))
	} else {
		log.Info(fmt.Sprintf("Added %s.", id))
	}

	return nil
}

func (ma *wemixAdmin) update() {
	if ma.contracts == nil || ma.contracts.Registry == nil || ma.nodeInfo == nil {
		return
	}

	refresh := false
	contracts, err := ma.getRegGovEnvContracts(nil, nil)
	if err != nil {
		return
	} else if !ma.contracts.Equal(contracts) {
		ma.contracts = contracts
		refresh = true
	}

	data, err := ma.getGovData(refresh)
	if err != nil {
		log.Error(fmt.Sprintf("Failed to get nodes: %v", err))
	} else if refresh ||
		(data.modifiedBlock != 0 && ma.modifiedBlock != data.modifiedBlock) {
		log.Debug(fmt.Sprintf("Modified Block: %d", data.modifiedBlock))

		ma.modifiedBlock = data.modifiedBlock
		ma.blockInterval = data.blockInterval
		ma.blocksPer = data.blocksPer
		ma.blockReward = data.blockReward
		ma.maxPriorityFeePerGas = data.maxPriorityFeePerGas
		ma.maxBaseFee = data.maxBaseFee
		ma.gasLimit = data.gasLimit
		ma.baseFeeMaxChangeRate = data.baseFeeMaxChangeRate
		ma.gasTargetPercentage = data.gasTargetPercentage

		_nodes := map[string]*wemixNode{}
		for _, i := range data.nodes {
			_nodes[i.Id] = i
			if i.Id == ma.nodeInfo.ID {
				ma.self = i
			}
		}
		ma.nodes = _nodes

		if len(data.addedNodes) > 0 {
			log.Debug("Added:\n")
			for _, i := range data.addedNodes {
				log.Debug(fmt.Sprintf("%v\n", i))
				ma.addPeer(i)
			}
		}
		if len(data.updatedNodes) > 0 {
			log.Debug("Updated:\n")
			for _, i := range data.updatedNodes {
				log.Debug(fmt.Sprintf("%v\n", i))
			}
		}
		if len(data.deletedNodes) > 0 {
			log.Debug("Deleted:\n")
			for _, i := range data.deletedNodes {
				log.Debug(fmt.Sprintf("%v\n", i))
			}
		}

		if params.MaxIdleBlockInterval != uint64(data.maxIdleBlockInterval) {
			params.MaxIdleBlockInterval = uint64(data.maxIdleBlockInterval)
		}

		// set coinbase and minimum gas price
		setGasCoinbase := func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var gasPriceOk bool
			err := ma.rpcCli.CallContext(ctx, &gasPriceOk, "miner_setGasPrice",
				"0x"+data.maxPriorityFeePerGas.Text(16))
			if err != nil || !gasPriceOk {
				log.Info("set minimum gas price failed",
					"maxPriorityFeePerGas", data.maxPriorityFeePerGas, "error", err)
			} else {
				log.Info("successfully set",
					"maxPriorityFeePerGas", data.maxPriorityFeePerGas)
			}

			if ma.self != nil && ma.self.Addr != nilAddress {
				var coinbaseOk bool
				err = ma.rpcCli.CallContext(ctx, &coinbaseOk, "miner_setEtherbase", &ma.self.Addr)
				if err != nil || !coinbaseOk {
					log.Info("set the coinbase", "error", err)
				} else {
					log.Info("successfully set the coinbase")
				}
			}
		}
		setGasCoinbase()
	}

	if data.blockNum != 0 {
		ma.lastBlock = data.blockNum
	}
}

// checkMining is called only when amPartner() is true; it starts the miner if not running.
func (ma *wemixAdmin) checkMining() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mining bool
	if err := ma.rpcCli.CallContext(ctx, &mining, "eth_mining"); err != nil {
		log.Error("Checking mining status", "failure", err)
		return
	}
	if mining {
		return
	}
	if err := ma.rpcCli.CallContext(ctx, nil, "miner_start", 1); err != nil {
		log.Error("Starting miner", "failed", err)
		return
	}
	log.Info("Started miner")
}

func (ma *wemixAdmin) run() {
	lt := time.Now()
	for {
		if ma.nodeInfo == nil {
			nodeInfo, err := ma.getNodeInfo()
			if err != nil {
				log.Error("Failed to get node info", "error", err)
			} else {
				ma.nodeInfo = nodeInfo
			}
		}
		if ma.contracts == nil {
			contracts, err := ma.getRegGovEnvContracts(nil, nil)
			if err == nil {
				ma.contracts = contracts
			}
		}
		if ma.contracts != nil && ma.nodeInfo != nil {
			ma.update()
			if ma.amPartner() && ma.self != nil && !ma.etcdIsRunning() {
				EtcdStart()
			}
		}

		if ma.amPartner() {
			ma.checkMining()

			t := time.Now()
			if t.Sub(lt).Seconds() >= 30 {
				lt = t
				nodes := ma.getNodes()
				for _, n := range nodes {
					if !ma.isPeerUp(n.Id) {
						ma.addPeer(n)
					}
				}
			}
		}

		to := make(chan bool, 1)
		go func() {
			time.Sleep(5 * time.Second)
			to <- true
		}()
		select {
		case <-ma.Updates:
		case <-to:
		}
	}
}

type reward struct {
	Addr   common.Address `json:"addr"`
	Reward *big.Int       `json:"reward"`
}

// handles rewards in testnet block 94
func handleBlock94Rewards(height *big.Int, rp *rewardParameters, _ /*fees*/ *big.Int) []reward {
	if height.Int64() != 94 || len(rp.members) != 0 ||
		*rp.staker != testnetBlock94Rewards[0].Addr ||
		*rp.ecoSystem != testnetBlock94Rewards[1].Addr ||
		*rp.maintenance != testnetBlock94Rewards[2].Addr {
		return nil
	}
	return testnetBlock94Rewards
}

// distributeRewards divides the rewardAmount among members according to their
// stakes, and allocates rewards to staker, ecoSystem, and maintenance accounts.
func distributeRewards(height *big.Int, rp *rewardParameters, blockReward *big.Int, fees *big.Int) ([]reward, error) {
	dm := new(big.Int)
	for i := 0; i < len(rp.distributionMethod); i++ {
		dm.Add(dm, rp.distributionMethod[i])
	}
	if dm.Int64() != 10000 {
		return nil, wemixminer.ErrNotInitialized
	}

	v10000 := big.NewInt(10000)
	minerAmount := new(big.Int).Set(blockReward)
	minerAmount.Div(minerAmount.Mul(minerAmount, rp.distributionMethod[0]), v10000)
	stakerAmount := new(big.Int).Set(blockReward)
	stakerAmount.Div(stakerAmount.Mul(stakerAmount, rp.distributionMethod[1]), v10000)
	ecoSystemAmount := new(big.Int).Set(blockReward)
	ecoSystemAmount.Div(ecoSystemAmount.Mul(ecoSystemAmount, rp.distributionMethod[2]), v10000)
	// the rest goes to maintenance
	maintenanceAmount := new(big.Int).Set(blockReward)
	maintenanceAmount.Sub(maintenanceAmount, minerAmount)
	maintenanceAmount.Sub(maintenanceAmount, stakerAmount)
	maintenanceAmount.Sub(maintenanceAmount, ecoSystemAmount)

	// if feeCollector is not specified, i.e. nil, fees go to maintenance
	if rp.feeCollector == nil {
		maintenanceAmount.Add(maintenanceAmount, fees)
	}

	var rewards []reward
	if n := len(rp.members); n > 0 {
		stakeTotal, equalStakes := big.NewInt(0), true
		for i := 0; i < n; i++ {
			if equalStakes && i < n-1 && rp.members[i].Stake.Cmp(rp.members[i+1].Stake) != 0 {
				equalStakes = false
			}
			stakeTotal.Add(stakeTotal, rp.members[i].Stake)
		}

		if equalStakes {
			v0, v1 := big.NewInt(0), big.NewInt(1)
			vn := big.NewInt(int64(n))
			b := new(big.Int).Set(minerAmount)
			d := new(big.Int)
			d.Div(b, vn)
			for i := 0; i < n; i++ {
				rewards = append(rewards, reward{
					Addr:   rp.members[i].Reward,
					Reward: new(big.Int).Set(d),
				})
			}
			d.Mul(d, vn)
			b.Sub(b, d)
			for ix := height.Int64() % int64(n); b.Cmp(v0) > 0; ix = (ix + 1) % int64(n) {
				rewards[ix].Reward.Add(rewards[ix].Reward, v1)
				b.Sub(b, v1)
			}
		} else {
			// rewards distributed according to stakes
			v0, v1 := big.NewInt(0), big.NewInt(1)
			remainder := new(big.Int).Set(minerAmount)
			for i := 0; i < n; i++ {
				memberReward := new(big.Int).Mul(minerAmount, rp.members[i].Stake)
				memberReward.Div(memberReward, stakeTotal)
				remainder.Sub(remainder, memberReward)
				rewards = append(rewards, reward{
					Addr:   rp.members[i].Reward,
					Reward: memberReward,
				})
			}
			for ix := height.Int64() % int64(n); remainder.Cmp(v0) > 0; ix = (ix + 1) % int64(n) {
				rewards[ix].Reward.Add(rewards[ix].Reward, v1)
				remainder.Sub(remainder, v1)
			}
		}
	}
	rewards = append(rewards, reward{
		Addr:   *rp.staker,
		Reward: stakerAmount,
	})
	rewards = append(rewards, reward{
		Addr:   *rp.ecoSystem,
		Reward: ecoSystemAmount,
	})
	rewards = append(rewards, reward{
		Addr:   *rp.maintenance,
		Reward: maintenanceAmount,
	})
	if rp.feeCollector != nil {
		rewards = append(rewards, reward{
			Addr:   *rp.feeCollector,
			Reward: fees,
		})
	}
	return rewards, nil
}

func calculateRewardsWithParams(config *params.ChainConfig, rp *rewardParameters, num, fees *big.Int, addBalance func(common.Address, *big.Int)) (rewards []byte, err error) {
	if (rp.staker == nil && rp.ecoSystem == nil && rp.maintenance == nil) || len(rp.members) == 0 {
		// handle testnet block 94 rewards
		if rewards94 := handleBlock94Rewards(num, rp, fees); rewards94 != nil {
			if addBalance != nil {
				for _, i := range rewards94 {
					addBalance(i.Addr, i.Reward)
				}
			}
			rewards, err = json.Marshal(rewards94)
			return
		}
		err = wemixminer.ErrNotInitialized
		return
	}

	var blockReward *big.Int
	if config.IsBrioche(num) {
		blockReward = config.Brioche.GetBriocheBlockReward(defaultBriocheBlockReward, num)
	} else {
		// if the wemix chain is not on brioche hard fork, use the `rewardAmount` from gov contract
		blockReward = new(big.Int).Set(rp.rewardAmount)
	}

	// block reward
	// - not brioche chain: use `EnvStorageImp.getBlockRewardAmount()`
	// - brioche chain
	//   - config.Brioche.BlockReward != nil: config.Brioche.BlockReward
	//   - config.Brioche.BlockReward == nil: 1e18
	//   - apply halving for BlockReward
	rr, errr := distributeRewards(num, rp, blockReward, fees)
	if errr != nil {
		err = errr
		return
	}

	if addBalance != nil {
		for _, i := range rr {
			addBalance(i.Addr, i.Reward)
		}
	}

	rewards, err = json.Marshal(rr)
	return
}

// calculateRewardsLegacy reads the reward parameters through eth_call at block num-1.
// It is used for blocks before the Dalgona fork.
func calculateRewardsLegacy(config *params.ChainConfig, num, fees *big.Int, addBalance func(common.Address, *big.Int)) ([]byte, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rp, err := admin.getRewardParams(ctx, big.NewInt(num.Int64()-1))
	if err != nil {
		// all goes to the coinbase
		return nil, wemixminer.ErrNotInitialized
	}

	return calculateRewardsWithParams(config, rp, num, fees, addBalance)
}

// calculateRewards computes the block rewards of header. Blocks before the
// Dalgona fork use the eth_call based lookup; from Dalgona on, the reward
// parameters are read from the parent state.
func calculateRewards(chain consensus.ChainHeaderReader, header *types.Header, db state.Database, addBalance func(common.Address, *big.Int)) ([]byte, error) {
	if admin == nil {
		return nil, wemixminer.ErrNotInitialized
	}
	if !chain.Config().IsDalgona(header.Number) {
		return calculateRewardsLegacy(chain.Config(), header.Number, header.Fees, addBalance)
	}
	return calculateRewardsFromParent(chain, header, db, addBalance)
}

// calculateRewardsFromParent reads the reward parameters from the parent state of header.
func calculateRewardsFromParent(chain consensus.ChainHeaderReader, header *types.Header, db state.Database, addBalance func(common.Address, *big.Int)) ([]byte, error) {
	caller, err := newBlockStateCallerAtParent(chain, header, db)
	if err != nil {
		return nil, err
	}

	rp, err := admin.getRewardParamsFromCaller(context.Background(), caller, caller.header.Number)
	if errors.Is(err, ErrStateRead) {
		return nil, err
	}
	// Catch state read errors swallowed by inner lookups such as GetRegistryByOwner.
	if stateErr := caller.state.Error(); stateErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrStateRead, stateErr)
	}
	if err != nil {
		// all goes to the coinbase
		return nil, wemixminer.ErrNotInitialized
	}

	return calculateRewardsWithParams(chain.Config(), rp, header.Number, header.Fees, addBalance)
}

func getCoinbase(height *big.Int, parentHash common.Hash) (common.Address, error) {
	if admin == nil {
		return common.Address{}, wemixminer.ErrNotInitialized
	}

	prvKey := admin.stack.Server().PrivateKey
	if admin.self != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		e, err := admin.membersAt(ctx, new(big.Int).Sub(height, common.Big1), parentHash)
		if err != nil {
			return common.Address{}, err
		}
		return e.enodeExists(crypto.FromECDSAPub(&prvKey.PublicKey)[1:])
	} else if admin.nodeInfo != nil && admin.nodeInfo.ID == admin.bootNodeId {
		return admin.bootAccount, nil
	} else {
		return common.Address{}, ethereum.NotFound
	}
}

func signBlock(height *big.Int, parentHash, hash common.Hash) (common.Address, []byte, error) {
	if admin == nil {
		return common.Address{}, nil, wemixminer.ErrNotInitialized
	}
	prvKey := admin.stack.Server().PrivateKey
	sig, err := crypto.Sign(crypto.Keccak256(append(height.Bytes(), hash.Bytes()...)), prvKey)
	if err != nil {
		return common.Address{}, nil, err
	}

	if admin.self != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		e, err := admin.membersAt(ctx, new(big.Int).Sub(height, common.Big1), parentHash)
		if err != nil {
			return common.Address{}, nil, err
		}
		addr, err := e.enodeExists(crypto.FromECDSAPub(&prvKey.PublicKey)[1:])
		if err != nil {
			return common.Address{}, nil, err
		}
		return addr, sig, nil
	} else if admin.nodeInfo != nil && admin.nodeInfo.ID == admin.bootNodeId {
		return admin.bootAccount, sig, nil
	} else {
		return common.Address{}, sig, wemixminer.ErrNotInitialized
	}
}

// verifyBlockSig reports whether the block at height on top of parentHash is
// signed by a member that may mine it. Before the Dalgona fork every failed
// lookup counts as a verdict; from the fork on, an error means that the lookup
// could not be answered on this node.
func verifyBlockSig(height *big.Int, parentHash common.Hash, coinbase common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error) {
	// Without an admin there is nothing to verify against; reject rather
	// than accept an unchecked signature.
	if admin == nil {
		return false, nil
	}
	if !admin.readsParentState(height) {
		return verifyBlockSigLegacy(height, parentHash, coinbase, nodeId, hash, sig, checkMinerLimit), nil
	}
	gs, err := admin.governance.stateAfter(new(big.Int).Sub(height, common.Big1), parentHash)
	if err != nil {
		return false, err
	}
	if !gs.established {
		return true, nil
	}
	if gs.membersErr != nil {
		return false, nil
	}
	return admin.verifyMiner(context.Background(), gs.members, height, parentHash, coinbase, nodeId, hash, sig, checkMinerLimit)
}

// verifyBlockSigLegacy looks the members up by block number through eth_call.
// It is used for blocks before the Dalgona fork.
func verifyBlockSigLegacy(height *big.Int, parentHash common.Hash, coinbase common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	num := new(big.Int).Sub(height, common.Big1)
	contracts, err := admin.getRegGovEnvContracts(ctx, num)
	if err != nil {
		return err == wemixminer.ErrNotInitialized || errors.Is(err, ethereum.NotFound)
	}
	gov := contracts.GovImp
	count, err := gov.GetMemberLength(&bind.CallOpts{Context: ctx, BlockNumber: num})
	if err != nil {
		return err == wemixminer.ErrNotInitialized
	}
	if count.Sign() == 0 {
		return true
	}
	e, err := getCoinbaseEnodeCache(ctx, num, gov)
	if err != nil {
		return false
	}
	ok, err := admin.verifyMiner(ctx, e, height, parentHash, coinbase, nodeId, hash, sig, checkMinerLimit)
	return err == nil && ok
}

// verifyMiner checks the block signature and the miner limit against e, the
// members after the parent block.
func (ma *wemixAdmin) verifyMiner(ctx context.Context, e *coinbaseEnodeEntry, height *big.Int, parentHash common.Hash, coinbase common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error) {
	// if minerNodeId is given, i.e. present in block header, use it,
	// otherwise, derive it from the codebase
	var data []byte
	if len(nodeId) == 0 {
		nodeId = e.coinbase2enode[string(coinbase[:])]
		if len(nodeId) == 0 {
			return false, nil
		}
		data = append(height.Bytes(), hash.Bytes()...)
		data = crypto.Keccak256(data)
	} else {
		if _, err := e.enodeExists(nodeId); err != nil {
			return false, nil
		}
		data = hash.Bytes()
	}
	pubKey, err := crypto.Ecrecover(data, sig)
	if err != nil || len(pubKey) < 1 || !bytes.Equal(nodeId, pubKey[1:]) {
		return false, nil
	}
	if !checkMinerLimit {
		return true, nil
	}
	return ma.withinMinerLimit(ctx, e, height, parentHash, nodeId)
}

func (ma *wemixAdmin) getNodeInfo() (*p2p.NodeInfo, error) {
	var nodeInfo *p2p.NodeInfo
	ctx, cancel := context.WithCancel(context.Background())
	err := ma.rpcCli.CallContext(ctx, &nodeInfo, "admin_nodeInfo")
	cancel()
	if err != nil {
		log.Error("Cannot get node info", "error", err)
	}
	return nodeInfo, err
}

func (ma *wemixAdmin) getPeerInfo(id string) (*p2p.NodeInfo, error) {
	var nodeInfo *p2p.NodeInfo
	ctx, cancel := context.WithCancel(context.Background())
	err := ma.rpcCli.CallContext(ctx, &nodeInfo, "admin_peerInfo", id)
	cancel()
	if err != nil {
		log.Error("Cannot get peer info", "id", id, "error", err)
	}
	return nodeInfo, err
}

func (ma *wemixAdmin) isPeerUp(id string) bool {
	nodeInfo, err := ma.getPeerInfo(id)
	return err == nil && nodeInfo != nil
}

func (ma *wemixAdmin) amPartner() bool {
	if admin == nil {
		return false
	}
	return admin.self != nil || (admin.nodeInfo != nil && admin.nodeInfo.ID == admin.bootNodeId)
}

func AmPartner() bool {
	if admin == nil {
		return false
	}

	admin.lock.Lock()
	defer admin.lock.Unlock()

	return admin.amPartner()
}

// id is v4 id
func IsPartner(id string) bool {
	if admin == nil {
		return false
	}

	admin.lock.Lock()
	defer admin.lock.Unlock()

	_, ok := admin.nodes[id]
	if !ok {
		return id == admin.bootNodeId
	}

	return true
}

// id is v4 id
func AmHub(id string) int {
	if admin == nil || admin.self == nil {
		return -1
	}

	admin.lock.Lock()
	defer admin.lock.Unlock()
	if strings.HasPrefix(strings.ToUpper(admin.self.Id), strings.ToUpper(id)) {
		return 1
	}
	return 0
}

func suggestGasPrice() *big.Int {
	defaultFee := big.NewInt(100 * params.GWei)
	if admin == nil || admin.contracts == nil || admin.contracts.EnvStorageImp == nil {
		return defaultFee
	}
	fee, err := admin.contracts.EnvStorageImp.GetMaxPriorityFeePerGas(nil)
	if err != nil {
		return defaultFee
	}
	return fee
}

// getBlockBuildParameters returns the governance parameters for building a block
// on top of the block (height, hash).
func getBlockBuildParameters(height *big.Int, hash common.Hash) (blockInterval int64, maxBaseFee, gasLimit *big.Int, baseFeeMaxChangeRate, gasTargetPercentage int64, err error) {
	if admin == nil || !admin.readsParentState(new(big.Int).Add(height, common.Big1)) {
		return getBlockBuildParametersLegacy(height)
	}
	gs, err := admin.governance.stateAfter(height, hash)
	if err == nil && gs.buildParams == nil {
		err = wemixminer.ErrNotInitialized
	}
	if err != nil {
		return defaultBlockInterval, big.NewInt(0), big.NewInt(0), 0, defaultGasTargetPercentage, err
	}
	// Copy the integers: the state is shared and callers may modify the result.
	p := gs.buildParams
	return p.blockInterval, new(big.Int).Set(p.maxBaseFee), new(big.Int).Set(p.gasLimit), p.baseFeeMaxChangeRate, p.gasTargetPercentage, nil
}

// getBlockBuildParametersLegacy looks the parameters up by block number through
// eth_call. It is used for building blocks before the Dalgona fork.
func getBlockBuildParametersLegacy(height *big.Int) (blockInterval int64, maxBaseFee, gasLimit *big.Int, baseFeeMaxChangeRate, gasTargetPercentage int64, err error) {
	err = wemixminer.ErrNotInitialized

	blockBuildParamsLock.Lock()
	if blockBuildParams != nil && blockBuildParams.height == height.Uint64() {
		// use chached
		blockInterval = blockBuildParams.blockInterval
		maxBaseFee = blockBuildParams.maxBaseFee
		gasLimit = blockBuildParams.gasLimit
		baseFeeMaxChangeRate = blockBuildParams.baseFeeMaxChangeRate
		gasTargetPercentage = blockBuildParams.gasTargetPercentage
		blockBuildParamsLock.Unlock()
		err = nil
		return
	}
	blockBuildParamsLock.Unlock()

	// default values
	blockInterval = defaultBlockInterval
	maxBaseFee = big.NewInt(0)
	gasLimit = big.NewInt(0)
	baseFeeMaxChangeRate = 0
	gasTargetPercentage = defaultGasTargetPercentage

	if admin == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		env *gov.EnvStorageImp
		gov *gov.GovImp
	)
	contracts, err2 := admin.getRegGovEnvContracts(ctx, height)
	if err2 != nil {
		err = wemixminer.ErrNotInitialized
		return
	}
	env, gov = contracts.EnvStorageImp, contracts.GovImp

	opts := &bind.CallOpts{Context: ctx, BlockNumber: height}
	if count, err2 := gov.GetMemberLength(opts); err2 != nil || count.Sign() == 0 {
		err = wemixminer.ErrNotInitialized
		return
	}
	p, err2 := readBlockBuildParameters(opts, &env.EnvStorageImpCaller)
	if err2 != nil {
		err = wemixminer.ErrNotInitialized
		return
	}
	p.height = height.Uint64()

	// cache it
	blockBuildParamsLock.Lock()
	blockBuildParams = p
	blockBuildParamsLock.Unlock()
	return p.blockInterval, p.maxBaseFee, p.gasLimit, p.baseFeeMaxChangeRate, p.gasTargetPercentage, nil
}

// readBlockBuildParameters reads the block build parameters with opts. The caller
// sets the height.
func readBlockBuildParameters(opts *bind.CallOpts, env *gov.EnvStorageImpCaller) (*blockBuildParameters, error) {
	blockInterval, err := env.GetBlockCreationTime(opts)
	if err != nil {
		return nil, err
	}
	gasLimit, baseFeeMaxChangeRate, gasTargetPercentage, err := env.GetGasLimitAndBaseFee(opts)
	if err != nil {
		return nil, err
	}
	maxBaseFee, err := env.GetMaxBaseFee(opts)
	if err != nil {
		return nil, err
	}
	return &blockBuildParameters{
		blockInterval:        blockInterval.Int64(),
		maxBaseFee:           maxBaseFee,
		gasLimit:             gasLimit,
		baseFeeMaxChangeRate: baseFeeMaxChangeRate.Int64(),
		gasTargetPercentage:  gasTargetPercentage.Int64(),
	}, nil
}

func (ma *wemixAdmin) toMiningPeers(nodes []*wemixNode) string {
	var bb bytes.Buffer
	for _, n := range nodes {
		if bb.Len() != 0 {
			bb.Write([]byte(" "))
		}
		bb.Write([]byte(fmt.Sprintf("%s/%s", n.Name, n.Status)))
		if n.Miner {
			bb.Write([]byte("/*"))
		}
	}
	return bb.String()
}

func (ma *wemixAdmin) miners() string {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block, err := ma.cli.HeaderByNumber(ctx, nil)
	if err != nil {
		return ""
	}
	height := block.Number.Int64()

	_, _, nodes := ma.getMinerNodes(height+1, false)
	return ma.toMiningPeers(nodes)
}

func Info() interface{} {
	if admin == nil || admin.contracts == nil {
		return ""
	}
	self := admin.self
	var nodes []*wemixNode
	for _, i := range admin.nodes {
		nodes = append(nodes, i)
	}
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Name < nodes[j].Name
	})

	ca := admin.contracts.Address()
	info := &map[string]interface{}{
		"consensus":                 params.ConsensusMethod,
		"registry":                  ca.Registry,
		"governance":                ca.Gov,
		"staking":                   ca.Staking,
		"modifiedblock":             admin.modifiedBlock,
		"blocksPer":                 admin.blocksPer,
		"blockInterval":             admin.blockInterval,
		"blockReward":               admin.blockReward,
		"maxPriorityFeePerGas":      admin.maxPriorityFeePerGas,
		"blockGasLimit":             admin.gasLimit,
		"maxBaseFee":                admin.maxBaseFee,
		"baseFeeMaxChangeRate":      admin.baseFeeMaxChangeRate,
		"gasTargetPercentage":       admin.gasTargetPercentage,
		"self":                      self,
		"nodes":                     nodes,
		"miners":                    admin.miners(),
		"etcd":                      admin.etcdInfo(),
		"maxIdle":                   params.MaxIdleBlockInterval,
		"defaultBriocheBlockReward": defaultBriocheBlockReward,
	}
	return info
}

func getMinerStatus() *wemixapi.WemixMinerStatus {
	if admin == nil || admin.self == nil {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	header, err := admin.cli.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil
	}
	height := header.Number.Int64()

	_, _, nodes := admin.getMinerNodes(height+1, false)
	miningPeers := admin.toMiningPeers(nodes)

	admin.lock.Lock()
	defer admin.lock.Unlock()

	return &wemixapi.WemixMinerStatus{
		NodeName:          admin.self.Name,
		Enode:             admin.self.Enode,
		Id:                admin.self.Id,
		Addr:              fmt.Sprintf("%s:%d", admin.self.Ip, admin.self.Port),
		Status:            "up",
		Miner:             admin.self.Miner,
		MiningPeers:       miningPeers,
		LatestBlockHeight: header.Number,
		LatestBlockHash:   header.Hash(),
		RttMs:             big0,
	}
}

// rttFromFeed builds the miner entry for a status delivered on
// minerStatusFeed, stamping the measured round-trip time in milliseconds.
// minerStatusFeed.Send hands the same *WemixMinerStatus to every subscriber,
// so the entry must be a copy: mutating the delivered value races
// handleMinerStatusUpdate, which clones the same pointer concurrently.
// It returns nil for a nil status.
func rttFromFeed(status *wemixapi.WemixMinerStatus, startNano int64) *wemixapi.WemixMinerStatus {
	if status == nil {
		return nil
	}
	status = status.Clone()
	status.RttMs = big.NewInt((time.Now().UnixNano() - startNano) / 1000000)
	return status
}

// Returns the array of peer status
// 'id' could be null, a name, node id (public key) or ip address of a miner
func getMiners(id string, timeout int) []*wemixapi.WemixMinerStatus {
	if admin == nil {
		return nil
	}

	if timeout <= 0 {
		timeout = 5
	} else if timeout > 60 {
		timeout = 60
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := admin.getNodes()

	var node *wemixNode
	for _, n := range nodes {
		if strings.EqualFold(n.Name, id) || strings.EqualFold(n.Id, id) || strings.EqualFold(n.Ip, id) {
			node = n
			break
		}
	}

	getDownStatus := func(node *wemixNode) *wemixapi.WemixMinerStatus {
		return &wemixapi.WemixMinerStatus{
			NodeName: node.Name,
			Enode:    node.Enode,
			Id:       node.Id,
			Addr:     fmt.Sprintf("%s:%d", node.Ip, node.Port),
			Status:   "down",
			RttMs:    big0,
		}
	}

	var miners []*wemixapi.WemixMinerStatus
	var err error
	ch := make(chan *wemixapi.WemixMinerStatus, len(nodes)*2+1)
	sub := wemixapi.SubscribeToMinerStatus(ch)
	defer func() {
		sub.Unsubscribe()
		close(ch)
	}()

	startTime := time.Now().UnixNano()
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	peers := map[string]*wemixNode{}
	count := 0

	if node != nil {
		if admin.self != nil && admin.self.Id == node.Id {
			miners = append(miners, getMinerStatus())
			return miners
		} else if !admin.isPeerUp(node.Id) {
			miners = append(miners, getDownStatus(node))
			return miners
		}

		err = admin.rpcCli.CallContext(ctx, nil, "admin_requestMinerStatus", &node.Id)
		if err != nil {
			log.Error("RequestMinerStatus Failed", "id", node.Id, "error", err)
			status := getDownStatus(node)
			status.RttMs = big.NewInt((time.Now().UnixNano() - startTime) / 1000000)
			miners = append(miners, status)
		} else {
			peers[node.Name] = node
			count++
		}
	} else {
		for _, n := range nodes {
			if admin.self != nil && admin.self.Id == n.Id {
				miners = append(miners, getMinerStatus())
				continue
			} else if !admin.isPeerUp(n.Id) {
				miners = append(miners, getDownStatus(n))
				continue
			}

			err = admin.rpcCli.CallContext(ctx, nil, "admin_requestMinerStatus", n.Id)
			if err != nil {
				status := getDownStatus(n)
				status.RttMs = big.NewInt((time.Now().UnixNano() - startTime) / 1000000)
				miners = append(miners, status)
				log.Error("RequestMinerStatus Failed", "id", n.Id, "error", err)
			} else {
				peers[n.Name] = n
				count++
			}
		}
	}

	done := false
	if count == 0 {
		done = true
	}
	for {
		if done {
			break
		}
		select {
		case status := <-ch:
			if done {
				continue
			}
			if n, exists := peers[status.NodeName]; exists && n != nil {
				miners = append(miners, rttFromFeed(status, startTime))
				peers[status.NodeName] = nil
				count--
				if count <= 0 {
					done = true
				}
			}
		case <-timer.C:
			done = true
		}
	}

	for _, n := range peers {
		if n != nil {
			status := getDownStatus(n)
			status.RttMs = big.NewInt((time.Now().UnixNano() - startTime) / 1000000)
			miners = append(miners, status)
		}
	}

	if len(miners) > 1 {
		sort.Slice(miners, func(i, j int) bool {
			return miners[i].NodeName < miners[j].NodeName
		})
	}
	return miners
}

func (ma *wemixAdmin) getTxPoolStatus() (pending, queued uint, err error) {
	var data map[string]hexutil.Uint

	ctx, cancel := context.WithCancel(context.Background())
	err = ma.rpcCli.CallContext(ctx, &data, "txpool_status")
	cancel()

	if err != nil {
		return
	}
	p, b1 := data["pending"]
	q, b2 := data["queued"]
	if !b1 || !b2 {
		err = fmt.Errorf("invalid Data")
	} else {
		pending = uint(p)
		queued = uint(q)
	}

	return
}

func requirePendingTxs() bool {
	p, _, e := admin.getTxPoolStatus()
	if e != nil {
		return false
	}
	return p == 0
}

// checks
//  1. fees total and per governance accounts are accurate
//  2. sum(rewards) == fees + block reward
//  3. rewards distribution is correct
//  4. reward members, reward pool and maintenance account are correct
//  5. balances of governance accounts are accurate.
//     Note that it doesn't take account of internal transactions,
//     so balance checks won't be accurate if there are contract transactions.
func verifyBlockRewards(height *big.Int) interface{} {
	type result struct {
		Status bool `json:"status"`
		// txs counts: total, contract calls and simple ether transfers
		Txs         int `json:"txs"` // # of txs
		ContractTxs int `json:"contractTxs"`
		SimpleTxs   int `json:"simpleTxs"`
		// this will be 0 for now
		BlockReward *big.Int `json:"blockReward"`
		// fees: total and per accounts in governance contract
		Fees map[string]*big.Int `json:"fees"`
		// error and messsages if any
		Error   string `json:"error"`
		Message string `json:"message"`
	}

	r := &result{
		Status: false,
		Error:  "Not initialized",
	}

	if admin == nil {
		return r
	}

	return r
}

func NodeNameForPeerID(id string) (string, bool) {
	if admin == nil {
		return "", false
	}
	admin.lock.Lock()
	defer admin.lock.Unlock()
	if n, ok := admin.nodes[id]; ok {
		return n.Name, true
	}
	return "", false
}

func init() {
	wemixminer.AmPartnerFunc = AmPartner
	wemixminer.IsPartnerFunc = IsPartner
	wemixminer.AmHubFunc = AmHub
	wemixminer.SuggestGasPriceFunc = suggestGasPrice
	wemixminer.GetCoinbaseFunc = getCoinbase
	wemixminer.SignBlockFunc = signBlock
	wemixminer.VerifyBlockSigFunc = verifyBlockSig
	wemixminer.RequirePendingTxsFunc = requirePendingTxs
	wemixminer.VerifyBlockRewardsFunc = verifyBlockRewards
	wemixminer.GetBlockBuildParametersFunc = getBlockBuildParameters
	wemixminer.AcquireMiningTokenFunc = acquireMiningToken
	wemixminer.ReleaseMiningTokenFunc = releaseMiningToken
	wemixminer.HasMiningTokenFunc = hasMiningToken
	wemixminer.AbandonMiningTokenFunc = abandonMiningToken
	wemixminer.NodeNameForPeerIDFunc = NodeNameForPeerID

	wemixrewards.CalculateRewardsFunc = calculateRewards

	wemixapi.Info = Info
	wemixapi.GetMiners = getMiners
	wemixapi.GetMinerStatus = getMinerStatus
	wemixapi.EtcdInit = EtcdInit
	wemixapi.EtcdAddMember = EtcdAddMember
	wemixapi.EtcdRemoveMember = EtcdRemoveMember
	wemixapi.EtcdJoin = EtcdJoin
	wemixapi.EtcdMoveLeader = EtcdMoveLeader
	wemixapi.EtcdGetWork = EtcdGetWork
	wemixapi.EtcdDeleteWork = EtcdDeleteWork
	wemixapi.EtcdGet = EtcdGet
	wemixapi.EtcdPut = EtcdPut
	wemixapi.EtcdDelete = EtcdDelete

	// handle testnet block 94 rewards
	if err := json.Unmarshal([]byte(testnetBlock94RewardsString), &testnetBlock94Rewards); err != nil {
		panic("failed to unmarshal testnet block 94 rewards")
	}

	// handle mining peers' status update
	go handleMinerStatusUpdate()
}

/* EOF */

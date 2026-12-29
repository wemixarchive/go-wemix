// Copyright 2018-2022 The go-metadium / go-wemix Authors

package miner

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
)

var (
	ErrNotInitialized = errors.New("not initialized")

	// ErrStateUnavailable reports that this node does not hold the block or the
	// state a governance lookup reads. It says nothing about the block being
	// checked: the check is undecided and has to run again once the state is there.
	ErrStateUnavailable = errors.New("governance state unavailable")

	AmPartnerFunc               func() bool
	IsPartnerFunc               func(string) bool
	AmHubFunc                   func(string) int
	GetCoinbaseFunc             func(height *big.Int, parentHash common.Hash) (coinbase common.Address, err error)
	SignBlockFunc               func(height *big.Int, parentHash, hash common.Hash) (coinbase common.Address, sig []byte, err error)
	VerifyBlockSigFunc          func(height *big.Int, parentHash common.Hash, coinbase common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error)
	RequirePendingTxsFunc       func() bool
	VerifyBlockRewardsFunc      func(height *big.Int) interface{}
	SuggestGasPriceFunc         func() *big.Int
	GetBlockBuildParametersFunc func(height *big.Int, hash common.Hash) (blockInterval int64, maxBaseFee, gasLimit *big.Int, baseFeeMaxChangeRate, gasTargetPercentage int64, err error)
	AcquireMiningTokenFunc      func(height *big.Int, parentHash common.Hash) (bool, error)
	ReleaseMiningTokenFunc      func(height *big.Int, hash, parentHash common.Hash) error
	HasMiningTokenFunc          func() bool
	AbandonMiningTokenFunc      func() error
	NodeNameForPeerIDFunc       func(id string) (string, bool)
)

func IsPartner(id string) bool {
	if IsPartnerFunc == nil {
		return false
	} else {
		return IsPartnerFunc(id)
	}
}

func AmPartner() bool {
	if AmPartnerFunc == nil {
		return false
	} else {
		return AmPartnerFunc()
	}
}

func AmHub(id string) int {
	if AmHubFunc == nil {
		return -1
	} else {
		return AmHubFunc(id)
	}
}

func AcquireMiningToken(height *big.Int, parentHash common.Hash) (bool, error) {
	if AcquireMiningTokenFunc == nil {
		return false, ErrNotInitialized
	}
	return AcquireMiningTokenFunc(height, parentHash)
}

func ReleaseMiningToken(height *big.Int, hash, parentHash common.Hash) error {
	if ReleaseMiningTokenFunc == nil {
		return ErrNotInitialized
	}
	return ReleaseMiningTokenFunc(height, hash, parentHash)
}

// AbandonMiningToken gives back a held mining token without recording a block,
// so another miner can build the same height before the token expires.
func AbandonMiningToken() error {
	if AbandonMiningTokenFunc == nil {
		return ErrNotInitialized
	}
	return AbandonMiningTokenFunc()
}

func HasMiningToken() bool {
	if HasMiningTokenFunc == nil {
		return false
	}
	return HasMiningTokenFunc()
}

func IsPoW() bool {
	return params.ConsensusMethod == params.ConsensusPoW
}

// GetCoinbase returns the reward address of this node for the block at height
// on top of parentHash.
func GetCoinbase(height *big.Int, parentHash common.Hash) (coinbase common.Address, err error) {
	if GetCoinbaseFunc == nil {
		err = ErrNotInitialized
	} else {
		coinbase, err = GetCoinbaseFunc(height, parentHash)
	}
	return
}

// SignBlock signs hash for the block at height on top of parentHash and returns
// the reward address of this node for that block.
func SignBlock(height *big.Int, parentHash, hash common.Hash) (coinbase common.Address, sig []byte, err error) {
	if SignBlockFunc == nil {
		err = ErrNotInitialized
	} else {
		coinbase, sig, err = SignBlockFunc(height, parentHash, hash)
	}
	return
}

// VerifyBlockSig reports whether the block at height on top of parentHash is
// signed by a node that may mine it. An error means the check could not be
// decided; errors.Is(err, ErrStateUnavailable) tells that the parent's state is
// missing on this node.
func VerifyBlockSig(height *big.Int, parentHash common.Hash, coinbase common.Address, nodeId []byte, hash common.Hash, sig []byte, checkMinerLimit bool) (bool, error) {
	if VerifyBlockSigFunc == nil {
		return false, nil
	} else {
		return VerifyBlockSigFunc(height, parentHash, coinbase, nodeId, hash, sig, checkMinerLimit)
	}
}

func RequirePendingTxs() bool {
	if RequirePendingTxsFunc == nil {
		return false
	} else {
		return RequirePendingTxsFunc()
	}
}

func VerifyBlockRewards(height *big.Int) interface{} {
	if VerifyBlockRewardsFunc == nil {
		return false
	} else {
		return VerifyBlockRewardsFunc(height)
	}
}

func SuggestGasPrice() *big.Int {
	if SuggestGasPriceFunc == nil {
		return big.NewInt(100 * params.GWei)
	} else {
		return SuggestGasPriceFunc()
	}
}

// GetBlockBuildParameters returns the governance parameters for building a block
// on top of the block (height, hash). The error is ErrNotInitialized before the
// governance is set up, and wraps ErrStateUnavailable if this node does not hold
// the state after that block.
func GetBlockBuildParameters(height *big.Int, hash common.Hash) (blockInterval int64, maxBaseFee, gasLimit *big.Int, baseFeeMaxChangeRate, gasTargetPercentage int64, err error) {
	if GetBlockBuildParametersFunc == nil {
		// default values
		return 15, big.NewInt(0), big.NewInt(0), 0, 100, ErrNotInitialized
	} else {
		return GetBlockBuildParametersFunc(height, hash)
	}
}

func NodeNameForPeerID(id string) (string, bool) {
	if NodeNameForPeerIDFunc == nil {
		return "", false
	}
	return NodeNameForPeerIDFunc(id)
}

// EOF

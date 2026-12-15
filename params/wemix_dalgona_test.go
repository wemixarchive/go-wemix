package params

import (
	"encoding/json"
	"math/big"
	"testing"
)

// TestIsDalgonaGating checks that Dalgona is gated by block number and stays
// off when DalgonaBlock is nil.
func TestIsDalgonaGating(t *testing.T) {
	const forkBlock = 100
	cfg := &ChainConfig{DalgonaBlock: big.NewInt(forkBlock)}
	for _, tt := range []struct {
		num  int64
		want bool
	}{
		{0, false},
		{forkBlock - 1, false},
		{forkBlock, true},
		{forkBlock + 1, true},
	} {
		if got := cfg.IsDalgona(big.NewInt(tt.num)); got != tt.want {
			t.Errorf("IsDalgona(%d) = %v, want %v", tt.num, got, tt.want)
		}
	}

	unset := &ChainConfig{}
	if unset.IsDalgona(big.NewInt(1 << 40)) {
		t.Error("IsDalgona must be false when DalgonaBlock is nil")
	}
}

// TestDalgonaIndependentOfProvisionalWBFT checks that the Dalgona and ProvisionalWBFT
// gates do not activate each other. Only ProvisionalWBFT stops go-wemix.
func TestDalgonaIndependentOfProvisionalWBFT(t *testing.T) {
	num := big.NewInt(1 << 40)

	dalgonaOnly := &ChainConfig{DalgonaBlock: big.NewInt(0)}
	if dalgonaOnly.IsProvisionalWBFT(num) {
		t.Error("DalgonaBlock must not activate ProvisionalWBFT")
	}
	wbftOnly := &ChainConfig{ProvisionalWBFTBlock: big.NewInt(0)}
	if wbftOnly.IsDalgona(num) {
		t.Error("ProvisionalWBFTBlock must not activate Dalgona")
	}
}

// TestDalgonaGenesisKey checks that the genesis key dalgonaBlock maps to
// DalgonaBlock and provisionalWbftBlock maps to ProvisionalWBFTBlock.
func TestDalgonaGenesisKey(t *testing.T) {
	var cfg ChainConfig
	if err := json.Unmarshal([]byte(`{"dalgonaBlock": 7, "provisionalWbftBlock": 9}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DalgonaBlock == nil || cfg.DalgonaBlock.Int64() != 7 {
		t.Errorf("DalgonaBlock = %v, want 7", cfg.DalgonaBlock)
	}
	if cfg.ProvisionalWBFTBlock == nil || cfg.ProvisionalWBFTBlock.Int64() != 9 {
		t.Errorf("ProvisionalWBFTBlock = %v, want 9", cfg.ProvisionalWBFTBlock)
	}
}

// TestDalgonaRulesPropagation checks that Rules carries the Dalgona flag.
func TestDalgonaRulesPropagation(t *testing.T) {
	const forkBlock = 10
	cfg := &ChainConfig{ChainID: big.NewInt(1), DalgonaBlock: big.NewInt(forkBlock)}
	if cfg.Rules(big.NewInt(forkBlock-1), false).IsDalgona {
		t.Error("Rules.IsDalgona must be false before the fork block")
	}
	if !cfg.Rules(big.NewInt(forkBlock), false).IsDalgona {
		t.Error("Rules.IsDalgona must be true at the fork block")
	}
}

// TestDalgonaCompatibility checks that rescheduling an already passed Dalgona
// block is reported as an incompatible config change.
func TestDalgonaCompatibility(t *testing.T) {
	stored := &ChainConfig{DalgonaBlock: big.NewInt(10)}
	moved := &ChainConfig{DalgonaBlock: big.NewInt(20)}

	if err := stored.CheckCompatible(moved, 5); err != nil {
		t.Errorf("moving a fork that has not been reached must be allowed: %v", err)
	}
	if err := stored.CheckCompatible(moved, 15); err == nil {
		t.Error("moving a fork the head has already passed must be rejected")
	}
}

// TestWemixNetworksLeaveDalgonaUnset checks that mainnet and testnet do not
// schedule Dalgona yet.
func TestWemixNetworksLeaveDalgonaUnset(t *testing.T) {
	for name, cfg := range map[string]*ChainConfig{
		"mainnet": WemixMainnetChainConfig,
		"testnet": WemixTestnetChainConfig,
	} {
		if cfg.DalgonaBlock != nil {
			t.Errorf("%s: DalgonaBlock = %v, want nil until scheduled", name, cfg.DalgonaBlock)
		}
	}
}

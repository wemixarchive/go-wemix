package params

import (
	"encoding/json"
	"math/big"
	"testing"
)

const testBriocheBlock = 100

// newBriocheTestConfig returns a config whose Brioche section is active from
// testBriocheBlock. modify may change the Brioche section before it is returned.
func newBriocheTestConfig(modify func(*BriocheConfig)) *ChainConfig {
	bc := &BriocheConfig{
		BlockReward:       big.NewInt(1000),
		FirstHalvingBlock: big.NewInt(100),
		HalvingPeriod:     big.NewInt(10),
		FinishRewardBlock: big.NewInt(100000),
		HalvingTimes:      3,
		HalvingRate:       50,
	}
	if modify != nil {
		modify(bc)
	}
	return &ChainConfig{BriocheBlock: big.NewInt(testBriocheBlock), Brioche: bc}
}

// TestBriocheConfigValueChange checks that changing any BriocheConfig value is
// reported once the head has reached the Brioche block.
func TestBriocheConfigValueChange(t *testing.T) {
	stored := newBriocheTestConfig(nil)
	for _, tt := range []struct {
		field  string
		modify func(*BriocheConfig)
	}{
		{"blockReward", func(b *BriocheConfig) { b.BlockReward = big.NewInt(1) }},
		{"firstHalvingBlock", func(b *BriocheConfig) { b.FirstHalvingBlock = big.NewInt(40000) }},
		{"halvingPeriod", func(b *BriocheConfig) { b.HalvingPeriod = big.NewInt(5000) }},
		{"finishRewardBlock", func(b *BriocheConfig) { b.FinishRewardBlock = big.NewInt(200) }},
		{"halvingTimes", func(b *BriocheConfig) { b.HalvingTimes = 1 }},
		{"halvingRate", func(b *BriocheConfig) { b.HalvingRate = 10 }},
	} {
		t.Run(tt.field, func(t *testing.T) {
			err := stored.CheckCompatible(newBriocheTestConfig(tt.modify), 50000)
			if err == nil {
				t.Fatal("changed Brioche value must be reported as incompatible")
			}
			if err.What != "Brioche config" {
				t.Errorf("What = %q, want %q", err.What, "Brioche config")
			}
			if err.RewindTo != testBriocheBlock-1 {
				t.Errorf("RewindTo = %d, want %d", err.RewindTo, testBriocheBlock-1)
			}
		})
	}
}

// TestBriocheConfigBoundary checks that values are only compared once the
// head has reached the Brioche block.
func TestBriocheConfigBoundary(t *testing.T) {
	stored := newBriocheTestConfig(nil)
	changed := newBriocheTestConfig(func(b *BriocheConfig) { b.HalvingPeriod = big.NewInt(5000) })

	if err := stored.CheckCompatible(changed, testBriocheBlock-1); err != nil {
		t.Errorf("Brioche is not active below its fork block: %v", err)
	}
	err := stored.CheckCompatible(changed, testBriocheBlock)
	if err == nil {
		t.Fatal("Brioche is active at its fork block, changed value must be reported")
	}
	if err.RewindTo != testBriocheBlock-1 {
		t.Errorf("RewindTo = %d, want %d", err.RewindTo, testBriocheBlock-1)
	}
}

// TestBriocheConfigNil checks how a missing Brioche section is compared.
func TestBriocheConfigNil(t *testing.T) {
	withValues := newBriocheTestConfig(nil)
	nilConfig := &ChainConfig{BriocheBlock: big.NewInt(testBriocheBlock)}
	emptyConfig := &ChainConfig{BriocheBlock: big.NewInt(testBriocheBlock), Brioche: new(BriocheConfig)}

	if err := nilConfig.CheckCompatible(emptyConfig, 50000); err != nil {
		t.Errorf("nil and empty Brioche config must be compatible: %v", err)
	}
	if err := emptyConfig.CheckCompatible(nilConfig, 50000); err != nil {
		t.Errorf("empty and nil Brioche config must be compatible: %v", err)
	}
	if err := nilConfig.CheckCompatible(withValues, 50000); err == nil {
		t.Error("nil Brioche config and one with values must be incompatible")
	}
	if err := withValues.CheckCompatible(nilConfig, 50000); err == nil {
		t.Error("Brioche config with values and a nil one must be incompatible")
	}
	// The default reward is the same, but the configured values are not.
	explicit := newBriocheTestConfig(func(b *BriocheConfig) { *b = BriocheConfig{BlockReward: big.NewInt(1e18)} })
	if err := emptyConfig.CheckCompatible(explicit, 50000); err == nil {
		t.Error("unset blockReward and an explicit blockReward must be incompatible")
	}
}

// TestWemixNetworksBriocheRoundTrip checks that the mainnet and testnet configs
// are compatible with themselves after the JSON round trip the database
// applies, so a healthy node is never reported as incompatible.
func TestWemixNetworksBriocheRoundTrip(t *testing.T) {
	for name, cfg := range map[string]*ChainConfig{
		"mainnet": WemixMainnetChainConfig,
		"testnet": WemixTestnetChainConfig,
	} {
		t.Run(name, func(t *testing.T) {
			enc, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var stored ChainConfig
			if err := json.Unmarshal(enc, &stored); err != nil {
				t.Fatal(err)
			}
			head := cfg.Brioche.FinishRewardBlock.Uint64() + 1
			if err := stored.CheckCompatible(cfg, head); err != nil {
				t.Errorf("stored config must be compatible with the hardcoded one: %v", err)
			}
			if err := cfg.CheckCompatible(&stored, head); err != nil {
				t.Errorf("hardcoded config must be compatible with the stored one: %v", err)
			}
		})
	}
}

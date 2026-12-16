// Copyright 2017 The go-ethereum Authors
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

package core

import (
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/davecgh/go-spew/spew"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

func TestInvalidCliqueConfig(t *testing.T) {
	block := DefaultGoerliGenesisBlock()
	block.ExtraData = []byte{}
	if _, err := block.Commit(nil); err == nil {
		t.Fatal("Expected error on invalid clique config")
	}
}

func TestSetupGenesis(t *testing.T) {
	var (
		customghash = common.HexToHash("0x89c99d90b79719238d2645c7642f2c9295246e80775b38cfd162b696817fbd50")
		customg     = Genesis{
			Config: &params.ChainConfig{HomesteadBlock: big.NewInt(3)},
			Alloc: GenesisAlloc{
				{1}: {Balance: big.NewInt(1), Storage: map[common.Hash]common.Hash{{1}: {1}}},
			},
		}
		oldcustomg = customg
	)
	oldcustomg.Config = &params.ChainConfig{HomesteadBlock: big.NewInt(2)}
	tests := []struct {
		name       string
		fn         func(ethdb.Database) (*params.ChainConfig, common.Hash, error)
		wantConfig *params.ChainConfig
		wantHash   common.Hash
		wantErr    error
	}{
		{
			name: "genesis without ChainConfig",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				return SetupGenesisBlock(db, new(Genesis))
			},
			wantErr:    errGenesisNoConfig,
			wantConfig: params.AllEthashProtocolChanges,
		},
		{
			name: "no block in DB, genesis == nil",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				return SetupGenesisBlock(db, nil)
			},
			wantHash:   params.MainnetGenesisHash,
			wantConfig: params.MainnetChainConfig,
		},
		{
			name: "mainnet block in DB, genesis == nil",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				DefaultGenesisBlock().MustCommit(db)
				return SetupGenesisBlock(db, nil)
			},
			wantHash:   params.MainnetGenesisHash,
			wantConfig: params.MainnetChainConfig,
		},
		{
			name: "custom block in DB, genesis == nil",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				customg.MustCommit(db)
				return SetupGenesisBlock(db, nil)
			},
			wantHash:   customghash,
			wantConfig: customg.Config,
		},
		{
			name: "custom block in DB, genesis == ropsten",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				customg.MustCommit(db)
				return SetupGenesisBlock(db, DefaultRopstenGenesisBlock())
			},
			wantErr:    &GenesisMismatchError{Stored: customghash, New: params.RopstenGenesisHash},
			wantHash:   params.RopstenGenesisHash,
			wantConfig: params.RopstenChainConfig,
		},
		{
			name: "compatible config in DB",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				oldcustomg.MustCommit(db)
				return SetupGenesisBlock(db, &customg)
			},
			wantHash:   customghash,
			wantConfig: customg.Config,
		},
		{
			name: "incompatible config in DB",
			fn: func(db ethdb.Database) (*params.ChainConfig, common.Hash, error) {
				// Commit the 'old' genesis block with Homestead transition at #2.
				// Advance to block #4, past the homestead transition block of customg.
				genesis := oldcustomg.MustCommit(db)

				bc, _ := NewBlockChain(db, nil, oldcustomg.Config, ethash.NewFullFaker(), vm.Config{}, nil, nil)
				defer bc.Stop()

				blocks, _ := GenerateChain(oldcustomg.Config, genesis, ethash.NewFaker(), db, 4, nil)
				bc.InsertChain(blocks)
				bc.CurrentBlock()
				// This should return a compatibility error.
				return SetupGenesisBlock(db, &customg)
			},
			wantHash:   customghash,
			wantConfig: customg.Config,
			wantErr: &params.ConfigCompatError{
				What:         "Homestead fork block",
				StoredConfig: big.NewInt(2),
				NewConfig:    big.NewInt(3),
				RewindTo:     1,
			},
		},
	}

	for _, test := range tests {
		db := rawdb.NewMemoryDatabase()
		config, hash, err := test.fn(db)
		// Check the return values.
		if !reflect.DeepEqual(err, test.wantErr) {
			spew := spew.ConfigState{DisablePointerAddresses: true, DisableCapacities: true}
			t.Errorf("%s: returned error %#v, want %#v", test.name, spew.NewFormatter(err), spew.NewFormatter(test.wantErr))
		}
		if !reflect.DeepEqual(config, test.wantConfig) {
			t.Errorf("%s:\nreturned %v\nwant     %v", test.name, config, test.wantConfig)
		}
		if hash != test.wantHash {
			t.Errorf("%s: returned hash %s, want %s", test.name, hash.Hex(), test.wantHash.Hex())
		} else if err == nil {
			// Check database content.
			stored := rawdb.ReadBlock(db, test.wantHash, 0)
			if stored.Hash() != test.wantHash {
				t.Errorf("%s: block in DB has hash %s, want %s", test.name, stored.Hash(), test.wantHash)
			}
		}
	}
}

// TestGenesisHashes checks the congruity of default genesis data to
// corresponding hardcoded genesis hash values.
func TestGenesisHashes(t *testing.T) {
	for i, c := range []struct {
		genesis *Genesis
		want    common.Hash
	}{
		{DefaultGenesisBlock(), params.MainnetGenesisHash},
		{DefaultGoerliGenesisBlock(), params.GoerliGenesisHash},
		{DefaultRopstenGenesisBlock(), params.RopstenGenesisHash},
		{DefaultRinkebyGenesisBlock(), params.RinkebyGenesisHash},
		{DefaultSepoliaGenesisBlock(), params.SepoliaGenesisHash},
	} {
		// Test via MustCommit
		if have := c.genesis.MustCommit(rawdb.NewMemoryDatabase()).Hash(); have != c.want {
			t.Errorf("case: %d a), want: %s, got: %s", i, c.want.Hex(), have.Hex())
		}
		// Test via ToBlock
		if have := c.genesis.ToBlock(nil).Hash(); have != c.want {
			t.Errorf("case: %d a), want: %s, got: %s", i, c.want.Hex(), have.Hex())
		}
	}
}

func TestGenesis_Commit(t *testing.T) {
	genesis := &Genesis{
		BaseFee: big.NewInt(params.InitialBaseFee),
		Config:  params.TestChainConfig,
		// difficulty is nil
	}

	db := rawdb.NewMemoryDatabase()
	genesisBlock, err := genesis.Commit(db)
	if err != nil {
		t.Fatal(err)
	}

	if genesis.Difficulty != nil {
		t.Fatalf("assumption wrong")
	}

	// This value should have been set as default in the ToBlock method.
	if genesisBlock.Difficulty().Cmp(params.GenesisDifficulty) != 0 {
		t.Errorf("assumption wrong: want: %d, got: %v", params.GenesisDifficulty, genesisBlock.Difficulty())
	}

	// Expect the stored total difficulty to be the difficulty of the genesis block.
	stored := rawdb.ReadTd(db, genesisBlock.Hash(), genesisBlock.NumberU64())

	if stored.Cmp(genesisBlock.Difficulty()) != 0 {
		t.Errorf("inequal difficulty; stored: %v, genesisBlock: %v", stored, genesisBlock.Difficulty())
	}
}

func TestReadWriteGenesisAlloc(t *testing.T) {
	var (
		db    = rawdb.NewMemoryDatabase()
		alloc = &GenesisAlloc{
			{1}: {Balance: big.NewInt(1), Storage: map[common.Hash]common.Hash{{1}: {1}}},
			{2}: {Balance: big.NewInt(2), Storage: map[common.Hash]common.Hash{{2}: {2}}},
		}
		hash = common.HexToHash("0xdeadbeef")
	)
	alloc.write(db, hash)

	var reload GenesisAlloc
	err := reload.UnmarshalJSON(rawdb.ReadGenesisState(db, hash))
	if err != nil {
		t.Fatalf("Failed to load genesis state %v", err)
	}
	if len(reload) != len(*alloc) {
		t.Fatal("Unexpected genesis allocation")
	}
	for addr, account := range reload {
		want, ok := (*alloc)[addr]
		if !ok {
			t.Fatal("Account is not found")
		}
		if !reflect.DeepEqual(want, account) {
			t.Fatal("Unexpected account")
		}
	}
}

// briocheTestGenesis returns a custom genesis whose Brioche halving period is
// period. A nil period leaves the halving period unset.
func briocheTestGenesis(period *big.Int) *Genesis {
	return &Genesis{
		Config: &params.ChainConfig{
			ChainID:      big.NewInt(1),
			LondonBlock:  big.NewInt(0),
			BriocheBlock: big.NewInt(0),
			Brioche: &params.BriocheConfig{
				FirstHalvingBlock: big.NewInt(0),
				HalvingPeriod:     period,
				HalvingTimes:      3,
				HalvingRate:       50,
			},
		},
		BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc:   GenesisAlloc{{1}: {Balance: big.NewInt(1)}},
	}
}

func TestGenesisCommitBriocheValidation(t *testing.T) {
	tests := []struct {
		name    string
		genesis *Genesis
		wantErr bool
	}{
		{name: "positive period", genesis: briocheTestGenesis(big.NewInt(10))},
		{name: "nil period", genesis: briocheTestGenesis(nil)},
		{name: "zero period", genesis: briocheTestGenesis(big.NewInt(0)), wantErr: true},
		{name: "negative period", genesis: briocheTestGenesis(big.NewInt(-1)), wantErr: true},
		{
			name: "negative block reward",
			genesis: func() *Genesis {
				g := briocheTestGenesis(big.NewInt(10))
				g.Config.Brioche.BlockReward = big.NewInt(-1)
				return g
			}(),
			wantErr: true,
		},
		{
			name: "nil brioche config",
			genesis: func() *Genesis {
				g := briocheTestGenesis(nil)
				g.Config.Brioche = nil
				return g
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.genesis.Commit(rawdb.NewMemoryDatabase())
			if (err != nil) != tt.wantErr {
				t.Fatalf("Commit() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSetupGenesisBriocheValidation(t *testing.T) {
	t.Run("empty database rejects invalid genesis", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		_, _, err := SetupGenesisBlock(db, briocheTestGenesis(big.NewInt(0)))
		if err == nil {
			t.Fatal("expected error for zero halving period")
		}
		if hash := rawdb.ReadCanonicalHash(db, 0); hash != (common.Hash{}) {
			t.Errorf("genesis block was written despite the error: %x", hash)
		}
	})

	t.Run("restart with invalid genesis", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		if _, _, err := SetupGenesisBlock(db, briocheTestGenesis(big.NewInt(10))); err != nil {
			t.Fatal(err)
		}
		_, _, err := SetupGenesisBlock(db, briocheTestGenesis(big.NewInt(0)))
		if err == nil {
			t.Fatal("expected error for zero halving period")
		}
		var compatErr *params.ConfigCompatError
		if errors.As(err, &compatErr) {
			t.Errorf("error must not be a ConfigCompatError, which eth.New ignores: %v", err)
		}
	})

	// Without a genesis, a private network runs with the config stored in the
	// database. It has to be validated even though the config chosen before
	// the swap (AllEthashProtocolChanges) has no halving parameters.
	t.Run("restart without genesis uses stored config", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			period  *big.Int
			wantErr bool
		}{
			{name: "valid stored config", period: big.NewInt(10)},
			{name: "zero period in stored config", period: big.NewInt(0), wantErr: true},
			{name: "negative period in stored config", period: big.NewInt(-1), wantErr: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				db := rawdb.NewMemoryDatabase()
				block, err := briocheTestGenesis(big.NewInt(10)).Commit(db)
				if err != nil {
					t.Fatal(err)
				}
				// Store the config directly, as a node that ran an unchecked
				// build would have done.
				rawdb.WriteChainConfig(db, block.Hash(), briocheTestGenesis(tt.period).Config)

				_, _, err = SetupGenesisBlock(db, nil)
				if (err != nil) != tt.wantErr {
					t.Fatalf("SetupGenesisBlock() error = %v, wantErr %v", err, tt.wantErr)
				}
				if tt.wantErr {
					var compatErr *params.ConfigCompatError
					if errors.As(err, &compatErr) {
						t.Errorf("error must not be a ConfigCompatError, which eth.New ignores: %v", err)
					}
				}
			})
		}
	})

	// DefaultGenesisBlock returns the Ethereum mainnet genesis unless the
	// consensus method is not PoW, so the Wemix networks are only built here
	// with SPoA. The genesis hashes are checked to make sure the subtests run
	// against the Wemix networks and not another network.
	t.Run("wemix networks", func(t *testing.T) {
		oldMethod := params.ConsensusMethod
		params.ConsensusMethod = params.ConsensusETCD
		t.Cleanup(func() { params.ConsensusMethod = oldMethod })

		networks := []struct {
			name        string
			genesis     *Genesis
			genesisHash common.Hash
			config      *params.ChainConfig // config in the binary
			// usesBinaryConfig is true if a restart without genesis uses
			// config instead of the config stored in the database. The
			// condition is in SetupGenesisBlockWithOverride: only the
			// Ethereum and Wemix mainnet genesis hashes are excluded from
			// using the stored config.
			usesBinaryConfig bool
		}{
			{
				name:             "mainnet",
				genesis:          DefaultGenesisBlock(),
				genesisHash:      params.WemixMainnetGenesisHash,
				config:           params.WemixMainnetChainConfig,
				usesBinaryConfig: true,
			},
			{
				name:             "testnet",
				genesis:          DefaultTestnetGenesisBlock(),
				genesisHash:      params.WemixTestnetGenesisHash,
				config:           params.WemixTestnetChainConfig,
				usesBinaryConfig: false,
			},
		}
		for _, n := range networks {
			if hash := n.genesis.ToBlock(nil).Hash(); hash != n.genesisHash {
				t.Fatalf("%s: default genesis hash = %x, want %x", n.name, hash, n.genesisHash)
			}
		}

		t.Run("start and restart", func(t *testing.T) {
			for _, n := range networks {
				db := rawdb.NewMemoryDatabase()
				if _, _, err := SetupGenesisBlock(db, n.genesis); err != nil {
					t.Errorf("%s: first start: %v", n.name, err)
				}
				if _, _, err := SetupGenesisBlock(db, nil); err != nil {
					t.Errorf("%s: restart: %v", n.name, err)
				}
			}
		})

		// A restart without genesis ignores the stored config for the Wemix
		// mainnet hash and replaces it with the one in the binary. For the
		// testnet hash it uses the stored config, so a zero halving period in
		// the database must be rejected there.
		t.Run("restart with zero halving period in stored config", func(t *testing.T) {
			for _, n := range networks {
				db := rawdb.NewMemoryDatabase()
				_, hash, err := SetupGenesisBlock(db, n.genesis)
				if err != nil {
					t.Fatalf("%s: first start: %v", n.name, err)
				}
				stored := *n.config
				brioche := *stored.Brioche
				brioche.HalvingPeriod = big.NewInt(0)
				stored.Brioche = &brioche
				rawdb.WriteChainConfig(db, hash, &stored)

				cfg, _, err := SetupGenesisBlock(db, nil)
				if n.usesBinaryConfig {
					if err != nil {
						t.Errorf("%s: restart: %v", n.name, err)
						continue
					}
					want := n.config.Brioche.HalvingPeriod
					if cfg.Brioche.HalvingPeriod.Cmp(want) != 0 {
						t.Errorf("%s: halving period in use = %v, want %v", n.name, cfg.Brioche.HalvingPeriod, want)
					}
					if got := rawdb.ReadChainConfig(db, hash).Brioche.HalvingPeriod; got.Cmp(want) != 0 {
						t.Errorf("%s: halving period in database = %v, want %v", n.name, got, want)
					}
					continue
				}
				if err == nil {
					t.Errorf("%s: restart with zero halving period in stored config succeeded", n.name)
				}
				var compatErr *params.ConfigCompatError
				if errors.As(err, &compatErr) {
					t.Errorf("%s: error must not be a ConfigCompatError, which eth.New ignores: %v", n.name, err)
				}
			}
		})
	})
}

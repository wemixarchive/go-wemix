package core

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

// setTestHead makes the database report a head header with the given number.
// SetupGenesisBlock only reads the head number, so no block body is needed.
func setTestHead(db ethdb.Database, number uint64) {
	h := &types.Header{Number: new(big.Int).SetUint64(number), Difficulty: big.NewInt(1)}
	rawdb.WriteHeader(db, h)
	rawdb.WriteHeadHeaderHash(db, h.Hash())
}

// setStoredBrioche replaces the Brioche section of the stored chain config.
func setStoredBrioche(t *testing.T, db ethdb.Database, ghash common.Hash, modify func(*params.BriocheConfig)) {
	t.Helper()
	stored := rawdb.ReadChainConfig(db, ghash)
	if stored == nil || stored.Brioche == nil {
		t.Fatal("stored chain config has no Brioche section")
	}
	cfg := *stored
	bc := *stored.Brioche
	modify(&bc)
	cfg.Brioche = &bc
	rawdb.WriteChainConfig(db, ghash, &cfg)
}

func wemixMainnetTestGenesis(t *testing.T) *Genesis {
	t.Helper()
	g := new(Genesis)
	if err := json.NewDecoder(strings.NewReader(wemixMainnetGenesisJson)).Decode(g); err != nil {
		t.Fatal(err)
	}
	return g
}

func wemixTestnetTestGenesis(t *testing.T) *Genesis {
	t.Helper()
	g := new(Genesis)
	if err := json.NewDecoder(strings.NewReader(wemixTestnetGenesisJson)).Decode(g); err != nil {
		t.Fatal(err)
	}
	return g
}

// TestSetupGenesisBrioche checks, on the WEMIX networks, how a stored Brioche
// value that differs from the hardcoded one is handled at startup.
func TestSetupGenesisBrioche(t *testing.T) {
	for _, network := range []struct {
		name         string
		genesis      func(*testing.T) *Genesis
		genesisHash  common.Hash
		briocheBlock uint64
	}{
		{"mainnet", wemixMainnetTestGenesis, params.WemixMainnetGenesisHash, 53_525_500},
		{"testnet", wemixTestnetTestGenesis, params.WemixTestnetGenesisHash, 59_414_700},
	} {
		network := network
		const wrongPeriod = 1000

		// newDB returns a database holding the network genesis, with a wrong
		// halvingPeriod in the stored config if requested, and the given head number.
		newDB := func(t *testing.T, head uint64, wrong bool) ethdb.Database {
			t.Helper()
			db := rawdb.NewMemoryDatabase()
			g := network.genesis(t)
			block, err := g.Commit(db)
			if err != nil {
				t.Fatal(err)
			}
			if block.Hash() != network.genesisHash {
				t.Fatalf("genesis hash %s, want %s", block.Hash(), network.genesisHash)
			}
			// The first start with the genesis stores the hardcoded config.
			if _, _, err := SetupGenesisBlock(db, g); err != nil {
				t.Fatal(err)
			}
			if wrong {
				setStoredBrioche(t, db, block.Hash(), func(bc *params.BriocheConfig) {
					bc.HalvingPeriod = big.NewInt(wrongPeriod)
				})
			}
			setTestHead(db, head)
			return db
		}
		storedPeriod := func(db ethdb.Database) *big.Int {
			return rawdb.ReadChainConfig(db, network.genesisHash).Brioche.HalvingPeriod
		}

		t.Run(network.name+"/unchanged value", func(t *testing.T) {
			db := newDB(t, network.briocheBlock+1000, false)
			if _, _, err := SetupGenesisBlock(db, network.genesis(t)); err != nil {
				t.Errorf("unchanged config must be accepted: %v", err)
			}
		})
		t.Run(network.name+"/changed value past the Brioche block", func(t *testing.T) {
			db := newDB(t, network.briocheBlock+1000, true)
			_, _, err := SetupGenesisBlock(db, network.genesis(t))
			compat, ok := err.(*params.ConfigCompatError)
			if !ok {
				t.Fatalf("got %v, want *params.ConfigCompatError", err)
			}
			if compat.What != "Brioche config" {
				t.Errorf("What = %q", compat.What)
			}
			if compat.RewindTo != network.briocheBlock-1 {
				t.Errorf("RewindTo = %d, want %d", compat.RewindTo, network.briocheBlock-1)
			}
			if got := storedPeriod(db); got.Cmp(big.NewInt(wrongPeriod)) != 0 {
				t.Errorf("stored config must not be overwritten before the rewind, halvingPeriod = %v", got)
			}
		})
	}
}

// TestSetupGenesisBriocheCustomNetwork checks the changed genesis case of a
// private network: the genesis hash does not cover the chain config.
func TestSetupGenesisBriocheCustomNetwork(t *testing.T) {
	newGenesis := func(briocheBlock int64, period int64) *Genesis {
		return &Genesis{
			Config: &params.ChainConfig{
				BriocheBlock: big.NewInt(briocheBlock),
				Brioche: &params.BriocheConfig{
					BlockReward:       big.NewInt(1e18),
					FirstHalvingBlock: big.NewInt(100),
					HalvingPeriod:     big.NewInt(period),
					HalvingTimes:      3,
					HalvingRate:       50,
				},
			},
			Alloc: GenesisAlloc{{1}: {Balance: big.NewInt(1)}},
		}
	}

	t.Run("changed value after the Brioche block", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		newGenesis(100, 10).MustCommit(db)
		setTestHead(db, 200)

		_, _, err := SetupGenesisBlock(db, newGenesis(100, 5000))
		compat, ok := err.(*params.ConfigCompatError)
		if !ok {
			t.Fatalf("got %v, want *params.ConfigCompatError", err)
		}
		if compat.RewindTo != 99 {
			t.Errorf("RewindTo = %d, want 99", compat.RewindTo)
		}
	})
	// A Brioche block of 0 gives a rewind target of 0, which SetupGenesisBlock
	// does not act on, so the changed value is written without an error.
	t.Run("Brioche active from genesis", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		g := newGenesis(0, 10)
		block := g.MustCommit(db)
		setTestHead(db, 200)

		if _, _, err := SetupGenesisBlock(db, newGenesis(0, 5000)); err != nil {
			t.Errorf("rewinding to genesis is not reported: %v", err)
		}
		if got := rawdb.ReadChainConfig(db, block.Hash()).Brioche.HalvingPeriod; got.Cmp(big.NewInt(5000)) != 0 {
			t.Errorf("halvingPeriod = %v, want 5000", got)
		}
	})
}

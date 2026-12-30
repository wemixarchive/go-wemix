// block_fetcher_wemix_test.go

package fetcher

import (
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
)

// relayEvents runs one propagated block through a fetcher whose header check
// returns verifyErr. It reports whether the block was imported, how often it was
// relayed (fully or by hash) and whether the sending peer was dropped.
func relayEvents(t *testing.T, verifyErr error) (imported bool, relays int, dropped bool) {
	t.Helper()
	hashes, blocks := makeChain(1, 0, genesis)
	block := blocks[hashes[0]]

	tester := newTester(false)
	defer tester.fetcher.Stop()
	relayed := make(chan bool, 2)
	tester.fetcher.verifyHeader = func(*types.Header) error { return verifyErr }
	tester.fetcher.broadcastBlock = func(_ *types.Block, propagate bool) { relayed <- propagate }
	done := make(chan *types.Block, 1)
	tester.fetcher.importedHook = func(_ *types.Header, b *types.Block) { done <- b }

	if err := tester.fetcher.Enqueue("peer", block); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		imported = true
	case <-time.After(time.Second):
	}
	// The relays run on their own goroutines; give them time to arrive.
	for timeout := time.After(200 * time.Millisecond); ; {
		select {
		case <-relayed:
			relays++
			continue
		case <-timeout:
		}
		break
	}
	tester.lock.RLock()
	dropped = tester.drops["peer"]
	tester.lock.RUnlock()
	return imported, relays, dropped
}

// A block whose header rules this node could not decide is imported, which
// decides them, but it is not relayed, and its sender is not dropped.
func TestUndecidedBlockIsNotRelayed(t *testing.T) {
	undecided := fmt.Errorf("%w: missing block", consensus.ErrUndecidedHeader)
	if imported, relays, dropped := relayEvents(t, undecided); !imported || relays != 0 || dropped {
		t.Errorf("undecided header: imported %v, relayed %d times, peer dropped %v; want true, 0, false", imported, relays, dropped)
	}
	// A verified block is propagated and announced, as before.
	if imported, relays, dropped := relayEvents(t, nil); !imported || relays != 2 || dropped {
		t.Errorf("valid header: imported %v, relayed %d times, peer dropped %v; want true, 2, false", imported, relays, dropped)
	}
	// An invalid header still drops the peer without an import.
	if imported, relays, dropped := relayEvents(t, consensus.ErrUnauthorized); imported || relays != 0 || !dropped {
		t.Errorf("invalid header: imported %v, relayed %d times, peer dropped %v; want false, 0, true", imported, relays, dropped)
	}
}

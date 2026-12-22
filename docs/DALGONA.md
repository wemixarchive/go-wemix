# Dalgona Hard Fork

Dalgona is a go-wemix hard fork. It bundles independent fixes that take effect
at the same block. This document describes how the fork is activated and what
each change does.

## Changes

| Change | Area | Summary |
|--------|------|---------|
| [SPoA timestamp lower bound](#spoa-timestamp-lower-bound) | Header verification | SPoA rejects a block whose timestamp is older than its parent's |
| [Reward parameters from parent state](#reward-parameters-from-parent-state) | Block rewards | Governance reward parameters are read from the parent block state instead of via RPC |

## Activation

The fork is gated by block number, like the other go-wemix forks. The fork
block is `ChainConfig.DalgonaBlock`, `dalgonaBlock` in a genesis `config`:

```json
{
  "config": {
    "dalgonaBlock": 1000000
  }
}
```

- `nil` (absent): the fork never activates and every change below stays off.
- `0`: the chain starts on Dalgona.
- `N`: blocks `N` and later use the Dalgona rules.

A change is applied to the block being verified, so the fork block itself is
the first block it applies to. Its parent, block `N-1`, was already accepted
under the old rules.

## Upgrading

Dalgona changes which blocks are valid, so every node has to run a binary that
contains it before the fork block. A node without it can accept a block that
upgraded nodes reject, and the two sets of nodes then follow different chains
from that block.

## SPoA timestamp lower bound

### Behavior

From the fork block on, SPoA verifies that a block's timestamp is not older than
its parent's. The EVM, the state transition, the block format and block
production are not changed.

| Check | Before the fork block | From the fork block on |
|-------|-----------------------|------------------------|
| Timestamp newer than the parent's | Accepted | Accepted |
| Timestamp equal to the parent's | Accepted | Accepted |
| Timestamp older than the parent's | Accepted | Rejected with `timestamp older than parent` |
| Timestamp more than 15 seconds ahead of the node's clock | Rejected with `ErrFutureBlock` | Rejected with `ErrFutureBlock` |

PoW is not affected. Its check rejects a timestamp that is equal to or older
than the parent's at every height.

SPoA allows a block to carry the same timestamp as its parent. A producer that
is behind schedule builds several blocks within the same second to catch up
with the number of blocks the clock calls for, and Dalgona keeps that behaviour.
Only a timestamp that goes backwards is rejected.

`verifyHeader` in `consensus/ethash/consensus.go` runs for single headers,
for header batches during sync and for uncle headers. The new check sits next
to the PoW timestamp check and runs after the future timestamp limit.

| Condition | Result |
|-----------|--------|
| PoW and `Time <= parent.Time` | `errOlderBlockTime` |
| Not PoW, `IsDalgona(header.Number)` and `Time < parent.Time` | `errOlderBlockTime` |
| Any other case | Continues with the remaining header checks |

`timeIt` in the miner picks a block's timestamp as the larger of the current
time and the parent's timestamp, so a producer never builds a block that the new
rule rejects. Production code is not changed for this rule.

## Reward parameters from parent state

### Behavior

From the fork block on, SPoA reads governance reward parameters directly from
the parent block state instead of querying them through the node's own RPC. The
parameters read, the reward distribution formula and the block format are not
changed.

| Aspect | Before the fork block | From the fork block on |
|--------|-----------------------|------------------------|
| Lookup path | In-process `eth_call` through the node's RPC client | Read-only EVM `StaticCall` via `blockStateCaller` |
| Lookup block | Reward parameters: canonical block at `header.Number - 1` | Actual parent (`header.ParentHash`, `header.Number - 1`) |
| | Governance proxy addresses: latest block | |
| State source | `BlockChain`'s state database | `state.Database` passed to `Finalize` |
| Failure handling | Every lookup error returns `ErrNotInitialized` (fees-only fallback) | Uninitialized, reverting, or out-of-gas governance calls return `ErrNotInitialized`; missing parent header or parent state open/`StateDB.Error()` failures return an error |

PoW is not affected. It computes static block and uncle rewards directly and
does not use the governance reward path.

`calculateRewards` in `wemix/admin.go` is called from `Finalize` in
`consensus/ethash/consensus.go` when a block is verified and when it is
produced. It selects the lookup by the number of the block being processed,
`IsDalgona(header.Number)`, not by the node's current head:

- Before the fork block, `calculateRewardsLegacy` keeps the `eth_call` lookup at
  `header.Number - 1`. A node that syncs the pre-fork blocks after the chain has
  passed the fork block still uses this path for them.
- From the fork block on, `calculateRewardsFromParent` reads the parent state
  opened from the `state.Database` passed to `Finalize`, through
  `blockStateCaller` in `wemix/state_caller.go`.

`blockStateCaller` runs each call with the parent header as the block context
and caps its gas at `parent.GasLimit`. The EVM timeout that the node applies to
`eth_call` does not apply to them. Other governance lookups outside reward
calculation are not changed for this rule.

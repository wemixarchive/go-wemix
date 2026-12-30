# Dalgona Hard Fork

Dalgona is a go-wemix hard fork. It bundles independent fixes that take effect
at the same block. This document describes how the fork is activated and what
each change does.

## Changes

| Change | Area | Summary |
|--------|------|---------|
| [SPoA timestamp lower bound](#spoa-timestamp-lower-bound) | Header verification | SPoA rejects a block whose timestamp is older than its parent's |
| [Reward parameters from parent state](#reward-parameters-from-parent-state) | Block rewards | Governance reward parameters are read from the parent block state instead of via RPC |
| [Block checks from parent state](#block-checks-from-parent-state) | Block verification and production | Members, miner limit and base fee parameters are read from the parent block state instead of via RPC |
| [No uncles in SPoA](#no-uncles-in-spoa) | Block verification | SPoA rejects a block that contains uncles |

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
`eth_call` does not apply to them.

## Block checks from parent state

### Behavior

From the fork block on, SPoA decides who may produce a block, and which gas
limit and base fee it has to carry, by the governance state after the block's own
parent. The verdict on a block depends on the block and its ancestors only. The
rules, the governance contracts and the block format are not changed.

| Aspect | Before the fork block | From the fork block on |
|--------|-----------------------|------------------------|
| Governance contracts, member list | `eth_call` at the canonical block `header.Number - 1` | State after the parent (`header.ParentHash`) |
| Miners of the previous blocks (miner limit) | Canonical blocks by number | Ancestors, linked by `ParentHash` |
| Base fee and gas target parameters | `eth_call` at the canonical block `header.Number - 1` | State after the parent (`header.ParentHash`) |
| Cache | By block number or by `modifiedBlock` | By block hash |
| Block or state missing on the node | Counts as "governance is not set up": the checks pass | The checks are repeated when the parent state is available |

The same lookups serve block production: the coinbase and the signature of a new
block, the miner's own eligibility, and the gas limit and base fee of the block
being built. A producer therefore applies the rule that its peers verify.

PoW is not affected. A light client holds no state, so it keeps the RPC lookup at
every height.

### When the checks run

The state after a block exists only once the block has been executed. During sync
the headers of a whole batch are verified first, when most of their parents have
not been executed yet. The checks therefore run at two points:

1. `VerifyHeader` and `VerifyHeaders` run them if the node holds the parent
   state, which is the case for a new block on top of a known one. If it does
   not, the header passes with the remaining header checks.
2. `BlockValidator.ValidateBody` runs them again through
   `consensus.ParentStateVerifier`, after it has made sure that the parent state is
   available and before the block is executed. Here a missing state is an error.
   No block is executed or becomes canonical without this check.

Headers that are downloaded without executing their blocks, as in snap sync, only
get the first check.

A header checked alone with `VerifyHeader` reports the undecided rules as
`consensus.ErrUndecidedHeader`; a batch lets such headers pass. The block fetcher
checks a propagated block alone before it relays it. On `ErrUndecidedHeader` it
imports the block but relays it neither in full nor by hash, and keeps the peer:
this node has not verified the block, and an honest peer may send one on a side
branch whose state this node does not hold.

### Results of the lookup

| Governance state after the parent | Result |
|-----------------------------------|--------|
| Contracts not deployed, or no member yet | Any node may produce the block |
| Member count or member list cannot be read from the contracts | Rejected with `ErrUnauthorized` |
| Base fee parameters cannot be read from the contracts | The base fee stays at the parent's and is not checked |
| Block, state or trie node missing on the node | `ErrStateUnavailable`; see above |

`governanceReader` in `wemix/governance_state.go` does the lookup and keeps the
results of the last 128 blocks. It runs the calls through `blockStateCaller` with a
fixed gas cap of 105,000,000 per call, the default `--rpc.gascap`, so the result
depends on the state only and not on the parent's header.

## No uncles in SPoA

From the fork block on, SPoA rejects a block that contains uncles. The producer
of an uncle would have to be checked against the state after the uncle's parent,
and a node may have pruned that state, so nodes could judge the same block
differently. SPoA producers never include uncles, so no block that they build is
affected. PoW keeps its uncle rules.

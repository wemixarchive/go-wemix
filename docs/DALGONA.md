# Dalgona Hard Fork

Dalgona is a go-wemix hard fork. It bundles independent fixes that take effect
at the same block. This document describes how the fork is activated and, for
each change, what it does and how it is tested.

## Changes

| Change | Area | Summary |
|--------|------|---------|
| [SPoA timestamp lower bound](#spoa-timestamp-lower-bound) | Header verification | SPoA rejects a block whose timestamp is older than its parent's |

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

### Testing

| Package | What is checked |
|---------|-----------------|
| `consensus/ethash` | `verifyHeader` before, at and after the fork block, without a scheduled fork and for PoW, the future timestamp limit on both sides of the fork, and a header batch that crosses the fork block |
| `miner` | `timeIt` never returns a timestamp older than the parent on a chain with Dalgona active |
| `core` | whole chains through `InsertChain`: an older block before the fork is imported, an older block at or after the fork block is rejected, equal timestamps are accepted |
| `params` | block-number gating, `Rules` propagation, compatibility check |

Run them with:

```sh
go test -run 'TestVerifyHeaderSPoA|TestVerifyHeadersSPoA|TestTimeIt|TestInsertChainSPoATimestamp|Dalgona' \
  ./consensus/ethash/ ./miner/ ./core/ ./params/
```

## Go Wemix

Golang implementation of the Wemix project. It is a fork of [go-ethereum](https://github.com/ethereum/go-ethereum), and its client binary is named `gwemix`.

- Proof-of-Authority block production by governance member nodes, coordinated through an embedded etcd cluster
- Operates through on-chain governance contracts, which decide the block producers, the reward distribution and the block parameters (block interval, gas limit, base fee)

| Item | Mainnet | Testnet |
|------|---------|---------|
| Flag | (default) | `--wemix-testnet` |
| Chain ID | 1111 | 1112 |

| Default | Value |
|---------|-------|
| HTTP RPC port | 8588 |
| P2P port | 8589 |
| WS RPC port | 8598 |
| Data directory | `~/.wemix` on Linux, `~/Library/Ethereum` on macOS, `Ethereum` under `AppData` on Windows |

## Releases

Release tags have the form `w<version>`, e.g. `w0.10.15`. `gwemix version` prints the version of a build.

Pushing such a tag builds two Linux amd64 tarballs, one with RocksDB and one with LevelDB, and attaches them to a draft release.

## Building

Building `gwemix` requires both a Go (version 1.19 or later) and a C compiler. Once the dependencies are installed, run

```shell
make gwemix
```

or, to also build `logrot` and pack the result into `build/gwemix.tar.gz`,

```shell
make
```

The tarball contains the `bin` and `conf` directories of `build`.

```
bin/gwemix
bin/gwemix.sh
bin/logrot
conf/genesis-template.json
conf/config.json.example
```

Other useful targets.

```shell
make all     # build every command in cmd/
make test    # run the tests
make lint    # run the linters
make clean   # empty build/bin, remove build/conf, build/_workspace/pkg and the Go build cache, and clean rocksdb if checked out
```

### Build with LevelDB instead of RocksDB

On Linux, `gwemix` uses the `RocksDB` C++ library for better performance. The `rocksdb` git submodule is fetched and built by `make` automatically.

To avoid the library dependency, one can forgo `rocksdb` with

```shell
make USE_ROCKSDB=NO
```

This is the default behavior in non-Linux environments, e.g. in macOS. A binary built without RocksDB always uses LevelDB. In a binary built with it, `--userocksdb` selects LevelDB (`0`) or RocksDB (`1`, the default) for a new database; the type of an existing database is detected automatically.

### Executables

| Command | Description |
|---------|-------------|
| **`gwemix`** | The Wemix client. It is the entry point into the Wemix network, and it also provides the `gwemix wemix ...` helper commands. `gwemix --help` lists the command line options; the Wemix specific ones are in the `WEMIX` group. |
| `logrot` | Log rotator used by `gwemix.sh`. |
| `bootnode` | Stripped down client that only takes part in the node discovery protocol. |
| `clef` | Stand-alone signing tool. |
| `devp2p` | Utilities to interact with nodes on the networking layer, without running a full blockchain. |
| `abigen` | Source code generator to convert contract definitions into type-safe Go packages. |
| `evm` | Developer utility version of the EVM that runs bytecode snippets within a configurable environment. |
| `rlpdump` | Developer utility to convert binary RLP dumps to a hierarchical representation. |

### Repository layout

Besides the go-ethereum packages, the Wemix specific code is in the following places.

| Path | Description |
|------|-------------|
| `wemix/` | Wemix admin service: governance data, miner selection, block rewards, mining token, embedded etcd. Sub-packages: `miner` (hooks into the consensus engine and the block builder), `api` (types behind the admin RPCs), `bind` (Go bindings of the governance contracts) |
| `wemix/governance-contract` | Governance contracts (Solidity) and their tests |
| `wemix/scripts` | `gwemix.sh`, `config.json.example`, `genesis-template.json` |
| `consensus/ethash` | Block header verification, including the signature check of the block producer |
| `params/wemix_config.go`, `params/config.go` | Built-in bootnodes, chain configs and hard fork blocks |

## Running a Node

Going through all the possible command line flags is out of scope here (please run `gwemix --help`), but the following gets a node up and running on the Wemix networks. Peers are found through the built-in bootnodes.

### Wemix Mainnet

```shell
gwemix --syncmode full --datadir {data_folder} --http --http.addr 0.0.0.0
```

### Wemix Testnet

```shell
gwemix --wemix-testnet --syncmode full --datadir {data_folder} --http --http.addr 0.0.0.0
```

### Configuration file

As an alternative to passing the numerous flags, a TOML configuration file can be given.

```shell
gwemix --config /path/to/config.toml
```

To get an idea of how the file should look, `dumpconfig` prints the configuration values in use.

```shell
gwemix dumpconfig
```

### JSON-RPC and IPC

`gwemix` serves the go-ethereum JSON-RPC APIs over HTTP, WebSocket and IPC, plus the Wemix specific `admin` calls. The options are

- `--http` Enable the HTTP-RPC server
- `--http.addr` HTTP-RPC server listening interface (default: `localhost`)
- `--http.port` HTTP-RPC server listening port (default: `8588`)
- `--http.api` APIs offered over the HTTP-RPC interface
- `--http.corsdomain` Comma separated list of domains from which to accept cross origin requests (browser enforced)
- `--http.vhosts` Comma separated list of virtual hostnames from which to accept requests (server enforced, default: `localhost`)
- `--ws` Enable the WS-RPC server
- `--ws.addr` WS-RPC server listening interface (default: `localhost`)
- `--ws.port` WS-RPC server listening port (default: `8598`)
- `--ws.api` APIs offered over the WS-RPC interface
- `--ws.origins` Origins from which to accept websockets requests
- `--ipcpath` Filename for IPC socket / pipe within the datadir (default: `gwemix.ipc`)
- `--ipcdisable` Disable the IPC-RPC server

Note that `--http.addr 0.0.0.0` in the commands above makes the RPC server listen on all network interfaces. Please understand the security implications of opening up an HTTP or WS based transport before doing so.

To attach a console to a running node over IPC:

```shell
gwemix attach <data-dir>/gwemix.ipc
```

## How It Works

### Block production

- Block producers are the nodes registered in the governance contracts. Block headers carry the producer's node id and signature (`minerNodeId`, `minerNodeSig`), and a block that is not signed by a registered node is rejected. A header without a node id is verified through its coinbase.
- From Pangyo on, a node cannot produce a block again within the last `member count / 2` blocks. The rule is not enforced when there are 2 or fewer members.
- The right to build the next block is a mining token kept in the embedded etcd cluster, with a time to live of 10 seconds.
- Before the governance contracts exist, only the node designated as `bootnode` in `config.json` generates blocks.
- `--consensusmethod` must be `2` (PoA), which is also the default. A node started with any other value exits.

### Governance contracts

The contracts are in `wemix/governance-contract/contracts`, and their Go bindings are in `wemix/bind`.

| Contract | Role |
|----------|------|
| `Registry` | Maps contract names to addresses and holds permissions. The other contracts and `gwemix` look up the governance contracts through it. |
| `Gov` / `GovImp` | Proxy and implementation of the governance. Members create proposals (add / remove / change member, change governance contract, change environment) and vote on them. |
| `EnvStorage`, `BallotStorage` | Environment parameters (block creation time, gas limit and base fee, reward amount and distribution, max idle block interval, staking min / max, ballot duration) and ballot data. |
| `Staking` / `StakingImp` | Deposit, withdraw, lock and unlock of staked amounts. |
| `NCPExit` / `NCPExitImp` | Exit amounts of node contribution partners: `depositExitAmount` (governance staking contract only), `withdrawForUser` (NCP staking contract only), `withdrawForAdministrator` (administrator only). |

### Block rewards and fees

Once Brioche is active, the block reward comes from the `brioche` section of the chain config instead of the governance `rewardAmount`.

| Key | Mainnet and testnet value | Meaning |
|-----|---------------------------|---------|
| `blockReward` | 1e18 wei | Reward before halving |
| `firstHalvingBlock` | the Brioche block | First block the reward is halved at |
| `halvingPeriod` | 63,115,200 | Blocks between halvings |
| `halvingRate` | 50 | Percent of the reward kept at each halving |
| `halvingTimes` | 16 | Number of halvings |
| `finishRewardBlock` | 2,467,714,000 (mainnet), 2,473,258,000 (testnet) | Block the reward becomes 0 at |

The reward is split by the governance `rewardDistributionMethod`, four basis-point values that add up to 10000: block producers, staker, ecosystem and maintenance. The producers share their part equally, or in proportion to their stakes when the stakes differ. The priority fee (tip) of each transaction goes to the governance `feecollector` account, or to the maintenance account when there is none. The base fee is burned.

## Hard Forks

Wemix hard forks are activated by block number. A private network enables a fork by setting its block in the genesis `config`, e.g. `"croissantBlock": 1000000`. An absent key means the fork never activates.

| Fork | Genesis key | Mainnet | Testnet | Changes |
|------|-------------|---------|---------|---------|
| Pangyo | `pangyoBlock` | 0 | 10,000,000 | Enforces the miner limit when verifying block signatures |
| Applepie | `applepieBlock` | 20,476,911 | 26,240,268 | Fee delegation transactions ([docs](docs/FEEDELEGATION.md)) |
| Brioche | `briocheBlock` | 53,525,500 | 59,414,700 | Block reward halving |
| Croissant | `croissantBlock` | 134,004,000 | 138,903,600 | EIP-3855, EIP-3860 and EIP-3651 from Ethereum's Shanghai ([docs](docs/CROISSANT.md)) |
| Dalgona | `dalgonaBlock` | not scheduled | not scheduled | Bundle of independent fixes. Each change is listed in [docs/DALGONA.md](docs/DALGONA.md) |
| ProvisionalWBFT | `provisionalWbftBlock` | not scheduled | not scheduled | Switch to WBFT consensus: go-wemix stops, go-wbft takes over. Schedule and fork name are provisional |

`gwemix` rejects headers at and after the ProvisionalWBFT block. Since `wemix/scripts/genesis-template.json` sets `"provisionalWbftBlock": 100`, a private network created from the template has to change or remove that key to run past block 99.

## Helper Commands

`gwemix wemix` provides the commands used to set up a network.

| Command | Description |
|---------|-------------|
| `new-account --out <file>` | Create a new account and save it in the file (`--password <file>` to give the password) |
| `new-nodekey --out <file>` | Create a new node key and save it in the file |
| `nodeid <nodekey-file>` | Print the node id of a node key |
| `genesis [--data <file> --genesis <file> --out <file>]` | Generate a genesis file from a template and `config.json` data |
| `admin-contract [--data <file> --admin <file> --out <file>]` | Generate an admin contract file from a template |
| `deploy-contract --url <url> [--password --gas --gasprice] <account-file> <contract-name> <contract-file>` | Deploy a contract from a `.js` or `.json` file |
| `deploy-governance --url <url> [--password --gas --gasprice] <config.js> <account-file>` | Deploy the governance contracts |
| `download-genesis --url <url> [--out <file>]` | Download a genesis file from a peer |

## Setting Up a New Network

One can use the `gwemix.sh` script to make the setup process a little easier. `gwemix.sh` assumes the wemix data directory to be `/opt/<node-name>`. Set the `WEMIX_DIR` environment variable to use a base directory other than `/opt`.

### Initial Network

First create a data directory in `/opt/`, say `/opt/wemix`. Then, unpack `gwemix.tar.gz` in the directory.

```shell
mkdir /opt/wemix
cd /opt/wemix
tar xvfz <dir>/gwemix.tar.gz
```

Once initial members / accounts and nodes are determined (at least one member / account and node are required), create a configuration file using `conf/config.json.example` as a template, say `config.json`. At least one member must have `"bootnode": true`, and `gwemix wemix genesis` uses the first one in the list. Only the node of this `bootnode` member generates blocks before the governance contracts are established, and the governance contracts are the ones created by its account. `gwemix wemix genesis` records them in the genesis block: `coinbase` is the account (`addr`) of the `bootnode` member, and `extraData` is the `extraData` text of `config.json`, a newline and the node id of the `bootnode` member, hex-encoded. The `bootnode` field of `config.json` is separate from the P2P bootnodes given to `--bootnodes`.

`config.json` has the following top-level fields.

| Field | Description |
|-------|-------------|
| `extraData` | Free text recorded in the genesis block |
| `staker`, `ecosystem`, `maintenance`, `feecollector` | Reward and fee receiving accounts |
| `env` | Initial governance environment: ballot duration, staking min / max, block time and reward, gas and base fee parameters, `rewardDistributionMethod` |
| `members` | Governance members: `addr`, `stake`, `name`, `id` (node id), `ip`, `port`, `bootnode`, and optionally `staker`, `voter`, `reward` (each defaults to `addr`) |
| `accounts` | Initial accounts and `balance` in the genesis block |

#### Account and Node IDs

One can reuse existing accounts and nodes. Account files are in the `keystore` directory, and `geth/nodekey` is the node key / id file. The instance directory inside the data directory keeps go-ethereum's name, `geth`, even though the client is `gwemix`. Or one can use `gwemix` to create accounts and node keys, and copy them to the data directory.

To create a new account file, run the following.

```shell
bin/gwemix wemix new-account --out <account-file-name>
```

To create a new node key,

```shell
bin/gwemix wemix new-nodekey --out <node-key-file-name>
```

To get the node id, which is the public key of a `nodekey`,

```shell
bin/gwemix wemix nodeid <node-key-file-name>
```

`idv5` is the one that should be used in the `config.json` file.

#### The bootnode Member Node

The node of the member with `"bootnode": true` creates the genesis block and deploys the governance contracts.

**1. Place the node key and the account files.** Use the node key whose id is registered as this member's `id` in `config.json`. `init` in the next step wipes the chain data, but keeps `geth/nodekey` and `keystore`.

```shell
mkdir geth
cp <node-key-file> geth/nodekey
mkdir keystore
chmod 0700 keystore
cp <account-files> keystore/
```

**2. Initialize the node.** This generates `genesis.json` out of `config.json` and `conf/genesis-template.json`, writes `.rc` (see [Node settings](#node-settings-rc)) and initializes the chain data. `wemix` here is the name of the data directory under `/opt`.

```shell
bin/gwemix.sh init wemix config.json
```

**3. Start the node.**

```shell
bin/gwemix.sh start
```

**4. Deploy the governance contracts.** When the password is omitted, `gwemix` asks for it. The default minimum staking amount, 1,500,000 × 1e18 wei, is locked for the staker of every member, so each member's `stake` in `config.json` must be at least that amount, and the amount must be within `stakingMin` and `stakingMax` of `env` in `config.json`. This is a one-stop setup for testing; a real governance setup is a multi-step process involving several proposals and votes.

```shell
bin/gwemix.sh init-gov wemix config.json <account-file> [<password-or-password-file>]
```

**5. Check the result in the console.** `admin.wemixInfo` should show the nodes as configured in `config.json`.

```
bin/gwemix.sh console
> admin.wemixInfo
```

**6. Initialize etcd, and check it.**

```
> admin.etcdInit()
> admin.wemixInfo.etcd
```

The data directory now holds the following.

```
/opt/wemix
├── bin/           gwemix, gwemix.sh, logrot
├── conf/          config.json.example, genesis-template.json
├── etcd/          etcd data
├── geth/          nodekey, chain data
├── keystore/      account files
├── logs/log       node log
├── .rc            node settings
├── config.json
└── genesis.json   copy this to the other member nodes
```

#### The Other Member Nodes

The other member nodes do not run `init`. When `<data-dir>/genesis.json` exists, `gwemix` uses it as the genesis block instead of a built-in one, so copying the file from the bootnode member node is what ties the nodes to the same chain.

**1. Create the data directory and unpack the tarball.**

```shell
mkdir /opt/wemix
cd /opt/wemix
tar xvfz <dir>/gwemix.tar.gz
```

**2. Place the node key and the account files.** Each node needs its own node key, registered as its own member `id` in `config.json`.

```shell
mkdir geth
cp <node-key-file> geth/nodekey
mkdir keystore
chmod 0700 keystore
cp <account-files> keystore/
```

**3. Copy the `genesis.json` of the bootnode member node.**

```shell
cp <dir>/genesis.json .
```

**4. Start the node.**

```shell
bin/gwemix.sh start
```

### Starting & Stopping Nodes

`gwemix.sh` commands.

| Command | Description |
|---------|-------------|
| `init <node> <config.json>` | Wipe the node data, generate `genesis.json` and initialize the chain |
| `init-gov <node> <config.json> <account-file> [<password>]` | Deploy the governance contracts |
| `start [<node>]`, `restart [<node>]` | Start / restart a node. Output goes through `logrot` to `logs/log` |
| `stop [<node>]` | Wait while this node holds the mining token, hand over the etcd leader, then stop the node |
| `console [<node>]` | Attach a console to the node |
| `wipe [<node>]` | Remove chain data, logs and etcd data |
| `clean [<node>]` | Run `gwemix removedb` |
| `start-nodes`, `restart-nodes`, `stop-nodes` | Run the command on the `NODES` list of `<host> <dir>` pairs (local or over ssh) |

`start` opens HTTP and WS RPC on `0.0.0.0` and enables `--metrics`.

#### Node settings (`.rc`)

`gwemix.sh start` reads `<data-dir>/.rc`. `init` creates it with `PORT=8588` and `DISCOVER=0`.

| Variable | Effect |
|----------|--------|
| `PORT` | HTTP port. WS is `PORT+10`, P2P is `PORT+1` |
| `DISCOVER` | `0` adds `--nodiscover` |
| `COINBASE` | `--miner.etherbase` |
| `BOOT_NODES` | `--bootnodes` |
| `TESTNET` | `1` adds `--wemix-testnet` |
| `SYNC_MODE` | `full` or `snap`. Anything else, including an unset value, is `--syncmode full --gcmode archive` |
| `MAX_TXS_PER_BLOCK` | `--maxtxsperblock` |
| `NONCE_LIMIT` | `--noncelimit` |
| `HUB` | `--hub` |
| `LOG_FILESIZE`, `LOG_FILECOUNT` | `logrot` size (default `10M`) and count (default `5`) |
| `GWEMIX_OPTS` | Extra `gwemix` options |

### Starting Non-mining Nodes

First download `genesis.json` from existing nodes to a data directory.

```shell
bin/gwemix wemix download-genesis --url http://<ip>:<port> --out genesis.json
```

After getting the enodes of the bootnodes, run gwemix as follows. `--bootnodes` replaces the built-in bootnodes.

```shell
bin/gwemix --syncmode full --datadir <data-directory> --bootnodes <enodes> --http --http.addr 0.0.0.0
```

## Contributing

Thank you for considering helping out with the source code. Please fork, fix, commit and send a pull request against the `dev` branch.

Please make sure your contributions adhere to the following guidelines.

- Go code must be formatted with `gofmt`, and Go and Solidity code must follow the layout of the surrounding code.
- Commit messages are prefixed with the type of the change, e.g. `fix:`, `feat:`, `refactor:`, `test:`, `docs:` or `chore:`.
- The linters and the unit tests must pass. The `dev-ci` workflow runs them on a pull request, along with the tarball build (`make gwemix.tar.gz`).

```shell
make lint
make test-short
```

Governance contract tests are in `wemix/governance-contract/test`.

## Documentation

| Document | Description |
|----------|-------------|
| [docs/container.md](docs/container.md) | Starting nodes with Docker. The compose file in `containers/docker/wemix` defines three nodes and publishes ports 8588, 8589 and 8598 of the first one |
| [local-docker-env/README.md](local-docker-env/README.md) | Starting nodes for local tests with Docker |
| [docs/FEEDELEGATION.md](docs/FEEDELEGATION.md) | Fee delegation transactions (Applepie) |
| [docs/CROISSANT.md](docs/CROISSANT.md) | Croissant hard fork |
| [docs/DALGONA.md](docs/DALGONA.md) | Dalgona hard fork |
| [docs/vrf.md](docs/vrf.md) | VRF usage |

## License

Files derived from go-ethereum are licensed under their original licenses. Files outside the `cmd` directory are licensed under the [GNU Lesser General Public License v3.0](https://www.gnu.org/licenses/lgpl-3.0.en.html), included in this repository in the `COPYING.LESSER` file. Files inside the `cmd` directory are licensed under the [GNU General Public License v3.0](https://www.gnu.org/licenses/gpl-3.0.en.html), included in the `COPYING` file.

The governance contracts in `wemix/governance-contract/contracts` are licensed under the MIT License. The OpenZeppelin contracts in the `openzeppelin` subdirectory and the other git submodules listed in `.gitmodules` are licensed under their own licenses.

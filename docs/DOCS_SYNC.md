# Keeping the documentation site in sync

The public documentation is <https://docs.svmapp.com>. It is built from
[blazeapps007/SvmDocs](https://github.com/blazeapps007/SvmDocs), a Docusaurus site with three sections:
`develop`, `validate` and `protocol`. It describes this repository in more detail than the files in it, so the
two drift apart unless they change together.

**Rule:** a change here to chain behaviour, parameters, CLI, precompiles, endpoints, operator scripts or the oracle
clients ships with the matching SvmDocs change. Find the pages to update in the table below. Pages are paths
under `docs/` in SvmDocs, and the live URL is the path without `.md`: `validate/slashing-and-jailing.md` is
<https://docs.svmapp.com/validate/slashing-and-jailing>.

Network values (chain IDs, endpoints, denoms, explorer URLs, versions) live once in `customFields.project` in
SvmDocs' `docusaurus.config.js`. Pages render them with `<ProjectValue keyword="..."/>`, so change them there.

## Where each part of this repo is documented

### Chain modules and app wiring

| This repo | SvmDocs pages |
|---|---|
| `x/oracle/bridge/keeper/` (deposits, bridge-out, payout attestation, refunds, abci, power, oracle report), `x/oracle/bridge/types/` (params, errors, events, keys, memo, amounts, field limits), `proto/steemvm/steembridge/v1/` | `protocol/modules/steembridge.md`, `develop/get-steem/bridge-steem.md`, `develop/get-steem/index.mdx` |
| Name service: `x/oracle/bridge/keeper/{name_registration,msg_server_submit_name_registration,msg_server_confirm_name}.go` | `protocol/modules/svmns.md`, `develop/smart-contracts/name-service.md` |
| Validator identity: `x/oracle/bridge/keeper/validator_identity.go`, `query_validator_identity.go`, `app/stakinggate/` | `protocol/modules/svmns.md`, `protocol/modules/staking.md`, `validate/mainnet.mdx`, `validate/setup-and-configuration/run-a-validator.md`, `validate/setup-and-configuration/faq.md` |
| `x/oracle/` slashing engine (`types/eval.go`, `types/params.go`, `keeper/abci.go`, `keeper/tally.go`, `keeper/restore_slashing.go`), `x/oracle/bridge/keeper/oracle_report.go` (grace blocks) | `protocol/modules/oracle.md`, `validate/slashing-and-jailing.md` |
| `x/oracle/data/` price feed, `proto/steemvm/oracle/` | `protocol/modules/oracle.md`, `develop/oracles/index.md`, `develop/smart-contracts/precompiles/oracledata.md`, `develop/graphs-indexers/index.md` |
| Fees and burn: `x/oracle/bridge/keeper/feesplit.go`, `blackhole.go`, `types/burn.go` (burn address), `types/amounts.go` | `protocol/fees-and-burn.md`, `develop/smart-contracts/gas-and-fees.md` |
| Ante handler: `app/ante.go`, `app/ante_steembridge.go`, `x/oracle/bridge/keeper/ante.go` | `protocol/modules/ante.md`, `protocol/modules/feemarket.md` |
| `app/app_config.go` (module order, module-account permissions, unordered txs) | `protocol/modules/index.md`, `protocol/module-accounts.md`, `protocol/modules/staking.md`, `protocol/modules/ante.md` |
| `app/upgrades.go`, `app/evm_reversal.go`, `app/evm_policy.go`, Makefile `VERSION`, `go.mod` versions | `protocol/modules/upgrade.md`, `protocol/concepts/migrations.md`, `validate/upgrades/list-of-upgrades.md`, `validate/upgrade-to-v0-0-9.md` (or the page for the current upgrade), `protocol/index.md`, `protocol/security/index.md`, `protocol/security/audits.md` |
| `app/evm.go` (static precompiles, EVM coin info), `app/register_sbd.go` | `develop/smart-contracts/list-precompiles.md`, `develop/differences-from-ethereum.md`, `develop/smart-contracts/sbd-erc20/sbd-erc20.md` |
| `x/steemvm/` | `protocol/modules/index.md`, `protocol/steemvmd-cli/cli-commands.md` |
| `x/*/module/autocli.go`, `docs/CLI_REFERENCE.md` | `protocol/steemvmd-cli/cli-commands.md` |
| `docs/GRPC_AND_REST_REFERENCE.md` | `develop/api/cosmos-grpc.md`, `develop/api/index.mdx` |

### EVM precompiles

| This repo | SvmDocs pages |
|---|---|
| `precompiles/steembridge/` (`ISteemBridge.sol`, tx, query, events) | `develop/smart-contracts/precompiles/steembridge.md`, `develop/smart-contracts/name-service.md`, `develop/get-steem/bridge-steem.md` |
| `precompiles/oracledata/` (`IOracleData.sol`, query) | `develop/smart-contracts/precompiles/oracledata.md`, `develop/oracles/index.md` |

### Genesis and node configuration

| This repo | SvmDocs pages |
|---|---|
| `Instructions/genesis.json`: gov params | `protocol/modules/gov.md`, `protocol/steemvmd-cli/proposal-draft.md`, `validate/upgrades/index.md` |
| `Instructions/genesis.json`: staking, slashing, distribution, mint | `protocol/modules/staking.md`, `validate/slashing-and-jailing.md` |
| `Instructions/genesis.json`: feemarket, evm, erc20 | `protocol/modules/feemarket.md`, `protocol/concepts/gas-and-fees.md`, `develop/smart-contracts/gas-and-fees.md`, `develop/differences-from-ethereum.md` |
| `Instructions/*.toml.example` | `validate/setup-and-configuration/configuration.md`, `validate/setup-and-configuration/mempool.md`, `develop/api/ethereum-json-rpc/*` |
| `config.yml` (ignite dev chain) | `develop/testnet/index.mdx` |

### Operator tooling

| This repo | SvmDocs pages |
|---|---|
| `install.sh`, `new-validator.sh` | `validate/mainnet.mdx`, `validate/index.md`, `validate/operations/operator-scripts.md` |
| `reset.sh`, `update.sh`, `update_peers.sh`, `fix-oracle.sh`, `unjail.sh`, `unpin_images.sh` | `validate/operations/operator-scripts.md`, `validate/upgrades/automated-upgrades.md`, `validate/setup-and-configuration/state-sync.md`, `validate/operations/troubleshooting.md` |
| `docker-compose.yml`, `docker-entrypoint.sh`, `Dockerfile` | `validate/setup-and-configuration/configuration.md`, `protocol/steemvmd-cli/docker-build.md`, `validate/upgrade-to-v0-0-9.md` |
| `rpc-node/` | `validate/operations/rpc-node.md` |
| `Instructions/README.md` (operator guide) | the whole `validate/` section |
| `SECURITY.md` | `validate/security/index.md`, `protocol/security/index.md` |

### Oracle clients

| This repo | SvmDocs pages |
|---|---|
| `oracle/.env.example`, `oracle/{go,python,js}/` config and behaviour | `validate/oracle.mdx`, `validate/operations/troubleshooting.md`, `validate/operations/monitoring.md` |
| `oracle/PROTOCOL.md` (bridge relay, memos, payouts) | `develop/get-steem/bridge-steem.md`, `develop/smart-contracts/name-service.md`, `protocol/modules/steembridge.md` |
| `oracle/multisigguide.md`, `oracle/PROTOCOL.md` §11, `oracle/multisig/vectors.json` | `validate/svm-bank-multisig.md` |
| `Instructions/BRIDGE_VALIDATOR_GUIDE.md`, `oracle/go/evmbridge/`, `docs/evm-bridge/SPEC.md` | `validate/bridge-to-bnb-chain.md`, `validate/oracle.mdx` |
| `Instructions/ORACLE_COMMANDS.md` | `validate/oracle.mdx`, `protocol/steemvmd-cli/cli-commands.md` |

## For a release

1. Add the release to `validate/upgrades/list-of-upgrades.md` and to `protocol/modules/upgrade.md` (what the
   handler does).
2. Give the upgrade its own guide page in `validate/` (copy `upgrade-to-v0-0-9.md`): what changes, staging,
   voting, checks at the height.
3. Update the version values in `docusaurus.config.js` (`customFields.project`) and the stack lines in
   `protocol/index.md` and `protocol/security/index.md`.
4. Once the governance result is known, update `protocol/modules/gov.md`, `protocol/steemvmd-cli/proposal-draft.md`
   and `validate/upgrades/index.md`.
5. Run `npm run build` in SvmDocs (it fails on broken links and MDX errors). Then commit and push each repo
   separately.

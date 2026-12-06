# Hyperlane on SteemVM: integration study

Date: 2026-12-05. Code base: `release/v0.0.8` (commit `fa01102`). Live checks: read-only calls to the public mainnet endpoints.

## 1. Verdict

SteemVM can host Hyperlane with **no chain code change and no upgrade**. Hyperlane is a set of Solidity contracts plus off-chain agents, and SteemVM is a standard EVM chain (cosmos/evm v0.7.3).

The real work is operational and security: who validates, which ISM guards each route, and whether SteemVM's own stake is enough to back value held on another chain.

Naming: in Hyperlane's docs **"SVM" means Solana's VM**. For SteemVM, follow the **EVM** guides only.

The Cosmos route (native `hyperlane-cosmos` modules) is not recommended. Its `main` branch builds on Cosmos SDK v0.50.12, SteemVM is on v0.54.4, and it would need a chain upgrade.

## 2. Compatibility checks

| Requirement | SteemVM | Source | Status |
|---|---|---|---|
| EVM level (Hyperlane compiles with solc 0.8.33, `cancun`) | A test call using PUSH0, TSTORE/TLOAD and MCOPY returned the expected value | live RPC | OK |
| Chain ID | 81630 (`0x13ede`) | `app/evm.go`, live | OK |
| Domain ID 81630 free in Hyperlane registry | no match in `chains/metadata.yaml` (351 `domainId` entries) | registry | Free |
| chainid.network listing | 81630 is already listed as SteemVM | chainid.network | OK |
| Contract creation and calls | permissionless | live EVM params | OK |
| `finalized` / `safe` block tags | answered | live RPC | OK |
| `eth_getStorageAt` | works | live RPC | OK |
| `eth_getLogs` | works, **max 10,000 block range** | live RPC | Set `index.chunk` below 10000 |
| Log history | logs from the earliest blocks are served | live RPC | OK on this node |
| Gas | base fee 1 gwei, `eth_gasPrice` about 1.125 gwei, block gas limit `0xffffffff` | live RPC | OK |
| RPC caps | `gas-cap` 25M, `txfee-cap` 1, `evm-timeout` 5s | `Instructions/app.toml.example` | Should be enough; confirm on devnet |
| Pre-EIP-155 transactions | rejected (`allow-unprotected-txs = false`) | app.toml example | Blocks keyless deployers |
| Create2, Multicall3, Permit2, Safe singleton factory | **no code at these addresses** | live `eth_getCode` | Gap, see 4.1 |
| SBD ERC-20 `0x…0901` has code (Hyperlane's collateral router requires it) | has code, `decimals()` = 18, supply about 12 SBD | live RPC | Passes the check; transfers through a router still untested |
| `eth_getProof` | errors on `latest` | live RPC | Hyperlane docs reviewed list no need for it |

## 3. Target architecture

```
SteemVM (domain 81630)                          Remote EVM chain
  Mailbox + MerkleTreeHook   ──message──►         Mailbox
  HypNative (locks STEEM)                         HypERC20 synthetic (wSTEEM)
  HypERC20Collateral (locks SBD, 0x…0901)         HypERC20 synthetic (wSBD)

Off-chain: validators (sign SteemVM checkpoints, publish to S3) + relayer (delivers, pays gas)
```

Full path for a user: Steem → (existing `x/steembridge`) → `asteem` on SteemVM → (Hyperlane warp route) → remote chain.

The two bridges are independent. Locked STEEM stays as `asteem` inside the router contract, so the Steem-side backing in `svm.bank` is unaffected.

| Asset | SteemVM side | Remote side |
|---|---|---|
| STEEM | `native` | `synthetic` |
| SBD | `collateral`, token `0x0000000000000000000000000000000000000901` | `synthetic` |
| Foreign tokens into SteemVM (for example USDC) | `synthetic` | `collateral` |

## 4. Gaps and required work

### 4.1 Missing helper contracts
cosmos/evm ships these as "preinstalls", and SteemVM's genesis has none. They can be added by a **governance proposal** with `MsgRegisterPreinstalls` (authority is the gov module), using the code from `x/vm/types/preinstall.go` at v0.7.3. No binary upgrade is needed.

- Multicall3: lets Hyperlane agents and front ends batch calls.
- Safe singleton factory: needed for the usual Safe deployment, for contract ownership.
- Create2 deployer, Permit2: ecosystem tooling.

As far as the docs show, `hyperlane core deploy` does not need them. Confirm on a devnet.

### 4.2 RPC and node setup
- Run a **dedicated, unpruned node** for the agents. Do not rely on one public endpoint.
- A state-synced node lacks older history. Hyperlane validators backfill from the Mailbox deploy block.
- `Instructions/app.toml.example` has `enable = false` and `api = "eth,net,web3"`; `docker-entrypoint.sh` enables JSON-RPC, `debug`, `txpool` and the EVM indexer. Rate-limit `debug_*` on anything public.

### 4.3 Registry metadata (draft)

```yaml
chainId: 81630
domainId: 81630
name: steemvm
displayName: SteemVM
protocol: ethereum
nativeToken:
  name: Steem
  symbol: STEEM
  decimals: 18
rpcUrls:
  - http: https://evm.steemvmscan.com
blockExplorers:
  - name: SteemVM Blockscout
    url: https://evmscan.steemvmscan.com
    apiUrl: https://evmscan.steemvmscan.com/api   # confirm
    family: blockscout
blocks:
  confirmations: 1
  estimateBlockTime: 6
  reorgPeriod: 0        # CometBFT blocks are final
index:
  chunk: 5000
  # from: <Mailbox deploy block>
isTestnet: false
```

## 5. Security (decide before mainnet)

### 5.1 SteemVM's own trust base is the ceiling
Live on 2026-12-05: **13 bonded validators, about 90,750 STEEM bonded**. Top shares: 24.6%, 16.9%, 15.8%, 11.7%, 11.0%.

- The 4 largest together hold about 69%, above the 2/3 bridge threshold.
- By arithmetic, an outsider needs about 181,500 STEEM of new stake to reach 2/3.
- `SECURITY.md` states that 2/3 of power can attest deposits that never happened. With a warp route, that unbacked `asteem` could leave for another chain and be sold there.
- `SECURITY.md` also notes governance can lower `bridge_confirmation_threshold`.

Recommended before any mainnet value:
1. Enforce a chain-side minimum of 2/3 on the threshold (listed there as planned).
2. Ship the planned signer check of minted deposits against Steem.
3. Add rate limits on every route, in both directions.
4. Add a pausable ISM with a clear owner and runbook.

### 5.2 Hyperlane's trust base
- The quick-start `trustedRelayerIsm` is **for testing only**: one key can forge any message.
- Remote chains have no default validator set for domain 81630. Each remote router needs its own `interchainSecurityModule` that trusts your SteemVM validators.
- Suggested start: message-ID multisig, for example 4-of-6 independent operators, aggregated with a rate limit and a pause.
- SteemVM validators are natural candidates. Use a **separate signing key** (preferably KMS), never the operator or Steem key.
- The multisig set does not follow SteemVM stake. Plan how membership changes.
- Move ownership of Mailbox, ProxyAdmin, ISMs and routers from the deployer key to a multisig.

## 6. Roadmap

| Phase | Work | Done when |
|---|---|---|
| 0. Devnet | Local SteemVM from `release/v0.0.8` plus Anvil. Core deploy, test message, STEEM and SBD warp routes | Round trip works for both assets, including SBD through `0x…0901` |
| 1. Public testnet | SteemVM test chain (own chain ID) to Sepolia. Real validators with S3, relayer, multisig ISM | Runs unattended; pause and rate limit exercised |
| 2. Hardening | Preinstalls proposal, fixes from 5.1, ownership multisig, monitoring, review of custom config | Checklist signed off |
| 3. Mainnet | Core deploy on 81630, one remote chain (a low-gas L2 such as Base), low rate limits | Small transfers reconcile |
| 4. Registry | PR to `hyperlane-registry` with metadata, addresses, `logo.svg`; optional Warp UI | Merged |

## 7. Commands (phase 0 onward)

Needs Node.js 22 or later (`@hyperlane-xyz/cli` latest is 46.0.0). Keys go in `HYP_KEY` in your own shell, never in a file in the repo.

```
npm install -g @hyperlane-xyz/cli
hyperlane registry init
hyperlane core init
hyperlane core deploy
hyperlane send message --relay
hyperlane warp init
hyperlane warp deploy
hyperlane warp send --relay
hyperlane registry agent-config --chains steemvm,<remote>
```

Warp config sketch (field names for ISMs should be confirmed with `hyperlane warp init`):

```yaml
steemvm:
  type: native
  owner: "<multisig>"
<remote>:
  type: synthetic
  name: Wrapped Steem
  symbol: wSTEEM
  decimals: 18
  owner: "<multisig>"
  interchainSecurityModule:
    type: messageIdMultisigIsm
    validators: ["<v1>", "<v2>", "<v3>", "<v4>", "<v5>", "<v6>"]
    threshold: 4
```

Agents: image `ghcr.io/hyperlane-xyz/hyperlane-agent:agents-v4.0.0` (some doc pages still show v3.0.0). Validators need S3 or GCS storage and a little STEEM to announce. The relayer needs gas on both chains and `--allowLocalCheckpointSyncers false` in production.

## 8. Costs (not measured)
- SteemVM gas is cheap at about 1 gwei. Expect core plus routes to cost well under 1 STEEM. This is an estimate.
- Remote-chain deployment and relayer gas will dominate. Configure an interchain gas paymaster or fee so users cover delivery.

## 9. Not verified
- No contract was deployed and no devnet was run.
- SBD transfers through `HypERC20Collateral` against the cosmos/evm precompile.
- Hyperlane agents against SteemVM's RPC.
- `release/v0.0.9` was not studied. It differs from v0.0.8, but this plan changes no chain code.

## Sources
- [Deploy to a new chain](https://docs.hyperlane.xyz/docs/guides/chains/deploy-hyperlane)
- [Hyperlane docs index](https://docs.hyperlane.xyz/llms.txt)
- [hyperlane-monorepo](https://github.com/hyperlane-xyz/hyperlane-monorepo)
- [hyperlane-registry](https://github.com/hyperlane-xyz/hyperlane-registry)
- [cosmos/evm v0.7.3](https://github.com/cosmos/evm/tree/v0.7.3)
- [hyperlane-cosmos](https://github.com/bcp-innovations/hyperlane-cosmos)

SteemVM **v0.0.9** is ready. It is mainnet's **first in-place upgrade**: validators keep their nodes and their data, and the chain switches to the new version by itself at the upgrade height.

This release does four things:

1. **Upgrades the EVM** from cosmos/evm v0.7.3 to **v0.7.5**, with 31 upstream security fixes and the **Osaka** hardfork.
2. **Makes bridge duty fairer.** An attestation made within a short grace period after a bridge event is confirmed now counts.
3. **Ends the temporary slashing relief** from governance proposal 1, as that proposal promised.
4. **Runs SteemVM's first EVM transaction reversal, as a controlled test.** It reverses test transfers that were made on purpose, moving the funds from five EVM addresses back to the EVM address that sent them. It proves that validators can reverse an EVM transaction by consensus **without halting the chain**.

Below is everything that changes, how it was tested, and what validators, delegators and users need to do.

*The upgrade height will be set in governance **proposal #2**, which follows this post.*

**Code:** [`release/v0.0.9`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/tree/release/v0.0.9) · **All changes since v0.0.8:** [compare](https://github.com/blazeapps007/SteemVirtualMachine-EVM/compare/release/v0.0.8...release/v0.0.9)

---

## At a glance

| | |
|---|---|
| **Version** | v0.0.9 |
| **Upgrade type** | In place, with Cosmovisor. No resync, no new genesis |
| **Upgrade height** | Set in governance proposal #2 |
| **Node image** | [`steemblazer/steemvmd:v0.0.9`](https://hub.docker.com/r/steemblazer/steemvmd/tags) |
| **cosmos/evm** | v0.7.3 → **v0.7.5** |
| **EVM hardfork** | **Osaka** |
| **Bridge duty grace period** | 100 blocks (about 10 minutes) |
| **Oracle slash window** | 100,800 → **14,400 blocks** (about 7 days → about 1 day) |
| **Oracle slash fraction** | 0.1% → **1%** |
| **EVM transaction reversal** | Controlled test: 5 EVM addresses → 1 EVM address |
| **Users and wallets** | Nothing to do |

---

## 1. EVM upgrade: cosmos/evm v0.7.5 and Osaka

SteemVM's EVM comes from **cosmos/evm**. Mainnet runs v0.7.3, released on 3 September 2026. v0.0.9 moves to **v0.7.5**, the latest release, from 20 November 2026. It takes in two security releases at once:

| Release | Date | Security advisories fixed |
|---|---|---:|
| [v0.7.4](https://github.com/cosmos/evm/releases/tag/v0.7.4) | 2 November 2026 | 6 |
| [v0.7.5](https://github.com/cosmos/evm/releases/tag/v0.7.5) | 20 November 2026 | 25 |

The fixes cover the mempool, transaction checks, precompiles, EIP-712 signing, EVM state handling and the JSON-RPC server. Several of them could crash a node or stall the chain on a crafted transaction. What changes for SteemVM:

- **Every EVM transaction is verified before it runs.** An Ethereum transaction now executes only if the EVM's own checks verified it, for the same sender, in the same transaction. It can no longer be slipped in unchecked through another route, such as an authz grant or a governance proposal.
- **Block proposals re-check every transaction.** The validator proposing a block now re-runs the full checks on every transaction, at the block's own height and time. Before, a transaction that had expired since it entered the mempool could still be proposed, rejected by every other validator, and hold up the block.
- **The Osaka hardfork is active** from the upgrade height. It brings Ethereum's latest EVM rules to SteemVM:
  - a gas cap of **16,777,216 (2²⁴) per transaction** (EIP-7825);
  - a new `CLZ` (count leading zeros) opcode;
  - bounds and new gas prices for the `MODEXP` precompile;
  - the `P256VERIFY` precompile at `0x100`, Ethereum's standard for verifying secp256r1 (passkey) signatures.
- **The block gas limit stays unlimited,** so the gas price stays at the oracles' 1 gwei floor.

**For contract developers:** a single transaction can no longer use more than 16,777,216 gas. Ordinary transfers, swaps and contract calls use far less. Only very large deployments or batch calls need to be split.

### Safer nodes

- **A running node holds no account keys.** `steemvmd start` now runs with an empty keyring. Consensus uses the validator's `priv_validator_key.json`, and commands that sign (`tx`, `keys`) run as separate processes. So a node's RPC can never unlock an account.
- **`allow-insecure-unlock` is now off by default.**
- **Custom JavaScript tracers are off by default.** Debug trace queries can no longer run code sent by the caller. Built-in tracers such as `callTracer` still work.

---

## 2. Fairer bridge duty: a grace period for attestations

Every validator's oracle watches Steem and attests to bridge events: deposits, withdrawal payouts and name registrations. An event is confirmed once validators holding 2/3 of the stake have attested. Validators that don't attest are counted as missing their duty, and too many misses get a validator slashed.

**The problem in v0.0.8:** duty was scored in the block where an event was confirmed. A healthy oracle that attested a few seconds after the 2/3 threshold was counted as a miss, even though it had done its job.

**What v0.0.9 changes:**

- **A grace period of 100 blocks (about 10 minutes).** Duty for an event is scored 100 blocks after it is confirmed, not in the block where it is confirmed. Any attestation made within that window counts as a hit. The parameter already existed (`bridge_grace_blocks = 100`); v0.0.9 is the version that applies it.
- **Scored against the validators who owed the duty.** Duty is scored against the validators bonded when the event was confirmed. A validator that joins during the grace period isn't charged for an event it never saw.
- **Late payout attestations are recorded.** An attestation of an already-confirmed withdrawal payout is now recorded, so it counts as well.
- **The oracle clients catch up.** All three oracle clients (Go, Python and JS) now also attest deposits that other validators have already confirmed, if the deposit is less than 24 hours old. They also check Steem **every 15 seconds** instead of every minute.

Users don't see any difference: deposits and withdrawals are confirmed exactly as before. The difference is in how fairly validators are scored.

Code: [`x/oracle/bridge/keeper/oracle_report.go`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/a05d07b540039edc6c6e96c39d74f0791c807a28/x/oracle/bridge/keeper/oracle_report.go)

---

## 3. Proposal 1's slashing relief ends

Governance **proposal 1** eased oracle slashing for a while: a longer window and a smaller penalty. It promised the relief would end with the v0.0.9 upgrade. v0.0.9 keeps that promise.

| Parameter | During proposal 1 | From v0.0.9 |
|---|---:|---:|
| `slash_window` | 100,800 blocks (about 7 days) | **14,400 blocks** (about 1 day) |
| `slash_fraction` | 0.1% | **1%** |

- **Counts restart from zero.** The miss counts collected so far are cleared at the upgrade, because they were collected without the new grace period. No validator is judged under the stricter values for misses from before the upgrade.
- **Governance stays in charge.** If governance changes either value before the upgrade, the upgrade leaves both alone.
- **The result is published in the upgrade block** as one `oracle_slashing_restore` event, so anyone can check it. Code: [`x/oracle/keeper/restore_slashing.go`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/a05d07b540039edc6c6e96c39d74f0791c807a28/x/oracle/keeper/restore_slashing.go)

**Validators: make sure your oracle is healthy before the upgrade.** `./update.sh` moves it to the v0.0.9 client and checks that it stays up. `./fix-oracle.sh` repairs one that is stuck.

---

## 4. First EVM transaction reversal: a rehearsal for consensus-validated reversals

### Why this matters

When a blockchain is hit by an exploit, a hack or a stolen key, its validators face a hard choice. They can let the stolen funds go, or they can **halt the whole chain** and coordinate a fix. Halting stops every user, every transfer and every app, often for hours or days. This has already happened twice on Cosmos chains.

SteemVM wants a better option ready **before** it is ever needed: **validators choose, by consensus, to reverse specific EVM transactions, while the chain keeps running.** v0.0.9 tests that ability on mainnet, with a controlled test.

### The controlled test

Between SteemVM blocks **123,703** and **268,015**, the EVM address `0xde3c86e588cc0760b91f33a14d712e494f150795` sent test transfers, on purpose, to five EVM addresses. v0.0.9 now reverses them: inside the upgrade block, it moves what is still at those five addresses back to `0xde3c86e588cc0760b91f33a14d712e494f150795`.

The reversal works the way it would have to in a real incident. It needs **no signature or approval from the receiving addresses**: the funds move because the validators agreed to move them, not because the holder sent them back.

It works **only from EVM address to EVM address**:

- **From:** five fixed EVM (`0x…`) addresses.
- **To:** one EVM address, `0xde3c86e588cc0760b91f33a14d712e494f150795`, the address that sent the test transfers.
- **Nothing else is touched.** No other account, no validator or stake, no bridge record, and nothing on Steem or in svm.bank.

### What gets moved

| From (EVM address) | Asset | Most it can move |
|---|---|---:|
| `0x958AF6FF5e986257dAAA520beC5C4691Fb176B54` | SHERPA | 50,415,000 |
| `0x958AF6FF5e986257dAAA520beC5C4691Fb176B54` | STEEM | 11.585 |
| `0xDf9e98D33b47eC70378c0964752b58beBdF85D96` | STEEM | 44.664 |
| `0x310DadD6D1342514FaEBA133D7Ed23840b91cA56` | STEEM | 32.191 |
| `0xfe0091fee3EA1d957f781980A0D7197fEef0c81a` | STEEM | 19.843 |
| `0xC8d8c0d8A030419dCfb5b0c6c5F9AE5bBF8E4d61` | STEEM | 49.999 |
| **Total** | | **158.282 STEEM and 50,415,000 SHERPA** |

SHERPA is the ERC-20 token at `0x6103286f7e807a9E582EDB35c503D0ee7851DE58`. The exact amounts, to 18 decimals, are in [`app/evm_reversal.go`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/a05d07b540039edc6c6e96c39d74f0791c807a28/app/evm_reversal.go), and the upgrade step that runs it is in [`app/upgrades.go`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/a05d07b540039edc6c6e96c39d74f0791c807a28/app/upgrades.go).

### The rules it follows

- **Capped at what was received.** Each address gives back at most what it received from `0xde3c…0795`, less anything it sent back and anything it paid in gas. If it holds less, only what it holds is moved.
- **It doesn't follow funds onward.** Funds that went on to other addresses stay where they are. Only the five listed addresses are touched.
- **SHERPA moves through its own contract.** The upgrade calls the token's own `transfer` function, so the contract's rules and records apply exactly as for any transfer. The upgrade checks that `0xde3c…0795` received exactly the expected amount.
- **Nothing is created or destroyed.** It's a transfer, so STEEM supply doesn't change, and the bridge's backing on svm.bank is unaffected.
- **It can never stop the chain.** Each transfer runs on its own and is saved only if it succeeds. One that can't be made is logged and skipped, and the upgrade carries on.
- **It runs only on mainnet.** It checks the chain ID (`SteemVM-Manaslu-81630`) and does nothing on any other chain.
- **History isn't rewritten.** Past blocks and transactions stay exactly as they were. The reversal is a new transfer in the upgrade block. Each transfer emits one public `evm_tx_reversed` event with the asset, sender, recipient and amount.

### What the test proves

Because the transfers were made on purpose, no real user is at risk, and the whole process can be checked end to end on mainnet. It tests every step a real reversal would rely on:

- **Approved by governance.** The reversal ships only if stakers vote for the v0.0.9 proposal.
- **Executed by every validator independently.** Each node runs the same reversal from the same open code.
- **Validated by consensus.** The upgrade block is committed only if validators holding at least 2/3 of the stake compute exactly the same result. A node that computes anything different can't take part in that block.
- **No chain halt.** The reversal runs inside the normal upgrade. Blocks keep coming, and every other account, transfer and contract carries on as usual.
- **Recorded in public.** Every movement is an event anyone can check.

**If a real incident ever happens,** validators will already have a tested path: list the affected EVM transactions, vote, and reverse them in place, without stopping the chain for everyone else. In this release the addresses and amounts are fixed in the code. Any future reversal needs its own decision by governance and validators. It never happens automatically.

---

## 5. How v0.0.9 was tested

Before this post, v0.0.9 was rehearsed on a **copy of live mainnet state** at block **410,427**. The copy ran the real v0.0.8 → v0.0.9 upgrade:

| Check | Result |
|---|---|
| Upgrade runs at the scheduled height, and blocks continue afterwards | ✅ |
| Same state on every run (deterministic app hash) | ✅ |
| Reversal: 50,415,000 SHERPA and 158.282 STEEM back to `0xde3c…0795`, from 5 addresses | ✅ |
| Reversal: total STEEM supply unchanged (91,939.538 before and after) | ✅ |
| Reversal: six `evm_tx_reversed` events, each exactly once | ✅ |
| Slashing relief ends: window 14,400, fraction 1%, 13 miss counts cleared | ✅ |
| EVM transfers and contract calls work on v0.7.5, with Osaka active | ✅ |
| Late bridge attestations within the grace period count as hits | ✅ |
| Validator attestations stay fee-free | ✅ |
| Full test suite | ✅ |

The amounts moved at the real upgrade are whatever the five addresses hold at that block, up to each cap. In the rehearsal every address still held its full cap.

The new `update.sh` was tested on a test network: staging the upgrade early, recovering a node halted at the upgrade height, and switching versions at the height. It was also tested moving oracles to the new client.

---

## 6. What you need to do

### Validators

The v0.0.9 images are published on Docker Hub. Run this in your SteemVM folder (the repository you installed from) **before the upgrade height**. You can run it now, before the vote ends:

```sh
git fetch origin
git checkout release/v0.0.9
./update.sh --stage v0.0.9
```

**Switch branches with `git checkout` first.** Don't pass the branch to your current `./update.sh`: the v0.0.8 script is an older design and would reset and re-sync your node.

That's all:

- **It stages v0.0.9 for Cosmovisor.** Your node keeps running v0.0.8 and switches to v0.0.9 on its own at the upgrade height. No reset, no resync, no downtime beyond the switch itself.
- **It moves your oracle to the v0.0.9 client right away.** The new oracle works with both v0.0.8 and v0.0.9. The script checks that it stays up and shows its logs if it doesn't.
- **It's safe to run again.** If your node stopped at the upgrade height without v0.0.9, running `./update.sh` puts it on v0.0.9 and starts it again.
- **Resync only if your node is broken:** `./update.sh --resync`. A healthy node never needs it.

Then **vote on proposal #2**, and keep your oracle healthy. From v0.0.9, slashing is back to 1% per 1-day window.

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd tx gov vote 2 yes \
  --from <your-key> --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 \
  --gas-prices 1000000000asteem -y
```

The full upgrade guide is section 13 of [`Instructions/README.md`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/release/v0.0.9/Instructions/README.md#13-updating-to-a-new-release).

### Delegators

Nothing to do with your stake. Please **vote** on proposal #2. If you don't, your validator's vote counts for your stake.

### Users and developers

Nothing to do. Balances, addresses, MetaMask settings and contracts all stay the same. Developers: one transaction can now use at most 16,777,216 gas, and Osaka's `CLZ` opcode and `P256VERIFY` precompile are available.

---

## Links

- Code: [`release/v0.0.9`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/tree/release/v0.0.9), main commit [`a05d07b`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/commit/a05d07b540039edc6c6e96c39d74f0791c807a28)
- All changes since v0.0.8: [compare `release/v0.0.8...release/v0.0.9`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/compare/release/v0.0.8...release/v0.0.9)
- Validator guide: [`Instructions/README.md`, section 13](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/release/v0.0.9/Instructions/README.md#13-updating-to-a-new-release)
- Upgrade script: [`update.sh`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/release/v0.0.9/update.sh)
- Security notes: [`SECURITY.md`](https://github.com/blazeapps007/SteemVirtualMachine-EVM/blob/release/v0.0.9/SECURITY.md)
- Docker images, all tagged `v0.0.9`: [node](https://hub.docker.com/r/steemblazer/steemvmd/tags), [Go oracle](https://hub.docker.com/r/steemblazer/steemvm-oracle-go/tags), [Python oracle](https://hub.docker.com/r/steemblazer/steemvm-oracle-python/tags), [JS oracle](https://hub.docker.com/r/steemblazer/steemvm-oracle-js/tags)
- cosmos/evm releases: [v0.7.4](https://github.com/cosmos/evm/releases/tag/v0.7.4), [v0.7.5](https://github.com/cosmos/evm/releases/tag/v0.7.5)
- Network stats: [SvmApp](https://www.svmapp.com/)

---

v0.0.9 is SteemVM's first in-place upgrade, and the first time the validators carry out an EVM transaction reversal together, in the open. Thank you to every validator and delegator. Please vote on proposal #2!

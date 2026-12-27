# SteemVM EVM Bridge: Specification

**Status:** Draft 9, 27 December 2026. New since draft 8: a shorter launch (§12), and USDC and WBNB from BNB Chain on the first token list (§2.2). New in draft 8: two thirds of the weight can replace the validator set on BNB after 28 days, a set signed by 90% survives a pause, and a set's number contains the time it was made (§3.1). It describes the code on branch `release/v0.0.9a`:
contracts in `contracts/evm-bridge/` (a submodule: <https://github.com/blazeapps007/evm-bridge>), the Go oracle in `oracle/go/evmbridge/`.
Internal audits on 23 and 24 December 2026 (in the contracts repository, `audits/`), with the state of each fix in `FIXES.md` there. Nobody has audited the fixes from the second one. No independent audit. On mainnet since 27 December 2026, closed until the validators open it; addresses in `DEPLOYMENTS.md` there.
**Phase 1 (`v0.0.9a`):** STEEM, SBD and SHERPA from SteemVM and USDC and WBNB from BNB Chain (56), with contracts on the running v0.0.9 chain.
Validators can list more tokens from either chain by vote.
**Phase 2 (`v0.0.9b`):** the SteemVM side moves into the chain, with slashing.

---

## 1. Overview

- A token is **locked on its home chain**. The same amount exists on the other chain, with the same decimals: STEEM,
  SBD and SHERPA are locked on SteemVM and become `wSTEEM`, `wSBD` and `wSHERPA` on BNB Chain. USDC and WBNB are locked on BNB Chain and become `bnb.USDC`
  and `wBNB` on SteemVM. Returning them burns them and releases the original.
- **Only listed tokens** can cross. The list starts with those five, and only a validator vote (7500) changes it.
- **Validators sign, messengers deliver.** Every signature is stored on SteemVM.
- Validator weights follow stake. They sum to 10000, and **7500** is needed for everything except pausing (**6700**). Two thirds (**6667**) can also replace the validator set on BNB, but only after 28 days (§3.1).
- **No owner keys, no guardians.** Settings and the contracts' code change only by validator vote.
- Messengers (called relayers in earlier drafts) are validators that switched that on. They carry signed messages from SteemVM to BNB Chain.
  They are listed in the contracts and earn fees.
- **Coming to SteemVM is free** and needs no messenger: validators see it on BNB themselves. **Going to BNB costs 0.10%** of the amount, plus STEEM for the gas (§4.1).
- **There is no slashing in phase 1.** Users trust that validators with 7500 weight don't collude and don't lose their keys,
  as with svm.bank. A pause is what stops a thief (§9).

Not goals: a light client, native BNB (its ERC-20 form, WBNB, can be listed), and tokens that change balances by themselves or take a
fee on transfers.

## 2. Contracts

| Chain | Contract | Job | Code size |
|---|---|---|---|
| SteemVM | `SvmBridgeCustody` | Holds locked STEEM, SBD, SHERPA, later tokens and all fees, and counts withdrawals. Mints and burns wrapped tokens from BNB. Enforces each cap and daily limit itself. Obeys one controller | 7.2 KB |
| SteemVM | `SvmBridgeHub` | Transfers, signatures, confirmations, messengers. The controller in phase 1. Holds no funds | 23.0 KB |
| SteemVM | `SvmBridgeFees` | What sending costs, and who is owed what. Holds no funds | 5.6 KB |
| SteemVM | `SvmBridgeVotes` | What was proposed, and which votes still count | 9.6 KB |
| SteemVM | `SvmBridgeTokens` | The token list, and the minimums | 14.0 KB |
| SteemVM | `SvmBridgeSets` | Bridge keys and validator sets, computed from the staking precompile `0x…0800` | 12.4 KB |
| SteemVM | `SvmBridgeRpcs` | The shared list of BNB RPC addresses | 4.2 KB |
| BNB | `BridgeMinter` | Checks signatures, mints and burns. Holds no funds | 23.4 KB |
| BNB | `BridgeVault` | Holds tokens whose home is BNB: USDC, WBNB and later ones. Also creates the wrapped tokens. `BridgeMinter` is its only controller | 6.9 KB |
| Both | `WrappedToken` | `wSTEEM` ("SteemVM STEEM"), `wSBD` ("SteemVM Steem Backed Dollars"), `wSHERPA` ("SteemVM Sherpa") on BNB; `bnb.USDC` ("USD Coin (BNB Chain)"), `wBNB` ("Wrapped BNB (BNB Chain)") on SteemVM. Later ones follow the same pattern. OpenZeppelin 5.7 ERC-20 with permit (the permit label is the name, or the symbol if the name is over 31 bytes). On BNB only `BridgeMinter` mints and burns; on SteemVM only custody. The one contract that can't be upgraded | 3.4 KB |
| Both | `BridgeProxy` | The fixed address in front of each of the nine contracts above (§2.3) | 1.6 KB |

`SvmBridgeVotes`, `SvmBridgeSets`, `SvmBridgeRpcs` and `SvmBridgeTokens` are separate only because one contract may not exceed 24 KB (24,576 bytes).
Only the hub can change them, apart from proposing a vote, registering a bridge key and describing a token.
In `SvmBridgeFees`, accounts also choose where their own fees go, and validators report what a delivery costs.

Only the x/gov module address (`0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2`, which has no private key) can change custody's
controller or retire the hub, so either takes a chain upgrade.

### 2.1 Every write function

Anything not listed doesn't exist: no admin withdrawal and no arbitrary call. Upgrades are in §2.3.

**`SvmBridgeHub`**

| Function | Who | Notes |
|---|---|---|
| `bridgeOut(asset, to, amount, messengerFee)` | Anyone | Asset 0 = STEEM, 1 = SBD, 2 = SHERPA, 3 = USDC, 4 = WBNB. The bridge fee comes off `amount`. The messenger fee is always STEEM, sent with the call, and must be at least the current one. For other tokens from SteemVM, first approve the **custody** contract. Wrapped ones are burned and need no approval |
| `raiseMessengerFee(id)` | Anyone | Adds the STEEM sent to a waiting transfer's fee |
| `payOut(minter, number)` | A validator, or the recipient as a backup | Pays a finalized return, once |
| `start()` | Anyone, once | Makes set 1 from the live stake. The caller has no say in it. Validators without a bridge key are listed under their operator address |
| `signWithdrawals`, `signSet` | Anyone, with a validator's signature (active or pending set) | Stores signatures. What counts is who signed, not who sends. One that's stored already changes nothing |
| `signAction(number, sig)` | The same | Votes for a proposal. The same signature is the proof on BNB. So a validator whose bridge key was robbed of its STEEM can still vote to pause, from its operator address |
| `applyVote(number)` | A validator or listed messenger | Puts a passed vote into effect on SteemVM |
| `describeRpc(provider, url)` | A validator | Records an address so it can be voted on |
| `confirmReturns`, `confirmDeliveries`, `confirmActions`, `confirmSetUpdate` | A validator | Reports what happened on BNB |
| `startSetUpdate()` | A listed messenger; any validator after twice the interval, or after an hour if the last one isn't signed (§3.1) | Weights come from live stake; nobody can supply numbers. Works while paused |
| `registerMessenger()`, `leaveMessenger()` | A validator, for its own operator address | |
| `dropMessenger(messenger)` | A validator | Only if that messenger's validator is jailed or not bonded |
| `claimFees(account, asset)` | A validator, the account itself or its payee | Always paid to the account's payee |
| `retire()` | Gov address | Phase 2 |

**`SvmBridgeVotes`:** `propose(kind, target, value)` (a validator, with its bridge key or its operator address); the rest is for the hub only.
**`SvmBridgeFees`:** `reportFee(fee)` (a validator); `setPayee(payee)` (anyone, for their own fees only; a validator uses its operator key, so a stolen bridge key can't redirect them);
`setTreasury(next)` (only the treasury itself); the rest is for the hub only. `quote(amount)` tells an app what arrives and what it costs.
**`SvmBridgeSets`:** `registerBridgeKey(operator, v, r, s)`, sent by the bridge key with the operator's signature.
**`SvmBridgeTokens`:** `describe(token)` (a validator: records a token so it can be voted on); `list`, `setOpen`, `setMinAmount`, `setMinUsd`, `setPriceFeed`, `setPriceRate` (hub only). `minimumOf(asset)` is what a transfer to BNB needs right now.
**`SvmBridgeCustody`:** `addAsset`, `lock`, `release`, `addFees`, `payFee`, `setCap`, `setDailyLimit`, `cancelRaises` (controller only);
`setController` (gov address only); `claim(to)` (anyone, for STEEM a payout couldn't deliver to them, §5).

**`BridgeMinter`**

| Function | Who | Weight |
|---|---|---|
| `returnTokens(asset, amount, svmRecipient)` | **Anyone.** Burns the caller's own wrapped tokens | — |
| `depositTokens(asset, amount, svmRecipient)` | **Anyone.** Locks the caller's own tokens; only for tokens whose home is BNB. First approve the **vault** | — |
| `deliver`, `addToken`, `queueSetting`, `queueUpgrade` | A listed messenger | 7500 |
| `updateValidatorSet` | A listed messenger | 6667, 7500 or 9000. That decides how long the set waits and whether a pause stops it (§3.1) |
| `addMessenger`, `removeMessenger` | A listed messenger, or the messenger it's about | 7500 |
| `pause` | A listed messenger, or any key in the current validator set | 6700 |
| `unpause` | A listed messenger | 7500 after the wait, or 9000 at once. With 9000 also while BNB runs, for a pause that never got there |
| `applySetting(nonce)`, `applySet()`, `applyUpgrade()` | A listed messenger | Already signed; only after their wait |

**`BridgeVault`:** `lock`, `release`, `createWrapped` (`BridgeMinter` only).

**Every `BridgeProxy`:** `upgradeCode(code)` (the hub on SteemVM or `BridgeMinter` on BNB, when a vote passed; on SteemVM also the gov address). `proxyRights()` shows who that is.
Each contract also has `init`, which ran once at deployment, and `onUpgrade`, which runs once per upgrade.

`snapshot(firstReturn, firstDelivery, max, nonces)` returns everything an oracle follows in one request: set, pause state, every
token's supply or locked amount, returns, deliveries and carried actions, all from the same block.

### 2.2 The token list

A token is **its home chain's ID and its address there**, for example `81630:0x6103286f7e807a9E582EDB35c503D0ee7851DE58` (SHERPA) or
`56:0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` (USDC on BNB Chain). Each listed token has one number, the same on both chains. Transfers carry only that number, never a
name or an address, so a fake token with the same name can't get in.

| Home | Locked in | On the other chain | User sends it away with | And back with |
|---|---|---|---|---|
| SteemVM | `SvmBridgeCustody` | `w<SYMBOL>`, like `wSTEEM` | `bridgeOut` | `returnTokens` |
| BNB | `BridgeVault` | `bnb.<SYMBOL>`, like `bnb.USDC`. The chain's own coin: `wBNB` | `depositTokens` | `bridgeOut` |

Both kinds use the same messages, confirmations, messengers and limits.

**Why `bnb.`:** other chains have a USDC too. If SteemVM is connected to another one later, its USDC gets that chain's prefix and is a separate token. The names can't be changed after the deployment.

**The first list**

| Number | Token | Home | Address there | On the other chain |
|---|---|---|---|---|
| 0 | STEEM | SteemVM | the gas coin | `wSTEEM` |
| 1 | SBD | SteemVM | `0x0000000000000000000000000000000000000901` | `wSBD` |
| 2 | SHERPA | SteemVM | `0x6103286f7e807a9E582EDB35c503D0ee7851DE58` | `wSHERPA` |
| 3 | USDC | BNB | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | `bnb.USDC` |
| 4 | WBNB | BNB | `0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c` | `wBNB` |

**Names on SteemVM:** the ERC-20 form of a chain's own coin gets a `w`, like `wBNB`; every other token from there gets the chain's short form, like `bnb.USDC`, because other chains have a USDC too. The token list knows the coin by its address (`remoteNames`), so another token that calls itself WBNB becomes `bnb.WBNB`.

The token list creates `bnb.USDC` and `wBNB` during the deployment. Custody is deployed before it and gets their addresses worked out in advance; the token list refuses to start if they differ.

**Adding a token**
1. A validator runs `bridge add-token <chain id> <address> <cap> <daily limit> <minimum>`. Its oracle reads name, symbol and decimals from
   the real contract (its own node for SteemVM, two providers for BNB), records the description and votes for its hash.
2. Others run `bridge approve <number>`. The command reads the contract again and refuses to vote if anything differs.
3. At 7500, a messenger carries it to BNB. `addToken` checks the hash against the signatures and, for a token from BNB, its decimals. For a
   token from SteemVM the vault creates the wrapped token.
4. Oracles confirm it, after checking that BNB uses the address SteemVM worked out itself (CREATE2, with the token's number as
   salt). The hub then lists it, and transfers open on both chains with the token's own limits.

**Closing a token** (`bridge close-token`, 7500, at once) stops new transfers away from its home. Transfers on their way, and the way
home, always go on. `bridge open-token` reverses it. A token never leaves the list and its number is never used again.

**Refused by the contracts:** more than 50 tokens, a token listed already, a wrapped token of this bridge, more than 18 decimals, and at transfer time any token
that delivers less than was sent.

**Check before voting:**
- Who can create more of it, freeze it or change its code. SHERPA's contract has a minter role: whoever holds it can create SHERPA. The
  bridge stays fully backed, but the price is their responsibility. USDC on BNB Chain is Binance's own version, not Circle's:
  Binance can create more of it and replace its code. WBNB can't be changed by anybody.
- **A token from BNB puts outside money at risk.** The validators' whole stake was worth about $5,700 on 27 December 2026, and nothing
  punishes a false signature yet. So whoever holds USDC or WBNB on the bridge trusts the validators with it.

### 2.3 Upgrades

Each contract is a fixed address (`BridgeProxy`, ERC-1967) that holds the storage and the funds and runs code kept elsewhere. Validators can replace that code by vote. Addresses, balances,
approvals, open transfers and signatures stay as they are.

1. Anyone deploys the new code. Nothing uses it yet.
2. A validator runs `bridge upgrade <contract> <address of the code>`. The contracts are `hub`, `custody`, `votes`, `sets`, `rpcs`, `tokens`, `fees`, `minter` and `vault`.
3. Others run `bridge approve <number>`. At 7500 the vote passes and **waits 48 hours**: on SteemVM from then, on BNB from when a messenger carries it there.
4. A messenger or oracle puts it into effect.

**What protects it**
- **Nobody can upgrade alone.** There is no admin key, and the deployer has no rights. The gov address can also upgrade the SteemVM side, but has no private key: only a chain
  upgrade can act as it. That's the way out if a faulty hub can't upgrade itself.
- **The oracle checks the code before it votes.** The contracts take no constructor arguments, so the same source always gives the same code. Each oracle release carries the SHA-256
  of all nine (`oracle/evmbridge/code.json`), and `upgrade` and `approve` refuse any other code. `--unpublished` overrides that, for operators who checked the code themselves.
- **Everyone sees it coming.** Every oracle logs a warning each hour until the upgrade takes effect. If the operator doesn't know about it: `bridge pause`.
- **A pause ends every upgrade proposed before it,** also one already waiting on BNB. Upgrades proposed after the pause work while it lasts, so a broken contract can be repaired.
- **An upgrade waiting on BNB that SteemVM's validators didn't pass raises the alarm** (§9), and the oracles pause.
- **Cancel:** `bridge upgrade <contract> cancel` votes for the code in use. On BNB only one upgrade waits at a time: a newer one for the same contract replaces it, one for the other contract has to wait.
- **Releases follow one another.** Every contract's code carries its name and a release number (`bridgePart`, `bridgeRelease`). A contract accepts only code of its own name with the next number, so an old release with a known mistake can't come back. Only the gov address may
  go back. Ordinary accounts that delegate to such code (EIP-7702) are refused too.
- **`BridgeMinter` tries its successor first.** After an upgrade of its own code it asks the new code to check a set and to refuse a wrong signature. If that fails, the upgrade fails: nothing else could repair a `BridgeMinter` that no longer knows its validators.
- **Oracles first, contracts second.** Validators can only vote for code their oracle knows, so they update it before the vote, and it runs against the old contracts until the upgrade is over. Every oracle therefore reads the release
  before as well. In release 2 that's the waiting validator set, which had no level in release 1.
- **Upgrade order for release 2:** `BridgeMinter`, then the hub and `SvmBridgeSets`, close together. Transfers go on. New validator sets wait until all three are done, because their numbers changed.
- **Storage may only grow at the end.** `contracts/evm-bridge/check-storage.sh` compares it with the last release, and also what the stored values mean: the order of enums, the constants and the names of hashed places.

Wrapped tokens can't be upgraded: holders of wSTEEM keep a plain ERC-20 whose rules never change. Only what mints it can.

## 3. Validators and weights

- **Bridge key.** Each validator registers a separate key, once, signed by its operator key. It signs and reports, so the bridge
  never shares a transaction sequence with price votes. It can be replaced the same way. A new key counts in sets made in a later block than its registration.
- **At most 50 members.** If more validators are bonded, only the 50 with the most stake count, and 7500 is 75% of theirs. A transaction has room for about 90, and anybody can start a validator.
- **Weights** use the svm.bank algorithm (`oracle/go/multisig/apportion.go`, largest remainder, minimum 1, ties by address), without
  Steem's 40-member limit. The hub computes them on chain.
- **All bonded validators count, registered or not.** An unregistered one is listed under its operator address. So 7500 always
  means 75% of all stake.
- A jailed validator keeps its weight for 14,400 blocks (about 24 hours), counted from the block of the jailing.

### 3.1 Updating the set on BNB

Needed when a validator joins or leaves, or a weight moves more than 50 points; at most once a day.

1. A messenger calls `startSetUpdate`. The hub computes the new set. If the validators don't sign it within an hour, because stake or a key changed right afterwards, any **other** validator may start the next one at once. Whoever started the unsigned one can't start one early for 2 days.
2. Oracles compute the weights from stake at that block and sign if none differs by more than 50 points: stake can move within the same
   block. The **current** set signs.
3. A messenger calls `updateValidatorSet` on BNB, where the set waits. How long depends on the weight that signed it:

   | Weight | Wait | A pause |
   |---|---|---|
   | 9000 (90%) | 6 hours (suggested value) | doesn't stop it |
   | 7500 (75%) | 6 hours | deletes it |
   | 6667 (two thirds) | 28 days | deletes it |

   Only a set with more weight takes the place of the one that waits, or with 9000 also one that was made later. More signatures for the same set can only shorten its wait. BNB refuses a set 14 days after it was made.
4. A messenger calls `applySet`.
5. Oracles confirm it once final. Either the old or the new set can confirm, so a handover can't get stuck when over 25% left, but only a
   set the old one signed with 6667. With less than 7500, SteemVM also accepts it only 28 days after it was made.

**Why the wait:** whoever steals keys with 7500 weight could otherwise install a set of its own at once, and the validators could never pause BNB
again. Now their oracles see a set SteemVM never made, and pause (§9).

**Why two thirds are enough after 28 days:** without that, validators with over 25% who are gone for good would lock the bridge, and nobody could repair BNB's side. All that time everyone can see the set, 67% can stop it with a pause, and a set
signed by 75% takes its place. While it waits, nothing else reaches 7500, so transfers stand still. The set follows live stake: validators that left or are jailed drop out of it. **One with over 25% that stays bonded and only refuses to sign for the bridge stays in it,** and still has to be dealt with by a chain upgrade on SteemVM's side.

**Why a pause doesn't stop a set signed by 90%:** a thief with 67 to 89% of the keys could otherwise delete the owners' new set again and again. The owners still have their keys too, so they can reach 90%. A thief with 90% has that advantage as well.

Set updates **work while paused**, so stolen bridge keys can be replaced: register new keys, update the set, then unpause.

**A set's number** (`nonce`) is `createdAt << 32 | number`, like a vote's (§6). The numbers follow each other without gaps, on both chains.

**When messengers carry it:** at once with 9000, 10 minutes after it reached 7500, and an hour after it was made with 6667. If `setInterval` is short, as on a test network, it's a quarter and half of that interval instead, so a set
is carried before the next one can replace it.

## 4. SteemVM to BNB

1. The user calls `bridgeOut`, one transaction with both fees. Custody locks the amount (or burns a wrapped token) and gives it an id. The id counter lives in custody and never resets.
2. Oracles read the request **from their own node**, compute the digest themselves and store signatures.
3. At 7500, messengers take turns (§7). One calls `deliver`; the contract mints to the user (or
   releases from the vault).
4. Oracles confirm the delivery once BNB has finalized it. Only then are the fees booked.

There is **no refund or cancel**: a signature never expires, so a refunded transfer could be paid twice. A transfer over a limit
waits. The user can raise the fee.

Lowering a daily limit below a transfer that is already on its way holds that transfer until the limit is raised again. `bridge set-daily-limit`
counts such transfers and warns first.

### 4.1 Fees

| Fee | How much | Paid in | Who gets it |
|---|---|---|---|
| **Bridge fee** | 0.10% of the amount | The token itself, taken off the amount: 100 SBD sent, 99.9 arrives | 25% treasury, 25% validators by weight, 50% the messenger that delivers |
| **Messenger fee** | The gas for a delivery on BNB, plus 10% | STEEM, on top, in the same transaction | The messenger that delivers |

Example for 1,000 STEEM: 999 wSTEEM arrive. Of the 1 STEEM fee, the treasury gets 0.25, the validators share 0.25 and the messenger gets 0.5, plus the messenger fee.

- **Coming from BNB is free.** The user pays only BNB's own gas.
- **The messenger fee follows the gas price.** Every oracle works out what a delivery costs: gas × BNB's gas price × STEEM per BNB, plus 10%. The gas price is the
  middle answer of all RPC providers, and messengers pay that same price, so the fee covers the gas. The oracle reports it
  on SteemVM when it has moved by more than 10%, or after 12 hours. The fee is the **middle report by weight**, so nobody with less than half the reporting weight can move it far.
  Reports count for one day, and the fee changes only while validators with 6700 weight have reported; otherwise the last one stays. It at most **doubles per hour**; until it has caught up, the oracles report again each hour.
- **A transfer that pays less is refused** (`FeeTooLow`). An app should read `quote(amount)` and add a little, in case the fee rises before the transaction lands.
  This also ends free transfers that fill a cap.
- **Payment is automatic.** Each oracle collects its own validator's fees (STEEM once an hour from 0.1 on, other tokens once a day), and they take turns collecting the treasury's.
  Anything can also be claimed by hand.
- **The validators' part goes to their operator addresses,** by weight in the current set, not to their delegators. `ORACLE_BRIDGE_PAYEE` names another address.
- **The bridge fee changes** only by vote (7500, then 48 hours) and can never be over 1%. The shares are fixed in the contract.
- **The treasury** is `0x3d99EEeC9AdffE404d99369507F760291Ff4Aa7B`. Only that address can name its successor.
- **Messengers pay the gas for validator sets, settings and upgrades themselves.** It's part of the job, and their half of the bridge fee has to cover it. There are few of them: at most one set a day.

### 4.2 Minimum per transfer

A transfer to BNB must be worth at least **$5** (`TooSmall(least)` says how much is needed). At the prices of 24 December 2026:

| Token | Its price | $5 is about |
|---|---|---|
| STEEM | SteemVM's price feed, `STEEM/USD_External` | 127 STEEM |
| SBD | SteemVM's price feed, `SBD/USD_External` | 12.8 SBD |
| SHERPA | 0.004 STEEM, fixed until it has a market | 31,800 SHERPA |

- The token list reads the feed itself, from the precompile `0x…0902`. Validators already vote on those prices.
- **Each token has a price rule:** the name of a feed and a rate. Once validators publish a price for SHERPA, `bridge set-price-feed SHERPA <name>` and `bridge set-price-rate SHERPA 1` switch to it. The new
  pair must first be on the price feed's list, which takes a governance proposal and an oracle release.
- **USDC and WBNB have no price feed on SteemVM,** so their fixed minimum counts, in both directions: 5 USDC and 0.012 WBNB ($5.61 at $467 per BNB). If BNB's price moves a lot, validators can change it with `bridge set-min`.
- **Without a price less than a day old,** only the token's small fixed minimum counts (1 STEEM, 0.1 SBD, 100 SHERPA). So a stopped price feed never blocks the bridge, and the messenger fee still covers the gas.
- **Tokens listed later** have no price rule at first, so only their fixed minimum counts.
- **Coming back from BNB** only the fixed minimum counts, so nobody gets stuck with an amount under $5.
- `bridge set-min-usd` changes the $5 (at most $1,000; 0 switches it off).

## 5. BNB to SteemVM

1. The user calls `returnTokens` (the tokens are burned) or `depositTokens` (they're locked). The contract stores a numbered record.
2. Oracles read the record from two providers, once its block is final, and confirm it.
3. At 7500 it's final on SteemVM. **The payout is automatic:** the oracle that completed the 7500 sends it next; if it doesn't, the
   others follow one by one. The recipient can call `payOut` as a backup.

Confirming never pays. A STEEM recipient gets 100,000 gas and no more, so a contract can't burn the oracles' money. If it needs more or refuses, its
STEEM stays in custody until it calls `claim(to)`; everyone else has nothing to claim. SteemVM refuses every payment to a module account, so anything returned to one is stuck,
and oracles don't try.
Payouts run beside everything else, so a slow or hopeless one never holds up the confirmations or the alarm. After three failed transactions for one payout, an oracle tries it only once a day;
after three payouts that failed for one recipient, all of that recipient's wait like that. It always keeps 0.1 STEEM for pause votes and validator sets.

## 6. Votes

A validator first proposes a change on `SvmBridgeVotes`, which gives it a number. Then everyone, the proposer too, signs that number on the hub.
One signature is the vote on both chains.

**The nonce** in the signature is the proposal's creation time and its number: `createdAt << 32 | number`. BNB compares the time with its own
clock, so it doesn't matter how many votes were made on SteemVM.

| Limit | Pause | Everything else |
|---|---|---|
| To reach the threshold | 1 day | 7 days |
| To be carried to BNB, from the proposal | 2 days | 14 days |
| To take effect on SteemVM, from the proposal | At once | 21 days |

BNB also refuses a nonce more than 1 hour in the future. Each validator can propose 10 changes at once, then one every 2.4 hours. Pausing
and unpausing are always possible.

| Kind | Action | On SteemVM | On BNB |
|---|---|---|---|
| 1 | Pause (6700) | At once, when the vote passes | When carried |
| 2 | Unpause (`value` = nonce of the latest pause it lifts) | 48 h after the pause, or at once with 9000 | Same |
| 3, 4 | Cap, daily limit (`target` = asset). A daily limit can't go below the minimum | Lower: at once. Raise: 48 h | Same |
| 5 | Minimum transfer | At once | At once |
| 6, 7 | Add, remove messenger | When confirmed on BNB | At once |
| 8 | Upgrade a contract on BNB (`target` = contract, `value` = its new code) | — | 48 h; also while paused, if proposed after the pause |
| 9 | Add a token (`value` = hash of its description) | When confirmed on BNB | At once; not while paused |
| 10 | Close or reopen a token | At once | At once |
| 20 | Messenger's minimum balance | 48 h | — |
| 24 | Bridge fee (`value` in parts of 10000, at most 100) | 48 h | — |
| 22, 23 | Add, remove an RPC address | 48 h; at once | — |
| 25 | Minimum in dollars (18 decimals) | At once | — |
| 26, 27 | A token's price feed (its name as bytes32), its rate | At once | — |
| 28 | Upgrade a contract on SteemVM (`target`, `value` as for 8) | 48 h; also while paused, if proposed after the pause | — |

- A raise goes first to the chain that pays out, so nothing is locked for a transfer it would refuse: BNB for tokens from SteemVM,
  SteemVM for tokens from BNB. **A pause ends every raise proposed before it,** carried or not, and none can start while it lasts.
- **An unpause names the pause it lifts,** so it can't lift a later one, and pausing twice can always be undone. If only BNB knows the
  latest pause, `bridge unpause` reads it there.
- An old signed action can't undo a newer one: per subject, only higher nonces count.
- Voting for the code in use cancels a waiting upgrade of that contract, at once.
- **A pause ends** every waiting vote about a limit's raise, an RPC address to add, the bridge fee, the messengers' balance and an upgrade: whoever passed it may have used stolen keys.
- **A vote that only BNB can put into effect** (kinds 6 to 9) and that nobody could carry can be proposed again a day after it passed.
- **A price rule needs a price** that exists now. The waits above are the least the contracts accept on SteemVM and BNB Chain; testnets may use shorter ones.
- **Oracles approve only messengers joining and leaving on their own.** Everything else needs the operator's command.

## 7. Messengers

Optional and off by default (`ORACLE_MESSENGER_ENABLED`). A messenger is a validator using its own operator `0x` address, which needs
a little BNB.

- **Joining:** the oracle registers on SteemVM; every other oracle checks that the validator is bonded and that two providers show the
  minimum balance (0.005 BNB); at 7500 a listed messenger carries it to BNB. If none does within 10 minutes, or the list is empty, the new
  messenger carries its own.
- **Turns:** for each item, the listed messengers that hold enough BNB are ordered by
  `keccak256(item, address)`. Each turn lasts 20 seconds (60 on Sepolia) and turns repeat, so only one messenger may send at any moment. A pause has no turns: every messenger sends it at once. If no messenger can,
  any validator in BNB's current set may, from its bridge key; the oracle then moves the gas money there from the operator address.
- **Stand-down:** before sending, the messenger asks two providers, and then checks that it's still its turn. A delivery in any block, final or not, stops everyone else. One provider alone can't stop a pause. If that
  block is dropped, the same messenger goes first again.
- **Safety:** it simulates every transaction and raises the gas price on the same nonce when it isn't mined. Nonce, gas and price are the middle answers of three providers.
- **Daily budget** (`ORACLE_MESSENGER_MAX_BNB_PER_DAY`): it covers transfers whose own messenger fee doesn't pay for the gas. Validator sets and votes have a second one of the same size, so transfers
  can't use it up. A pause has no limit. None of this ever affects price votes, Steem attestations or bridge signing.
- **Leaving:** switch it off. A messenger may carry its own removal. One whose validator has been jailed or unbonded for an hour is removed.
- **Removed by thieves:** a messenger that BNB no longer lists, while SteemVM does, leaves and joins again by itself.
- Users can't deliver their own transfer. If every messenger stops, transfers out wait until one returns.

## 8. Reading BNB

- A record counts only when **two different providers** report it in a **finalized** block. If they contradict each other, or one is stuck, behind or refuses, others are asked until
  two agree; without that, the oracle waits. After a minute of waiting it warns the operator, because it couldn't notice a theft.
- A provider's newest block may be at most 3 minutes old. Its chain ID is checked once.
- The list is on the hub, grouped by provider (company), and at least 3 providers must remain. Names count without case, spaces, dots and dashes, and two names with the same server are one provider.
  Each validator starts from different ones, in an order that follows from its bridge key, so nobody else can work it out. Oracles reload the list every hour. Recording an address
  doesn't change the list; only a vote does. `ORACLE_EVM_RPCS_<chain id>` replaces it for one operator.
- Each reading is a few plain requests per provider: the newest block, the finalized height, then `snapshot`. No log queries: most free RPCs refuse them. An answer may be 5 MB at most and redirects
  aren't followed.

## 9. Limits and safety

- **There is no maximum at launch** (decided 24 December 2026): no cap and no daily limit. Only the minimum counts (§4.2).
- **The contracts can still enforce one,** per token and on each chain: a cap, and a daily limit on **net** flow (rolling 24 hours, in hourly steps). Both start at "none". Validators can set
  them with `bridge set-cap` and `bridge set-daily-limit`: lowering works at once, raising after 48 hours. Custody enforces the release limit whatever the hub says.
- **What that means:** without a limit, whoever holds keys with 7500 weight can mint any amount on BNB, and can release everything custody holds, until the oracles pause. In drills that took 28 to 42 seconds, and one transaction is enough for any amount.
- **Alarm.** Every oracle compares both chains. It looks for a delivery SteemVM never requested, more of a token minted than is locked,
  another contract for a token, **a validator set SteemVM never made**, in use or waiting, **new code nobody voted for** waiting on BNB, and an unpause nobody voted for. Three readings in a row must show it.
  Then the oracle stops signing, stays stopped after a restart, and votes to pause. If its bridge key is empty, the operator address proposes and hands the vote in.
- **After an alarm,** the operator clears it with `bridge clear-alarm`. What was wrong is remembered, so the same things don't raise it again, while anything new does. **Once the bridge is paused,** an
  oracle with an alarm still registers a new bridge key and signs the validator set that brings it in, and nothing else: that's how stolen keys are replaced.
- **A node that is behind** can't raise it: over 30 seconds behind, the oracle doesn't compare; over 2 minutes, it does nothing. The node must also have made a block since the problem was first seen.
- **Replacing a bridge key:** `bridge new-key`, send the new address about 1 STEEM, restart the oracle. The old key stays in `ORACLE_STATE_DIR` and signs only the update that replaces it, and a pause.
- **Pausing** stops new transfers both ways, deliveries, payouts and raises, and deletes a waiting upgrade and a waiting validator set. Signatures, confirmations, new set
  updates and new upgrades go on. A set signed by 90% stays.

| Attack | Result |
|---|---|
| Bridge keys with 7500 weight stolen | The thief can mint and release until the oracles pause, 28 to 42 seconds in drills, with **no limit on the amount** unless validators set one. It can't unpause for 48 hours. Its own validator set must wait 6 hours and its own code 48 hours, and the pause deletes both. If a messenger works with it, it can send its set again, but the owners' set, signed by 90%, takes that place |
| Bridge keys with 9000 weight stolen | As above, but no pause deletes its set. The owners have 6 hours to send one that was made later, signed by 90% too |
| The same thief uses up withdrawal numbers with tiny deliveries | Possible until the pause. The locked funds stay in custody, for a chain upgrade to return |
| One validator floods the votes | Ten proposals, then one every 2.4 hours; pauses still work |
| Validators with 7500 weight collude, or their servers are taken over | Not stopped. They can also replace the code. A chain upgrade can still save what's locked on SteemVM |
| Someone deploys harmful code and asks validators to vote for it | Oracles refuse code that isn't in their release |
| Validators with two thirds collude | They can replace the set on BNB, but only after 28 days in public. With over 25%, they can also hold back transfers all that time, the way home too |
| Validators with over 25% are gone for good | Nothing reaches 7500. The others replace the set after 28 days (§3.1) |
| Validators above 33% refuse to sign | The bridge stands still, also for a new set |
| Validators above 33% refuse to pause | The pause fails |
| Someone fills a cap with transfers, if there is one | Possible, but it needs funds for the whole cap, and every transfer pays both fees |
| One provider or validator reports a wild gas price | Hardly moves the messenger fee: the middle report counts |
| A signature is replayed | Refused: ids and nonces work once, and signatures are bound to one chain and contract |

## 10. Signatures (EIP-712)

Domain for messages carried to BNB: name `SteemVM Bridge`, version `1`, chain id of BNB, address of `BridgeMinter`.
Domain for registering a key: `SteemVM Bridge Hub`, version `1`, chain id 81630, address of `SvmBridgeHub`.

```
Deliver(uint256 id,uint32 asset,address to,uint256 amount)
UpdateValidatorSet(uint64 nonce,address[] signers,uint16[] weights)
Action(uint256 nonce,uint8 kind,address target,uint256 value)
RegisterBridgeKey(address operator,address bridgeKey,uint256 nonce)
```

`v` is 27 or 28 and `s` is in the lower half. In both nonces that go to BNB, the upper half is the time SteemVM made it. The stored set hash is `keccak256(abi.encode(nonce, signers, weights))`; signers ascend.
On BNB, signatures carry the signer's index and must ascend. An RPC address's id is `keccak256(abi.encode(provider, url))`.
A token's hash is `keccak256(abi.encode(token))`, one struct with `uint64 chainId, address token, uint8 decimals, string name, string symbol,
uint256 cap, uint256 dailyLimit, uint256 minAmount`; its action's `target` is the token's number as an address.
`oracle/evmbridge/vectors.json` has weights and digests every client must reproduce. The Go and Solidity tests check it.

## 11. Oracle settings and commands

Settings are in `oracle/.env.example`. Validators' guide: `Instructions/BRIDGE_VALIDATOR_GUIDE.md`. The oracle needs its own node's **EVM JSON-RPC**: the Docker
setup switches it on, a node without Docker needs `[json-rpc] enable = true` in `app.toml`. Its bridge key needs about 1 STEEM for gas, which the oracle sends once from the operator address: a report costs well under 0.001 STEEM. For the messenger
fee it reads two prices that are already on chain, free and without a key: BNB/USD from Chainlink on BNB Chain and STEEM/USD from SteemVM's price feed. If one is missing
or old, it asks the oracle's price source (`ORACLE_PRICE_SOURCE`). Without any price, the validator doesn't report that fee; everything else works.

`steem-oracle-go bridge <command>`: `status`, `address`, `start`, `actions`, `approve`, `pause`, `unpause`, `tokens`,
`add-token`, `close-token`, `open-token`, `set-cap`, `set-daily-limit`, `set-min`, `set-min-usd`, `set-price-feed`, `set-price-rate`, `set-messenger-balance`, `set-bridge-fee`, `add-rpc`, `remove-rpc`, `upgrade`, `new-key`, `clear-alarm`, `verify-deployment`. `run` starts the
bridge without the Steem oracle, for testnets. `approve` shows the vote and asks before it signs; `--yes` skips the question.

A wrong bridge setting stops only the bridge: the oracle logs it every 10 minutes, and price votes and Steem attestations go on.

## 12. Deployment

`contracts/evm-bridge/tool` does this. It saves after every step, so the same command continues after a failure. The deployer keeps no rights.

1. Deploy the code of the seven SteemVM contracts. Work out all proxy addresses from the deployer's nonces, on both chains, and the tokens the vault will create.
2. Deploy the seven proxies on SteemVM, the hub last. Each is set up in the same transaction, so nobody can come first. The hub refuses to start unless the other six belong to it, and the token list unless custody has the same tokens and limits.
3. Call `start`. The hub makes set 1 from the live stake, with every validator under its operator address, because nobody has a bridge key yet.
4. On BNB, deploy the code of `BridgeMinter` and the vault, then the vault's proxy and `BridgeMinter`'s with exactly that set and the same tokens. The deployer must not send anything else on BNB before this.
5. Put the hub's address and the transactions that created the contracts into the oracle release (`oracle/evmbridge/published.json`, written by the tool), and publish it with `deploy.json`.
6. **Validators update their oracle, nothing else.** Each oracle makes and registers a bridge key, funds it once with 1 STEEM from the operator address, and **checks the contracts:** it compares each creation transaction with the released code, shows who can replace the code (only the validators),
   and prints the settings. This matters: a proxy runs what its deployer gives it while it's created, and rights hidden there don't show later.
   The transactions come from the validator's own node, or from a public one if the node doesn't have them any more. Then the hash of the transaction and the address it creates are checked. `bridge verify-deployment` shows the same check to a person.
7. **The bridge starts paused.** An oracle votes to open it only if every check passed: 9000 weight opens it at once, 7500 from 48 hours after the deployment. `ORACLE_BRIDGE_AUTO_OPEN=false` leaves the vote to the operator.
   Oracles do this only for a bridge that was never open. After any later pause, operators vote by hand.
8. Messengers join. With set 2, about 30 hours after the start, the bridge keys take over from the operator addresses. During that change an oracle signs with both keys.

## 13. Phase 2: `v0.0.9b`

- The upgrade handler imports the active set, open withdrawals and signatures into module `x/oracle/evmbridge`, retires the hub, and makes
  the module custody's controller (`CallEVM` as the gov address, as in `app/evm_reversal.go`). Locked funds, token addresses, approvals and
  the BNB contracts don't change. Old returns are read from the retired hub.
- Precompile `0x…0903` keeps the hub's user functions. It must accept STEEM sent with the call, which `0x…0900` doesn't: prototype first.
- Reports become fee-free, governance sets the SteemVM side's settings, and missed duties are scored, switched off at first.
- **Slashing for provably false signatures.** Until then nothing punishes validators who sign for USDC or WBNB that nobody returned. An earlier draft wanted slashing and an independent audit before any token from BNB; both are on the first list by the project's decision of 27 December 2026.

## 14. Testing

The contracts are a submodule, so fetch them first: `git submodule update --init`.

- `contracts/evm-bridge/forge.sh test`: unit, fuzz and invariant tests.
- `go test ./oracle/go/evmbridge`: vectors, provider agreement, turns, saved state, alarm decisions, gas limits.
- `contracts/evm-bridge/testnet/testnet.sh`: a copy of mainnet with five validators (`SteemVM-Testnet-81631`), bridged to a local chain or
  to Sepolia. The testnet binary needs the build tag `bridgetestnet`, which changes the EVM chain ID to 81631; the normal build stays 81630.

## 15. Open decisions

1. **Independent audit:** promised in the published plan. The contracts were deployed without one.
2. **SHERPA's own price:** which market, and who publishes it.
3. **Python and JS validators:** wait for their clients, or run the Go client.
4. **Trading liquidity** on BNB Chain.

# BNB bridge: frontend integration guide

For developers adding the SteemVM ↔ BNB Chain bridge to a web app. It covers two places:

- **Bridge page:** users move tokens between SteemVM and BNB Chain.
- **Validator Tools page:** a validator sees its bridge duties, messenger status, fees and open votes.

The bridge is live since 27 December 2026. All addresses and ABIs here were checked against mainnet that day. How the
contracts work: [SPEC.md](SPEC.md). Full ABIs: `oracle/evmbridge/abi/*.json` in this repository.

## 1. Read this first

These are the things that go wrong if you don't know them.

1. **Never simulate `bridgeOut` with `eth_call`.** It always fails with `NoPrice()` (`0xc149905d`), although the real transaction works.
   So no viem `simulateContract`, `readContract` or `call`, and no ethers `staticCall` for it. Use `estimateContractGas`, which runs it
   like a real transaction and returns the real error.
   *Why:* on SteemVM, `eth_call` charges extra gas for storage access. The contract gives its price lookup 200,000 gas, and inside a
   larger call that isn't enough. Real transactions and gas estimates aren't charged that way.
2. **Read each minimum with its own `minimumOf(asset)` call.** Don't use the `minimum` field of `listed()`, and don't put `minimumOf` in a
   multicall. For the same reason as above, later tokens silently get a value that is far too low (100 SHERPA instead of about 30,000).
3. **Two different tokens are called wSTEEM.** On SteemVM, `0xd478B1e5b35B5Fa09cC461318BB2732d577B1b02` wraps STEEM for SteemVM apps. On BNB
   Chain, `0x0a724597d511A09F6b5DF21826921522F9de9145` is bridged STEEM. They aren't interchangeable. Always write "wSTEEM on BNB Chain" for the second.
4. **The wallet has to change networks.** Transfers to BNB are sent on SteemVM (81630), transfers back on BNB Chain (56). Anything that reads
   from the wallet's provider, like a balance or a receipt, reads from the network selected at that moment.
5. **There is no refund and no cancel.** Once sent, a transfer to BNB stays valid until it's delivered.
6. **All five tokens have 18 decimals**, USDC on BNB Chain too. Still read `decimals` from the token list, because validators can add others.
7. **Don't build browser voting for validators.** From the first validator update on, votes count only when signed with the bridge key on the
   validator's server. Show the command to run instead (§5.4).

## 2. Addresses

| SteemVM (81630) | Address |
|---|---|
| Hub | `0xa18Cac02A3DeF6290e3086C82f9B93ae84566311` |
| Custody | `0xA61A0fb765183D1F61BF235626188Dc9b3A24990` |
| Tokens | `0x5EFb9d0457362750a4b9E959e68602B25F199779` |
| Fees | `0xfaBab854E0938e17114980e9CB979107b9db6F37` |
| Sets | `0x8196d8692FdE201Fe9Ed4998a579a437b3148A70` |
| Votes | `0xcdF52bf97352335249E3F20901716a23F5747eb5` |

| BNB Chain (56) | Address |
|---|---|
| Minter | `0x74F9741dD2369B7eA54357A762f4d997E6b5a49F` |
| Vault | `0xbF55F05A156253971ff7CB176e8914e17b15fa14` |

The contracts are upgradable, but these addresses don't change.

| Asset | Token | On SteemVM | On BNB Chain | Home |
|---|---|---|---|---|
| 0 | STEEM | the gas coin | wSTEEM `0x0a724597d511A09F6b5DF21826921522F9de9145` | SteemVM |
| 1 | SBD | `0x0000000000000000000000000000000000000901` | wSBD `0x987d0545eD4E0BdaFC0606E167e27AccE68C0765` | SteemVM |
| 2 | SHERPA | `0x6103286f7e807a9E582EDB35c503D0ee7851DE58` | wSHERPA `0xFee443DC627a9fd1A20DDc25085C78BC8CA26667` | SteemVM |
| 3 | USDC | bnb.USDC `0x65Ba9B69c3b97E671cDc73A1A2De98F29F41d768` | USDC `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | BNB |
| 4 | WBNB | wBNB `0xb7C46e32bCf50d2bE3EE3556e3B8c6A2f6f8363d` | WBNB `0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c` | BNB |

Hardcode the contract addresses. Read the tokens from `listed()`, so that a token added by a vote appears by itself:
`row.svmToken` (zero = STEEM itself), `row.remoteToken`, `row.info.chainId` (its home), `row.open`.

**Networks**

| | SteemVM | BNB Chain |
|---|---|---|
| Chain ID | 81630 (`0x13ede`) | 56 (`0x38`) |
| RPC | `https://evm.steemvmscan.com` | see below |
| Explorer | `https://evmscan.steemvmscan.com` | `https://bscscan.com` |
| Coin | STEEM, 18 | BNB, 18 |

Free BNB endpoints that accept requests from a browser (tested with a web origin): `https://bsc-dataseed.bnbchain.org`,
`https://bsc-rpc.publicnode.com`, `https://bsc-dataseed1.defibit.io`, `https://bsc.rpc.blxrbdn.com`, `https://binance.nodereal.io`. Use several
through viem's `fallback`. Most limit `eth_getLogs`; nothing in this guide needs logs on BNB.

## 3. ABIs

Everything both pages need, for viem's `parseAbi`.

```ts
export const structs = [
  "struct Token { uint64 chainId; address token; uint8 decimals; string name; string symbol; uint256 cap; uint256 dailyLimit; uint256 minAmount; }",
  "struct Row { Token info; address svmToken; address remoteToken; uint256 minAmount; bool listed; bool open; }",
  "struct Listed { uint32 asset; Row row; uint256 minimum; }",
  "struct Withdrawal { uint32 asset; address sender; address to; uint64 createdAt; bool delivered; address messenger; uint256 amount; uint256 bridgeFee; uint256 fee; }",
  "struct ReturnState { uint32 asset; address to; bool paid; uint64 finalizedAt; address finalizedBy; uint256 amount; }",
  "struct MessengerInfo { uint8 status; uint256 lastVote; uint256 openVote; }",
  "struct Sig { uint16 index; uint8 v; bytes32 r; bytes32 s; }",
  "struct Action { uint8 kind; address target; uint64 createdAt; uint64 passedAt; bool applied; bool carried; uint256 value; }",
  "struct SetData { uint64 nonce; uint64 height; uint64 createdAt; address[] signers; uint16[] weights; address[] operators; }",
  "struct Return { uint32 asset; address sender; address to; uint64 blockNumber; uint256 amount; }",
  "struct Asset { address token; bool home; bool open; address svmToken; uint256 cap; uint256 dailyLimit; uint256 minAmount; }",
] as const;

export const hubAbi = parseAbi([
  ...structs,
  "function bridgeOut(uint32 asset, address to, uint256 amount, uint256 messengerFee) payable returns (uint256 id)",
  "function raiseMessengerFee(uint256 id) payable",
  "function payOut(address minter, uint256 number)",
  "function claimFees(address account, uint32 asset)",
  "function paused() view returns (bool)",
  "function withdrawal(uint256 id) view returns (Withdrawal)",
  "function withdrawalDigest(uint256 id) view returns (bytes32)",
  "function actionDigest(uint256 number) view returns (bytes32)",
  "function signaturesOf(bytes32 digest) view returns (address[] signers, Sig[] sigs, uint64 reachedAt)",
  "function returnState(address minter, uint256 number) view returns (ReturnState)",
  "function messengers() view returns (address[] list, MessengerInfo[] infos)",
  "function messengerMinBalance() view returns (uint256)",
  "event WithdrawalRequested(uint256 indexed id, uint32 indexed asset, address indexed sender, address to, uint256 amount, uint256 bridgeFee, uint256 fee)",
  "error IsPaused()", "error IsRetired()", "error NotStarted()", "error BadAmount()", "error Unknown()", "error AlreadyDone()",
  "error BadToken()", "error Closed()", "error NoPrice()", "error TooSmall(uint256 least)", "error BadRecipient()",
  "error FeeTooLow(uint256 needed)", "error CapExceeded()",
]);

export const tokensAbi = parseAbi([
  ...structs,
  "function listed() view returns (Listed[])",
  "function minimumOf(uint32 asset) view returns (uint256)",
]);

export const feesAbi = parseAbi([
  "function quote(uint256 amount) view returns (uint256 arrives, uint256 bridgeFee, uint256 forMessenger)",
  "function messengerFee() view returns (uint256)",
  "function bridgeFeeBps() view returns (uint256)",
  "function claimable(address account, uint32[] assets) view returns (uint256[])",
  "function payeeOf(address account) view returns (address)",
  "function reports(address signer) view returns (uint128 fee, uint64 at)",
]);

export const custodyAbi = parseAbi([
  "function lastId() view returns (uint256)",
  "function locked(uint32 asset) view returns (uint256)",
  "function unclaimed(address account) view returns (uint256)",
  "function claim(address to)",
]);

export const setsAbi = parseAbi([
  ...structs,
  "function activeHash() view returns (bytes32)",
  "function getSet(bytes32 setHash) view returns (SetData)",
  "function keyOf(address operator) view returns (address)",
  "function operatorOf(address key) view returns (address)",
]);

export const votesAbi = parseAbi([
  ...structs,
  "function count() view returns (uint256)",
  "function action(uint256 number) view returns (Action)",
  "function isOpen(uint256 number) view returns (bool)",
]);

export const minterAbi = parseAbi([
  ...structs,
  "function returnTokens(uint32 asset, uint256 amount, address svmRecipient) returns (uint256 number)",
  "function depositTokens(uint32 asset, uint256 amount, address svmRecipient) returns (uint256 number)",
  "function paused() view returns (bool)",
  "function delivered(uint256 id) view returns (bool)",
  "function returnCount() view returns (uint256)",
  "function returnsFrom(uint256 first, uint256 max) view returns (Return[])",
  "function assetInfo(uint32 asset) view returns (Asset)",
  "function isMessenger(address account) view returns (bool)",
  "event Returned(uint256 indexed number, uint32 indexed asset, address indexed sender, address to, uint256 amount)",
  "error IsPaused()", "error BadAsset()", "error Closed()", "error CapExceeded()", "error BadAmount()", "error BadRecipient()",
]);

export const wbnbAbi = parseAbi(["function deposit() payable", "function withdraw(uint256 amount)"]);
```

## 4. Bridge page

### 4.1 SteemVM to BNB Chain

The user signs on SteemVM. The tokens arrive by themselves; there is nothing to claim.

| Step | Call | Network |
|---|---|---|
| 1. Allow, only for SBD and SHERPA | `approve(custody, amount)` on the token. **Custody, not the hub** | SteemVM |
| 2. Send | `hub.bridgeOut(asset, to, amount, messengerFee)` | SteemVM |

- **STEEM:** `value = amount + messengerFee`. No approval.
- **Every other token:** `value = messengerFee`, always in STEEM. So the user needs some STEEM too.
- **bnb.USDC and wBNB** need no approval: the bridge burns them.
- Approve the exact amount, not an unlimited one. Skip it if the allowance is already enough.

**Costs.** Read `fees.quote(amount)`:

| | |
|---|---|
| Bridge fee | 0.10%, taken off `amount`, in the same token. `arrives` is what reaches BNB |
| Messenger fee | `forMessenger`, in STEEM, on top. Send 10% more, because it can rise before the transaction lands. All of it goes to the messenger |

**Checks before the button is active**

| Check | How |
|---|---|
| Both sides run | `hub.paused()` and `minter.paused()` are false |
| Token open | `row.open`. For tokens whose home is BNB, this way always works, open or not |
| Amount | at least `minimumOf(asset)`, about $5. It follows the price and changes about once an hour, so ask for 2% more |
| Balance | STEEM: amount + messenger fee + gas (a transfer costs about 0.0005 STEEM; keep 0.01) |
| Recipient | a valid address. Not zero, the minter, the vault or any bridged token: the contract refuses those |

**Sending**

```ts
const request = { address: HUB, abi: hubAbi, functionName: "bridgeOut", args: [asset, to, amount, messengerFee], value, account };
const gas = (await svm.estimateContractGas(request)) * 13n / 10n; // this is the simulation: it throws the contract's own error
// send with that gas, wait for the receipt on SteemVM, then read the transfer's number:
const [log] = parseEventLogs({ abi: hubAbi, eventName: "WithdrawalRequested", logs: receipt.logs });
const id = log.args.id;
```

Estimate only after the approval is mined, or it fails for the missing allowance.

**Following it.** The first mainnet transfer took 14 seconds to arrive and under 30 to be confirmed. Poll every 3 seconds.

| Show | True when |
|---|---|
| Sent | the receipt is there |
| Signed by validators | `hub.signaturesOf(hub.withdrawalDigest(id)).reachedAt > 0` |
| Arrived on BNB Chain | `minter.delivered(id)` on BNB. **For the user, it's done here** |
| Confirmed | `hub.withdrawal(id).delivered` |

- If it's signed but not delivered after 2 minutes, say that it waits for a messenger and isn't lost.
- If it waits because the messenger fee has risen above what was paid, the user can add STEEM with `raiseMessengerFee(id)` (send the
  difference as `value`). Offer it only if `withdrawal(id).fee < messengerFee()`.

### 4.2 BNB Chain to SteemVM

The user signs on BNB Chain and needs a little BNB for gas. The bridge charges nothing.

| Token | Step 1 | Step 2 |
|---|---|---|
| wSTEEM, wSBD, wSHERPA | none | `minter.returnTokens(asset, amount, svmRecipient)` |
| USDC | `approve(vault, amount)` on USDC. **The vault, not the minter** | `minter.depositTokens(asset, amount, svmRecipient)` |
| WBNB | the same on WBNB | the same |
| BNB | `WBNB.deposit()` with the BNB as `value`, then as for WBNB | the same |

Choose the function by `minter.assetInfo(asset).home`: false = `returnTokens`, true = `depositTokens`. The wrong one fails with `BadAsset`.

- **Minimum:** `assetInfo(asset).minAmount`, a fixed amount: 1 STEEM, 0.1 SBD, 100 SHERPA, 5 USDC, 0.012 BNB.
- **Paused, closed or over a limit:** `minter.paused()`; for `depositTokens` also `assetInfo(asset).open`.
- BNB comes back to BNB Chain as WBNB. `WBNB.withdraw(amount)` makes it BNB again.
- On BNB Chain, `eth_call` and `simulateContract` work normally.

Read the number from the `Returned` event in the receipt, then follow it (10 to 20 seconds on the test network):

| Show | True when |
|---|---|
| Sent | the receipt is there |
| Confirmed by validators | `hub.returnState(minter, number).finalizedAt > 0` |
| Arrived on SteemVM | `hub.returnState(minter, number).paid` |

**Backup:** if it's confirmed but not paid after 2 minutes, offer the recipient a "Finish it yourself" button: `hub.payOut(minter, number)` on SteemVM. Only the
recipient (`returnState.to`) or a validator may call it.

**Check the recipient on SteemVM.** Refuse:
- the zero address, the hub, custody, the minter and the token addresses (the contract refuses these too);
- **module accounts**, because the money would be stuck: `GET {lcd}/cosmos/auth/v1beta1/accounts/{steem1…}` returns a type ending in `ModuleAccount`;
- built-in contracts, `0x…0100` to `0x…0902`;
- `0x000000000000000000000000000000000000dEaD`: SteemVM **burns** STEEM sent there.

### 4.3 In both directions

- Fill in the user's own address as recipient, and let them change it. If they do, warn that the address must be able to use
  the token on that network. Exchange deposit addresses usually can't.
- If the connected account is a contract (`getCode` isn't empty), don't fill it in: the same address may belong to nobody on the other chain.
- Offer "Add token to wallet" (`wallet_watchAsset`) after a transfer, with the address from the token list.
- After a reload the user should still see an unfinished transfer. Keep `{direction, id or number, tx}` in `localStorage`, and read its state from the chain.

### 4.4 History and totals

| What | How |
|---|---|
| A user's transfers to BNB | `eth_getLogs` on SteemVM: hub, `WithdrawalRequested`, topic 3 = the user, from block 688251 |
| A user's transfers from BNB | the newest numbers from `minter.returnsFrom(first, max)`, filtered by `sender` or `to`. Numbers start at 1, `returnCount()` is the last |
| All transfers | `withdrawal(1…custody.lastId())` and `returnsFrom` |
| Total bridged | `custody.locked(asset)` for tokens from SteemVM, `totalSupply()` of the wrapped token on the other chain |

`withdrawal(id).amount` is what arrives. What the user sent is `amount + bridgeFee`. Tokens in custody still exist on SteemVM, so STEEM and SBD supply don't change.

### 4.5 Errors

| Error | Tell the user |
|---|---|
| `TooSmall(least)` | The minimum is now {least} {token} |
| `FeeTooLow(needed)` | The messenger fee has just risen. Read the quote again and let them review |
| `NoPrice` | From a gas estimate: the price can't be read right now, try again. From `eth_call`: see §1.1 |
| `IsPaused` | The bridge is paused by its validators. Nothing was sent |
| `Closed` | Transfers of this token are closed right now |
| `BadRecipient` | This address can't receive bridge transfers |
| `BadAmount` | On BNB: below the minimum |
| `CapExceeded` | The bridge can't take this amount right now |

### 4.6 What the page has to say

- The bridge is run by SteemVM's validators: 75% of the stake must sign each transfer.
- No independent auditor has checked the contracts. Users trust the validators with what they bridge.
- The official token addresses, with links to BscScan. Anyone can create a token called wSTEEM.

## 5. Validator Tools page

For the wallet that operates a validator. `op` is the validator's `0x` operator address, the connected account.

**What the wallet can do and what only the server can**

| | In the browser | On the validator's server |
|---|---|---|
| See its status, fees and votes | Yes | Yes |
| Collect fees now | Yes: `hub.claimFees(op, asset)` | Automatic |
| Vote, pause, approve | No: needs the bridge key | `bridge approve`, `bridge pause` |
| Become a messenger | No: the oracle signs up and does the work | One setting |
| Change where fees go | No: the oracle sets it back within 5 minutes | `ORACLE_BRIDGE_PAYEE` |

Never ask for a private key, a bridge key or anything from `oracle/.env`.

### 5.1 Bridge status

Read `sets.activeHash()`, then `sets.getSet(hash)`. Find `op` in `operators`; the same position in `signers` and `weights` is its signer and
weight (of 10000).

| Row | How | If it's bad |
|---|---|---|
| Oracle updated | `sets.keyOf(op)` isn't zero | "Your oracle hasn't joined the bridge" and the update command |
| Weight | from the set, as a percentage | Not in the set: "You're in after the next validator update, at most once a day plus about 6 hours" |
| Signs with | `signer == op`: operator address, until the next validator update. Otherwise the bridge key | |
| Gas of the bridge key | SteemVM balance of `keyOf(op)` | Below 0.1 STEEM: "Send about 1 STEEM to {bridge key}" |
| Recent signatures | of the last 10 transfers, how many have this validator: `signaturesOf(withdrawalDigest(id)).signers`, each mapped with `operatorOf` | Several missing: "Check your oracle" |
| Fee reports | `fees.reports(signer).at` is less than a day old | "Your oracle doesn't report the messenger fee" |

A transfer needs 75%, so a missing signature isn't always a fault: the newest one may still be coming in. There is no penalty for missed bridge duties today.

Update command: `git pull && ./update.sh release/v0.0.9a`, from the SteemVM folder on the server.

### 5.2 Messenger

Messengers carry transfers to BNB and earn half of the bridge fee plus the whole messenger fee. Only validators can be one, with their own operator address.

| Show | How |
|---|---|
| Status | `hub.messengers()`: 0 no, 1 waiting for approval, 2 active, 3 leaving. Not in the list = no |
| Known on BNB | `minter.isMessenger(op)` |
| BNB balance | of `op` on BNB Chain. Needs at least `hub.messengerMinBalance()` (0.005). Suggest 0.02 |
| Deliveries | `hub.withdrawal(id).messenger == op` |

How to become one, as steps to copy:

1. Send BNB on BNB Chain to {op}.
2. Add `ORACLE_MESSENGER_ENABLED=true` to `oracle/.env`.
3. Run `docker compose --profile go up -d --no-deps oracle-go`.

The other validators approve it by themselves within some minutes. Show how many active messengers there are: fewer than three is a risk for everyone.

### 5.3 Fees

- `fees.claimable(op, [all listed assets])`: what it can collect now, its part of the validators' share included.
- `fees.payeeOf(op)`: where the money goes.
- **Collect now:** `hub.claimFees(op, asset)` on SteemVM, one transaction per token. The oracle does this by itself (STEEM once an hour from 0.1 on, other tokens
  once a day), so the button is only a shortcut. Show it when `claimable > 0` and the bridge isn't paused.

### 5.4 Votes

`votes.count()`, then `action(n)` and `isOpen(n)` from the newest down. Numbers start at 1. For each open vote show:

- what it does (table below), when it was proposed, and how much has voted: the weights in the active set of
  `hub.signaturesOf(hub.actionDigest(n)).signers`, added up;
- what it needs: 67% for a pause, 75% for everything else;
- whether this validator has voted: one of those signers maps to `op` through `operatorOf`;
- the command to vote, with a copy button: `docker exec -it steemvm-oracle-go steem-oracle-go bridge approve {n}`

`passedAt > 0` = enough votes. `applied` = in effect on SteemVM. `carried` = in effect on BNB. Votes 1 and 2 opened the bridge and approved the first messenger.

| Kind | Meaning | `target` | `value` |
|---|---|---|---|
| 1 | Pause the bridge | | |
| 2 | Open it again | | |
| 3 / 4 | Cap / daily limit | asset | amount |
| 5 | Minimum transfer | asset | amount |
| 6 / 7 | Add / remove a messenger (oracles do this by themselves) | messenger | |
| 8 / 28 | New code on BNB / on SteemVM. Mark it as important | contract | lowest 20 bytes = the new code's address |
| 9 | Add a token | asset | |
| 10 | 1 = open, 0 = close a token | asset | 1 or 0 |
| 20 | Least BNB a messenger must hold | | amount |
| 22 / 23 | Add / remove a BNB data provider | | id |
| 24 | Bridge fee | | hundredths of a percent |
| 25 | Minimum in dollars | | 18 decimals |
| 26 / 27 | A token's price source / rate | asset | |

"Asset" means the token's number, written as an address: `Number(BigInt(target))`. Show an unknown kind as "Unknown vote", with its raw values. The greatest value, 2^128 − 1, means "no limit".

### 5.5 Emergency and commands

Copyable commands, each starting with `docker exec -it steemvm-oracle-go steem-oracle-go bridge`:

| Command | Use |
|---|---|
| `status` | What this validator's oracle sees |
| `actions` | Open votes |
| `pause` | Vote to stop both sides. Put this one apart, in the warning style |
| `unpause` | Vote to open again |
| `address` | Its operator address and bridge key |

Guide for validators: <https://docs.svmapp.com/validate/bridge-to-bnb-chain>

### 5.6 All validators

Useful for everyone who coordinates: one row per bonded validator with weight, updated (`keyOf` isn't zero) and messenger status. `contracts/evm-bridge/mainnet/validators.js`
prints the same.

## 6. SvmApp

Notes for the SvmApp repository, as it was on 27 December 2026.

**Data and structure**
- New module `src/lib/svm/bnb-bridge.ts` for ABIs, addresses, calldata, status mapping, vote labels, validation and error texts. Contract reads and
  `prepareXxx` helpers go in `data-service.ts`, sums and fee math in `accounting.ts`, addresses and the BNB network in `config.ts`.
- Don't extend the `Asset` type (`"STEEM" | "SBD"`): the Steem bridge depends on it. Give this bridge its own token type, filled from `listed()`.
- Reads that are the same for everyone (token list, paused, totals, all transfers, open votes, the validator table) go through `shared()` and the server feed.
  Balances, allowances, quotes, minimums and gas estimates don't. Mark what a signature depends on `meta: { exact: true }`.
- `prepareBridgeOut` for the Steem bridge simulates with `eth_call`. Don't copy that for the BNB bridge (§1.1).
- Label hub calls in `contract-calls.ts`, so they get a name in the wallet history.

**The wallet assumes one network.** Change this first:
- `wallet-network.ts` only switches to SteemVM. Make it take a network, with BNB Chain as the second (`wallet_addEthereumChain` on error 4902).
- `wallet.tsx` reads `balance` from the wallet's provider. On BNB Chain that is **BNB, but the Wallet and Staking pages show it as STEEM**. Read
  STEEM from the SteemVM RPC instead, whatever network is selected.
- `sendTx` names SteemVM in its wrong-network error. Use the expected network's name.
- `waitForReceipt` asks the wallet's provider, so it fails if the user changes networks while waiting. Read the receipt from the right network's public RPC.
- `AppShell.tsx` shows a wrong-network button whenever the chain isn't 81630. On the bridge page, BNB Chain is right while a transfer from BNB is chosen.
- `ScannerLink` and `showTransactionSuccess` always link to the SteemVM explorer. Give them the network.
- `connect()` switches to SteemVM right away. That's fine; switch to BNB only when the user presses the button to send from there.

**Where it goes**
- `/bridge`: a choice at the top between the two bridges, **Steem** (as today) and **BNB Chain**, kept in the URL (`?network=bnb`). Leave the Steem bridge's
  behaviour, its redirect of `?tab=activity` and the `#activity` section alone. The activity section shows the chosen bridge.
- `/validator-tools`: a "BNB bridge" section below profile and commission, shown to the same wallets as today.

## 7. Testing

- **Reads:** everything in §3 can be tried on mainnet without a key. Transfer 1 is a finished example: 200.213586 STEEM, delivered by
  `0xDe3c86e588CC0760B91F33a14D712E494f150795`, [SteemVM](https://evmscan.steemvmscan.com/tx/0x1788d511bd4f6da41a886636666bbee02c7ce372c231b6ed5ed2ae2cc2d89bf6),
  [BNB Chain](https://bscscan.com/tx/0xb90377821b4de0b48b18cfacb16671ab55fc60d1664ffbb873e2c7de0e2b6980).
- **Writes, without sending:** `estimateContractGas` from an account that has the balance. Below the minimum it must return `TooSmall`.
- **Unit tests:** STEEM's `value` includes the messenger fee and other tokens' doesn't; approvals go to custody on SteemVM and to the vault on BNB; `home` picks the right function;
  every vote kind has a label; an unreadable feed shows N/A and never 0.
- **A real transfer spends real money**, about $5 to BNB at least. Ask the owner of the wallet first.

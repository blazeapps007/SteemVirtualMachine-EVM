# SteemVM EVM Bridge: Specification

**Status:** Draft 1, 21 December 2026. No code exists yet. Every interface below can change until the
audit starts.
**First remote chain:** BNB Chain (EVM chain id 56). Testnet: BNB testnet (97).
**Release names:** phase 1 = contracts on the running v0.0.9 chain; phase 2 = the `v0.0.9b` chain upgrade.

---

## 1. Goals

- Move tokens both ways between SteemVM and BNB Chain: BNB tokens (USDT, BNB) to SteemVM, and SteemVM
  tokens (STEEM, SBD, SHERPA) to BNB.
- **Validators only sign.** They never hold BNB, pay BNB gas or run anything on BNB except read-only RPC
  calls.
- **All signatures are stored on SteemVM**, so they are public and anyone can collect them.
- **Anyone can relay** a signed withdrawal to BNB and earn the user's relay fee, paid in STEEM on SteemVM.
- The BNB vault trusts **validator weights that follow SteemVM stake**: they sum to 10000, threshold 7500.
- **Nothing on either chain has an owner key.** Validator signatures change settings; a guardian can
  only pause.

Non-goals: a light client, other chains (they reuse this design later), and tokens whose balances change
on their own (fee-on-transfer, rebasing).

## 2. Two phases

| | Phase 1: contracts (now, on v0.0.9) | Phase 2: `v0.0.9b` chain upgrade |
|---|---|---|
| Chain upgrade needed | **No.** Ordinary EVM contract deployments | Yes: governance proposal + upgrade height |
| Where the SteemVM side lives | `SvmBridgeHub` + `SvmBridgeCustody` contracts | Module `x/oracle/evmbridge` + precompile `0x…0903`. `SvmBridgeCustody` stays |
| How validators report | EVM transactions from their operator key, ~0.0001 STEEM gas each | Fee-exempt Cosmos messages, like today's Steem attestations |
| Validator weights | Read by the hub from the staking precompile `0x…0800` | Computed by the module from x/staking |
| Slashing | **None.** A validator that doesn't report is simply not counted | Missed duties feed x/oracle's miss counter. Launches **off**; governance turns it on |
| Settings (tokens, limits) | 75% validator vote on the hub | Governance messages |
| BNB contracts | Deployed once | **Unchanged.** Same vault, same signatures, same validator set |
| Token addresses on SteemVM | Deployed once | **Unchanged** |
| Where users approve tokens | `SvmBridgeCustody` | **Unchanged** (`SvmBridgeCustody`) |

Phase 1 proves the protocol with real but capped value. Phase 2 removes the need for validators to hold
gas, adds duty scoring and slashing, and puts settings under governance. Apps change one address: the
hub's address becomes `0x…0903`, which has the same ABI for user and relayer functions (§9).

## 3. Actors and trust

| Actor | Can | Cannot |
|---|---|---|
| Validators with ≥7500 of 10000 weight | Mint on SteemVM (deposit attestations), release on BNB (withdrawal signatures), change limits, tokens and the validator set | Anything below 7500 |
| Any validator above 2500 weight | Stall the bridge by not reporting or signing | Steal |
| Relayer (anyone) | Submit signed withdrawals and set updates to BNB; earn the fee | Change a withdrawal's recipient or amount |
| Guardian (one address per chain) | Pause | Unpause, move funds, change settings |
| Governance (x/gov) | Phase 1: only through a chain upgrade, which can switch the custody contract's controller (§14) | Phase 1: nothing else |
| Users | Deposit, withdraw, raise a relay fee, relay their own withdrawal | — |

**The main risk:** validators holding 7500 weight can release everything locked. The value locked must stay
well below the value of bonded stake (§11).

## 4. Contracts

### 4.1 On SteemVM (phase 1)

| Contract | Job |
|---|---|
| `SvmBridgeCustody` | Holds every locked asset (native STEEM, SBD through its ERC-20 `0x…0901`, SHERPA) and the relay-fee escrow. It is the only minter and burner of SteemVM-side wrapped tokens. It obeys one `controller` address. Its `admin` is the x/gov module address `0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2`, which has no private key; the admin can do one thing, `setController`. |
| `SvmBridgeHub` | The protocol: validator set, attestations, signatures, withdrawal records, fees, limits, votes. It is custody's `controller` in phase 1 and holds no funds. |
| `SvmWrappedToken` | ERC-20 with EIP-2612 permit for a BNB token on SteemVM, e.g. `USDT.bnb`. Only custody can mint or burn. |

Splitting custody from the hub is the core of the phased approach: in phase 2 the funds, the token
addresses and the users' approvals stay where they are. Only the controller changes.

### 4.2 On BNB Chain (both phases)

| Contract | Job |
|---|---|
| `BridgeVault` | Locks and releases BNB tokens, mints and burns wrapped SteemVM tokens, checks validator signatures, holds the token list and limits. No owner, no proxy. |
| `WrappedTokenFactory` | Deploys a wrapped token with CREATE2 (predictable address). Only the vault can call it. |
| `WrappedToken` | ERC-20 with permit for a SteemVM token on BNB, e.g. `STEEM.svm`. Only the vault can mint or burn. |

### 4.3 Token kinds

Each listed pair links a SteemVM token and a BNB token, with an **origin**:

| Origin | On the origin chain | On the other chain | Example |
|---|---|---|---|
| `REMOTE` (BNB) | Locked in `BridgeVault` | `SvmWrappedToken` minted and burned by custody | USDT → `USDT.bnb` |
| `SVM` (SteemVM) | Locked in `SvmBridgeCustody` | `WrappedToken` minted and burned by the vault | STEEM → `STEEM.svm` |

- Native coins use `address(0)`: native STEEM on SteemVM, native BNB on BNB.
- **Decimals must be equal on both sides**, so amounts never need converting. Tokens that differ are not
  listed in phase 1. (STEEM, SBD, BSC USDT and BNB all use 18.)
- Before signing a listing, every oracle reads `decimals()` on both chains and refuses if they differ.

## 5. Validator set

### 5.1 Who signs

A validator's **signer** is the EVM address of its operator key, the key already in `oracle/.env`. A
validator may register a different signer with `setSigner(address)` on the hub; it takes effect with the
next validator-set update.

### 5.2 Weights

Weights use the same integer algorithm as svm.bank (`oracle/go/multisig/apportion.go`) with two changes:
the account name is replaced by the signer address (compared as a 160-bit number), and there is no
40-account limit (that is a Steem rule; SteemVM allows up to 100 validators).

1. Take bonded, unjailed validators with tokens > 0 (plus any in jail grace, §5.4). Sort by tokens desc,
   then signer asc.
2. `q_i = floor(10000 * t_i / T)`, `r_i = (10000 * t_i) mod T`.
3. Give +1 to the `10000 − Σq_i` entries with the largest `r_i`, ties by signer asc.
4. Minimum weight 1: each zero weight takes 1 from the current largest weight (ties by signer asc).
5. Output signers sorted ascending with their weights. Threshold is the constant 7500.

The hub reads stake from the staking precompile: `validators("BOND_STATUS_BONDED", page)` and
`validator(address)`. Measured on mainnet 21 Dec 2026: listing all 13 bonded validators costs about
45,600 gas; a non-validator address returns `status = 0`, `tokens = 0`.

### 5.3 The set the vault holds

The vault stores `setHash = keccak256(abi.encode(nonce, signers, weights))` and nothing else; callers pass the
full set. **The hub counts everything against the set the vault holds now** (the *active set*). It learns
about a new set only when the vault's `ValidatorSetUpdated` event is attested (§6.5).

- **Signatures** count from any signer in the active set, even one that has unbonded, because the vault
  will accept them. This keeps a handover from getting stuck.
- **Attestations** (deposits, executions) count only from signers in the active set whose validator is
  bonded and not jailed at that moment. An attestation can mint, so it needs stake behind it.

### 5.4 When a new set is issued

Anyone can call `proposeValidatorSet(chainId)`. The hub computes the set from live stake and records it as
pending if **membership changed** or **any weight moved by more than 50**. Otherwise it reverts.

- **Jail grace:** a validator in the active set that is now jailed is kept with its last stake for
  `jailGraceBlocks` (default 14,400, about 24 h) after its `unbondingHeight`. A short downtime jail then causes no
  update. Phase 1 can't tell a double-sign jail from a downtime jail; validators can force an update
  sooner with a 75% vote.
- **One pending set at a time.** It must be executed on BNB before another is proposed.
- **Deadline:** a set must reach BNB well inside the 21-day unbonding period, while departed validators can
  still be slashed. The hub emits `ValidatorSetOverdue` after 24 h pending; relayers and oracles log it.
- The relayer who executes it is paid `setUpdateReward` STEEM from a reward pool anyone can fund.

## 6. Flows

### 6.1 BNB → SteemVM (1 USDT becomes 1 USDT.bnb)

1. The user approves the vault and calls `deposit(USDT, amount, svmRecipient)`. The vault credits the amount
   actually received (balance after minus before) and emits `Deposit`.
2. Each oracle waits until the block is at or below BNB's `finalized` block (about 2 blocks behind on
   21 Dec 2026), checks the log on **two independent RPCs**, then calls
   `attestDeposit(chainId, nonce, token, sender, recipient, amount, txHash)` on the hub.
3. Attestations are tallied per **fact hash**: the keccak of all those fields. Different facts for the same
   nonce are tallied separately; only one can ever finalize.
4. At 7500 → **finalized**. For a `REMOTE` token, custody mints `SvmWrappedToken` to the recipient. For an
   `SVM` token coming home, custody releases the locked token.
5. If the token is disabled or a limit would be exceeded, the deposit is **HELD**. Anyone can call
   `retryDeposit(chainId, nonce)` later.

No relayer is needed in this direction.

### 6.2 SteemVM → BNB (1 USDT.bnb becomes 1 USDT)

1. The user approves **custody** for the token and calls
   `bridgeOut(chainId, svmToken, bnbRecipient, amount, relayFee)` on the hub, sending `relayFee` STEEM
   as `msg.value` (plus `amount` when the token is native STEEM). Custody burns wrapped tokens or locks
   `SVM` tokens. The hub stores withdrawal `id` (a global counter from 1) as **REQUESTED**.
2. Each oracle builds the EIP-712 `Withdraw` message (§7), signs it offline with its signer key, and calls
   `submitSignature(id, sig)`. The hub recovers the signer, checks it against the sender's registered
   signer and stores the signature.
3. When stored signatures from the active set reach 7500 weight → **READY**.
4. A relayer reads `getSignatures(id)` and calls `execute(...)` on the vault, paying BNB gas and naming a
   `payee` on SteemVM. The vault checks the signatures and releases (or mints) the tokens to the recipient.
5. Oracles attest the vault's `Executed(id, payee)` event. At 7500 → **EXECUTED**, and custody pays the
   relay fee to `payee`.

**No refund and no cancel.** Signatures are public and never expire, so a refunded withdrawal could still
be executed on BNB and paid twice. An unrelayed withdrawal stays executable forever. The user can raise
the fee (`bumpRelayFee(id)`, payable) or relay it themselves. Relay fee 0 is allowed.

If the active set changes before a withdrawal is executed, its signatures are recounted with the new
weights. Signers that left need to sign again only if the rest don't reach 7500.

### 6.3 Return trips

- `USDT.bnb` → BNB: §6.2 with a `REMOTE` token. The vault releases locked USDT.
- `STEEM.svm` → SteemVM: §6.1. The vault burns `STEEM.svm` on deposit; custody releases locked STEEM.

### 6.4 Settings on the hub (phase 1)

Validators vote with `vote(actionHash)`, where `actionHash` is the EIP-712 hash of the action under the
**hub's** domain (§7.1). At 7500 weight of the active set, anyone calls the matching function with the
action's fields:

| Action | Effect | Delay |
|---|---|---|
| `AddChain(chainId, vault, finalityNote)` | Enables a remote chain | none |
| `SetToken(chainId, svmToken, remoteToken, origin, enabled, dailyLimit, cap, minAmount)` | Lists or edits a pair | **48 h** if it enables or raises a limit; lowering or disabling is immediate |
| `SetGuardian(address)` | Replaces the hub guardian | 48 h |
| `SetParams(jailGraceBlocks, setUpdateReward, …)` | Tunables | 48 h |
| `ForceValidatorSet(chainId)` | Proposes a set now, skipping jail grace | none |
| `Unpause()` | Lifts a guardian pause | none |

Phase 2 replaces these votes with governance messages.

### 6.5 Validator-set update

1. `proposeValidatorSet` records the pending set with `nonce = active.nonce + 1`.
2. Oracles sign `UpdateValidatorSet` and submit it with `submitSetSignature(chainId, nonce, sig)`.
3. At 7500 of the **current** active set, a relayer calls `updateValidatorSet(...)` on the vault.
4. Oracles attest `ValidatorSetUpdated(nonce, setHash, payee)`. At 7500 of the current set, the hub
   switches its active set and pays the reward.

### 6.6 Settings on the vault

Vault settings change only with validator signatures (§7.2): `SetToken`, `DeployWrapped`, `Unpause` and
`Migrate`. Each carries a unique `nonce` that the vault marks as used. Delays: 48 h for enabling or raising a
limit, 7 days for `Migrate`. Lowering a limit, disabling a token and `Unpause` are immediate. While the vault is
paused, queued actions can't execute.

### 6.7 Pause

- The **hub guardian** can pause the hub: `bridgeOut`, deposit finalization and fee payouts stop.
  Attestations and signatures are still recorded, so nothing is lost. Unpause is a validator vote.
- The **vault guardian** can pause the vault: `deposit`, `execute` and queued settings stop.
  Unpause needs validator signatures.

## 7. EIP-712

### 7.1 Domains

| Contract | Domain |
|---|---|
| `BridgeVault` | `{ name: "SteemVM Bridge", version: "1", chainId: 56, verifyingContract: <vault> }` |
| `SvmBridgeHub` | `{ name: "SteemVM Bridge Hub", version: "1", chainId: 81630, verifyingContract: <hub> }` |

The domain makes a signature useless on any other chain or contract.

### 7.2 Messages signed for the vault

```
Withdraw(uint256 id,address token,address to,uint256 amount)
UpdateValidatorSet(uint64 nonce,address[] signers,uint16[] weights)
SetToken(uint256 nonce,address token,uint8 origin,bool enabled,uint256 dailyLimit,uint256 minAmount)
DeployWrapped(uint256 nonce,address svmToken,string name,string symbol,uint8 decimals)
Unpause(uint256 nonce)
Migrate(uint256 nonce,address newVault)
```

- `Withdraw.token` is the **BNB-side** token address. The vault decides from its token list whether to
  release or mint.
- In `UpdateValidatorSet`, `signers` must be strictly ascending, `weights` must sum to 10000 and have
  the same length, and `nonce` must equal the vault's nonce + 1.
- Arrays are hashed as EIP-712 requires: `keccak256` of the concatenated 32-byte encoded elements.

### 7.3 Messages voted on the hub

The §6.4 actions, each as an EIP-712 struct with a trailing `uint256 nonce`, for example
`SetToken(uint256 nonce,uint64 chainId,address svmToken,address remoteToken,uint8 origin,bool enabled,uint256 dailyLimit,uint256 cap,uint256 minAmount)`.
Exact strings are fixed in draft 2 with the test vectors.

### 7.4 Signatures

65 bytes `r ‖ s ‖ v`, `v ∈ {27, 28}`. Contracts reject `s` in the upper half of the curve order (EIP-2) and
the zero address. On `execute`, the relayer passes signatures with the index of each signer in the set;
indices must be strictly ascending, so a signer can't count twice.

## 8. Events

### 8.1 `BridgeVault`

```solidity
event Deposit(uint256 indexed nonce, address indexed token, address indexed sender, address svmRecipient, uint256 amount);
event Executed(uint256 indexed id, address indexed token, address indexed to, uint256 amount, address payee);
event ValidatorSetUpdated(uint64 indexed nonce, bytes32 setHash, address payee);
event ActionQueued(uint256 indexed nonce, bytes32 actionHash, uint256 executableAt);
event ActionExecuted(uint256 indexed nonce, bytes32 actionHash);
event Paused(address guardian);
event Unpaused(uint256 nonce);
```

`payee` is the relayer's SteemVM address. The validators don't sign it, so any relayer can name itself.

### 8.2 `SvmBridgeHub`

```solidity
event DepositAttested(uint64 indexed chainId, uint256 indexed nonce, bytes32 factHash, address validator, uint16 weightSoFar);
event DepositFinalized(uint64 indexed chainId, uint256 indexed nonce, address recipient, address svmToken, uint256 amount);
event DepositHeld(uint64 indexed chainId, uint256 indexed nonce, uint8 reason);
event WithdrawalRequested(uint256 indexed id, uint64 indexed chainId, address indexed sender, address svmToken, address remoteToken, address to, uint256 amount, uint256 relayFee);
event SignatureSubmitted(uint256 indexed id, address indexed signer, uint16 weightSoFar);
event WithdrawalReady(uint256 indexed id);
event RelayFeeBumped(uint256 indexed id, uint256 newFee);
event WithdrawalExecuted(uint256 indexed id, address payee, uint256 feePaid);
event ValidatorSetProposed(uint64 indexed chainId, uint64 nonce, bytes32 setHash);
event ValidatorSetActivated(uint64 indexed chainId, uint64 nonce, bytes32 setHash);
event ValidatorSetOverdue(uint64 indexed chainId, uint64 nonce);
event Voted(bytes32 indexed actionHash, address validator, uint16 weightSoFar);
event Paused(address guardian);
event Unpaused();
```

## 9. Hub interface (`ISvmBridge`)

The **user and relayer** part of this interface is the ABI that precompile `0x…0903` keeps in phase 2.
The validator functions move to Cosmos messages in phase 2.

```solidity
interface ISvmBridge {
    // users
    function bridgeOut(uint64 chainId, address svmToken, address to, uint256 amount, uint256 relayFee) external payable returns (uint256 id);
    function bumpRelayFee(uint256 id) external payable;
    function retryDeposit(uint64 chainId, uint256 nonce) external;

    // relayers and apps (read)
    function getWithdrawal(uint256 id) external view returns (Withdrawal memory);
    function getSignatures(uint256 id) external view returns (address[] memory signers, bytes[] memory sigs, uint256[] memory setIndex);
    function getDeposit(uint64 chainId, uint256 nonce) external view returns (DepositRecord memory);
    function activeSet(uint64 chainId) external view returns (uint64 nonce, address[] memory signers, uint16[] memory weights);
    function pendingSet(uint64 chainId) external view returns (uint64 nonce, address[] memory signers, uint16[] memory weights, bytes[] memory sigs);
    function tokenPair(uint64 chainId, address svmToken) external view returns (TokenPair memory);
    function readyWithdrawals(uint256 fromId, uint256 limit) external view returns (uint256[] memory ids);

    // validators (phase 1 only)
    function attestDeposit(uint64 chainId, uint256 nonce, address remoteToken, address sender, address recipient, uint256 amount, bytes32 txHash) external;
    function submitSignature(uint256 id, bytes calldata sig) external;
    function attestExecuted(uint64 chainId, uint256 id, address payee, bytes32 txHash) external;
    function submitSetSignature(uint64 chainId, uint64 nonce, bytes calldata sig) external;
    function attestSetUpdated(uint64 chainId, uint64 nonce, address payee, bytes32 txHash) external;
    function vote(bytes32 actionHash) external;
    function setSigner(address signer) external;

    // anyone
    function proposeValidatorSet(uint64 chainId) external;
    function fundRewardPool() external payable;

    // guardian
    function pause() external;
}
```

## 10. Vault interface (`IBridgeVault`)

```solidity
interface IBridgeVault {
    struct ValidatorSet { uint64 nonce; address[] signers; uint16[] weights; }

    function deposit(address token, uint256 amount, address svmRecipient) external;
    function depositNative(address svmRecipient) external payable;

    function execute(uint256 id, address token, address to, uint256 amount, address payee,
                     ValidatorSet calldata set, uint256[] calldata setIndex, bytes[] calldata sigs) external;
    function updateValidatorSet(ValidatorSet calldata next, address payee,
                     ValidatorSet calldata current, uint256[] calldata setIndex, bytes[] calldata sigs) external;
    function queueAction(bytes calldata action, ValidatorSet calldata set, uint256[] calldata setIndex, bytes[] calldata sigs) external;
    function executeAction(uint256 nonce) external;

    function pause() external;              // guardian only
    function setHash() external view returns (bytes32);
    function executed(uint256 id) external view returns (bool);
}
```

## 11. Limits and safety

- **Value cap.** Each pair has a `cap` on the total outstanding (locked on one side, minted on the other) and a
  `dailyLimit` on releases per rolling 24 h, on both chains. The launch cap is set far below the bonded stake's
  value. Phase 2 adds a cap in USD against the bonded stake's value, using the price feed `0x…0902`.
- **25% rule.** A validator above 2500 weight can stall the bridge alone. rme-validator is at 24.5% (December 2026);
  launch requires every validator below 25%.
- **Two RPCs.** Oracles attest a BNB event only if two independent RPCs return the same log at a finalized height.
- **No owner, no proxy, no upgrade key** on any contract. Replacing the vault is `Migrate` with a 7-day delay.
  Replacing the hub is a chain upgrade (§14).
- **Reentrancy:** all fund-moving functions are `nonReentrant` and follow checks-effects-interactions.
- **Invariants (tested):** per pair, outstanding wrapped ≤ locked on the other side; no withdrawal id
  executes twice; 7499 weight fails and 7500 passes; a deposit nonce finalizes at most once.
- **Spam:** `minAmount` per token. Phase 1 oracles pay ~0.0001 STEEM gas per report, so dust deposits
  cost them; the minimum keeps that bounded.
- **External audit** of all contracts before any mainnet deployment. The phase 2 module is audited before
  `v0.0.9b`.

## 12. Oracle duties

Phase 1 adds one loop to each oracle client, alongside the Steem bridge and price feed:

1. Read chains, pairs and the active set from the hub.
2. Scan `BridgeVault` logs up to BNB's `finalized` block from a saved cursor. For each `Deposit`,
   `Executed` and `ValidatorSetUpdated`, confirm it on a second RPC, then send the matching attestation.
3. For each REQUESTED withdrawal and pending set the validator hasn't signed, sign and submit.
4. Never sign a `SetToken` or `DeployWrapped` whose decimals don't match on both chains.

New `oracle/.env` settings:

| Setting | Meaning |
|---|---|
| `ORACLE_EVMBRIDGE_ENABLED` | `true` to run the loop |
| `ORACLE_EVMBRIDGE_HUB` | Hub address (phase 1) |
| `ORACLE_EVM_RPCS_56` | Comma-separated BNB RPCs; at least two independent providers |

The validator's operator EVM address needs a small STEEM balance for gas in phase 1: 1 STEEM pays for about
10,000 reports at today's 1.125 gwei. The Go client comes first; Python and JS follow. Launch needs
oracles with at least 7500 weight running it.

## 13. Relayer

A standalone program with its own Docker profile. It needs a funded BNB key and a SteemVM payee address.
It polls `readyWithdrawals`, skips fees below its minimum, simulates `execute`, submits, retries and also
executes pending validator sets. Another relayer can copy a pending transaction and take the fee; the user is
still paid correctly. The project runs the first relayer.

## 14. Phase 2: moving to `v0.0.9b`

The `v0.0.9b` upgrade handler does the move inside the upgrade block, using `EVMKeeper.CallEVM` with an
arbitrary `from` address, as v0.0.9 did for the SHERPA reversal (`app/evm_reversal.go`):

1. **Snapshot** the hub through its view functions: active and pending sets with signatures, every open
   withdrawal with its signatures and fee, held deposits, finalized deposit nonces, executed ids, the reward
   pool and settings. Import them into the `x/oracle/evmbridge` store.
2. Call `hub.retire()` **as the gov address**. The hub then refuses every write.
3. Call `custody.setController(<evmbridge module address>)` **as the gov address**. From now on only the
   module can move custody's funds or mint and burn its wrapped tokens.
4. Activate precompile `0x…0903` (add it to `active_static_precompiles`) with the §9 user and relayer ABI.
5. Leave untouched: the BNB contracts, the validator set and its nonce, custody's balances, token addresses,
   users' approvals and every stored signature.

Deposit attestations still being tallied are not migrated: oracles re-scan and re-attest them as Cosmos
messages.

**After the upgrade:**
- Validator reports become fee-exempt Cosmos messages (`MsgAttestEvmEvent`, `MsgSubmitSignature`), with
  their own per-block cap in `app/ante_steembridge.go`. Validators no longer need gas.
- Missed reports are scored with the grace-period logic of the Steem bridge (`oracle_report.go`) and feed
  x/oracle's unified miss counter. A governance param turns slashing on once every validator has working
  BNB RPCs.
- Settings move to governance: `MsgAddChain`, `MsgSetToken`, `MsgUpdateParams`.
- Clients switch on the chain version: v0.0.9 → hub contract, v0.0.9b → messages.
- Still open for the phase 2 spec: how `0x…0903` moves ERC-20 funds through custody (a nested EVM call from
  the precompile, or an EVM hook), and whether bridged BNB tokens also get a bank denom.

**Emergency path in phase 1:** the guardian pauses; a chain upgrade proposal (2-day vote, 1 day expedited)
points custody at a fixed hub. No key can do this outside governance.

## 15. Test vectors

`oracle/evmbridge/vectors.json`. Go, Python, JS and the Solidity tests must all pass it.

```json
{
  "version": 1,
  "domains": [{ "name": "SteemVM Bridge", "version": "1", "chainId": 56, "verifyingContract": "0x…", "separator": "0x…" }],
  "typehashes": { "Withdraw": "0x…", "UpdateValidatorSet": "0x…" },
  "messages": [{ "type": "Withdraw", "domain": 0, "value": { "id": "1", "token": "0x…", "to": "0x…", "amount": "1000000000000000000" },
                 "structHash": "0x…", "digest": "0x…",
                 "signatures": [{ "privateKey": "0x…(test key)", "signer": "0x…", "sig": "0x…" }] }],
  "apportion": [{ "stakes": [{ "signer": "0x…", "tokens": "…" }], "signers": ["0x…"], "weights": [0] }],
  "factHash": [{ "chainId": 56, "nonce": "1", "remoteToken": "0x…", "sender": "0x…", "recipient": "0x…", "amount": "…", "txHash": "0x…", "hash": "0x…" }]
}
```

The apportion cases include ties in stake, ties in remainder, a validator with 1 wei of stake, 13 validators
with mainnet's 21 Dec 2026 stakes, and 100 validators. Values are generated once the contracts exist.

## 16. Testing and rollout

1. Solidity contracts with Foundry: unit, fuzz and invariant tests, a BNB fork test with real USDT, and a
   SteemVM-fork test of the hub against the real staking precompile.
2. Go oracle loop and the relayer. Full round trip on the local devnet (SteemVM 81632 + anvil).
3. Public testnet: SteemVM 81631 + BNB testnet 97, all validators invited.
4. External audit.
5. Mainnet phase 1: deploy the BNB vault and the SteemVM contracts with STEEM and USDT, low caps.
6. Python and JS loops; raise caps gradually.
7. Phase 2 spec, module, audit, then the `v0.0.9b` proposal.

## 17. Open decisions

1. **Guardians:** who holds the hub and vault guardian keys (one person, a small multisig of validators, …)?
2. **Launch caps:** the first `cap` and `dailyLimit` for STEEM and USDT.
3. **Bridge fee:** charge the Steem bridge's 0.25% for stakers? In phase 1 it could accumulate in custody and
   reach stakers only after phase 2, because contracts can't pay x/distribution. Proposal: none in phase 1.
4. **Reward pool:** who funds `setUpdateReward` in phase 1, and how much per update.
5. **First tokens:** STEEM and USDT only, or also BNB, SBD and SHERPA?
6. **Wrapped names:** `USDT.bnb` on SteemVM and `STEEM.svm` on BNB?
7. **Python/JS validators:** wait for those clients, or ask those validators to switch to the Go profile for
   launch?
8. **Hub replacement in phase 1:** only a chain upgrade (as specified), or also a 75% validator vote with a 7-day
   delay?

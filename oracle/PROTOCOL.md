# SteemVM oracle client protocol

Normative spec for anyone implementing a SteemVM validator oracle client (currently: `oracle/go`,
`oracle/python`, `oracle/js`). The `.proto` files under `proto/steemvm/` are the normative **wire
format**; this document is the normative **procedure** — key derivation, signing, hashing, and
formatting rules that must match byte-for-byte across implementations, since the chain verifies a
committed hash against a later-revealed string, and a signature against an exact digest.

All three clients read the same `oracle/.env` (see `oracle/.env.example`).

## 1. Keys and addresses

- Chain key type: `eth_secp256k1`. Private key: 32 raw bytes.
- Public key: **compressed** secp256k1 point, 33 bytes. This is the wire form of
  `ethsecp256k1.PubKey.Key` and what goes inside the signed tx's `Any`.
- Account address: `Keccak256(uncompressed_pubkey[1:65])[12:32]` — i.e. drop the pubkey's `0x04`
  prefix byte, Keccak256-hash the remaining 64 bytes (X||Y), take the last 20 bytes. This is
  **standard Ethereum address derivation** — no chain-specific twist.
- String form: bech32-encode those 20 bytes with HRP `steem` (standard bech32, not bech32m).
  This is both the tx signer address AND the literal string every duty message's
  `validator`/`Validator` field must carry.
- **`validator` in every one of the five duty messages below is this ACCOUNT address
  (`steem1...`), never the operator address (`steemvaloper1...`).** Easy mistake: these are
  validator-only messages, but they're signed and identified by the bonded account key, not the
  valoper string (valoper is only used in `x/staking` queries).
- Mnemonic-derived keys: BIP39 → BIP32 path `m/44'/60'/0'/0/0` — standard Ethereum HD derivation
  (`ChainCoinType = 60`), identical to MetaMask/`eth-account`/any stock Ethereum HD wallet. No
  custom derivation logic needed.
- Pubkey `Any.type_url`: `/cosmos.evm.crypto.v1.ethsecp256k1.PubKey`; `Any.value` is that type's
  protobuf encoding of `{key: <33-byte compressed pubkey>}` (field 1, `bytes`).
- Bech32 HRPs on this chain (from `app/config.go`): account `steem`, validator operator
  `steemvaloper`, valoper pubkey `steemvaloperpub`, consensus `steemvalcons`. Oracle clients only
  ever need the account HRP.

## 2. Signing (SIGN_MODE_DIRECT)

1. Build `TxBody{messages: [Any{type_url, value}, ...], memo: "", timeout_height: 0}`.
2. Build `AuthInfo{signer_infos: [{public_key: Any(ethsecp256k1.PubKey), mode_info: {single:
   {mode: SIGN_MODE_DIRECT}}, sequence}], fee: {amount, gas_limit, payer: "", granter: ""}}`.
3. Serialize both to protobuf bytes: `body_bytes`, `auth_info_bytes`.
4. Build `SignDoc{body_bytes, auth_info_bytes, chain_id: "SteemVM-Manaslu-81630", account_number}` and serialize
   it to protobuf bytes.
5. Digest = `Keccak256(serialized SignDoc)`.
6. Signature = ECDSA-sign the digest with the secp256k1 private key, go-ethereum style
   (`crypto.Sign`): **65 bytes, `R(32) || S(32) || V(1)`**, where `V` is the raw recovery id
   (0 or 1) — NOT Ethereum's 27/28 convention, and NOT a bare 64-byte `R||S` (a 64-byte signature
   happens to also verify on this chain, since `ethsecp256k1.PubKey.verifySignatureECDSA` strips a
   trailing 65th byte if present before checking, but the reference client always produces and
   stores 65 bytes — **implementations must produce 65 bytes for full parity**, not "whichever
   verifies"). Use a canonical **low-S** signature (go-ethereum's `crypto.Sign` always returns
   low-S; libraries like `@noble/curves` and `eth-keys`/`coincurve` do too by default — verify this
   during each implementation's signing spike, don't assume).
7. `TxRaw{body_bytes, auth_info_bytes, signatures: [<65-byte sig>]}`.
   **Critical**: `body_bytes`/`auth_info_bytes` in the final `TxRaw` MUST be the exact same
   serialized bytes used to build the `SignDoc` in step 4 — never re-marshal after signing.
   Protobuf encoding is not guaranteed byte-stable across two marshal calls of the same logical
   message (field order, varint padding can differ), so re-marshaling can silently produce a
   `TxRaw` whose embedded bytes don't match what was actually signed.
8. Broadcast: base64-encode `TxRaw`'s protobuf serialization as `tx_bytes`.

### Message type URLs

| Message | `Any.type_url` |
|---|---|
| `MsgAttestDeposit` | `/steemvm.steembridge.v1.MsgAttestDeposit` |
| `MsgAttestWithdrawalPayout` | `/steemvm.steembridge.v1.MsgAttestWithdrawalPayout` |
| `MsgSubmitNameRegistration` | `/steemvm.steembridge.v1.MsgSubmitNameRegistration` |
| `MsgAggregateExchangeRatePrevote` | `/steemvm.oracle.data.v1.MsgAggregateExchangeRatePrevote` |
| `MsgAggregateExchangeRateVote` | `/steemvm.oracle.data.v1.MsgAggregateExchangeRateVote` |

## 3. Fees and gas

- **Bridge-attestation messages are fee-exempt** for bonded validators (up to 100/validator/block,
  see `app/ante_steembridge.go`). Safe to send with `fee.amount = []`, but `gas_limit` must still be
  set — mirror the Go client's constants: `gasBase = 200_000` + `gasPerMsg = 400_000` per message,
  batched up to `MaxMsgsPerTx = 50` messages/tx.
- **Price-feed messages (`MsgAggregateExchangeRatePrevote`/`Vote`) are NOT fee-exempt.** The
  signing account needs a real `asteem` balance and the tx needs an explicit fee. Default
  `ORACLE_GAS_PRICES` (see `.env.example`): `1000000000asteem` (1 gwei), the chain's gas floor.
  Every client defaults to it, so the price feed is on unless an operator sets it empty.

## 4. Account/sequence lookup and broadcast

Recommended path for Python/JS (avoids a gRPC client dependency — the Go client uses raw CometBFT
RPC/gRPC, but REST is simpler and sufficient):

- `GET {NODE_REST}/cosmos/auth/v1beta1/accounts/{address}` → `account_number`/`sequence`.
  **Verify empirically** whether the response's account object is a plain `BaseAccount` or an
  extended type before assuming the JSON shape — do this once per implementation's signing spike.
- `POST {NODE_REST}/cosmos/tx/v1beta1/txs` with `{"tx_bytes": "<base64 TxRaw>", "mode":
  "BROADCAST_MODE_SYNC"}` → `tx_response.code`/`txhash`/`raw_log` (mirrors `BroadcastTxSync`).
- Delivery confirmation: poll `GET {NODE_REST}/cosmos/tx/v1beta1/txs/{hash}` until found, check
  `tx_response.code == 0`. Match the Go client's cadence: ~2s poll interval, ~45s timeout. Only
  advance any local cursor/state past a block once its txs are confirmed delivered — never
  optimistically advance on a bare broadcast-accepted response.
- `{NODE_REST}` defaults to the node's REST API on `:1317`; CometBFT RPC (`:26657`) is the Go
  client's existing fallback/alternative, documented here for completeness only.

## 5. Steem memo routing

**The gateway account is `svm.bank`, hardcoded in every implementation** (`x/oracle/bridge/types.
GatewayAccount` on-chain; `router.GATEWAY_ACCOUNT` / `GATEWAY_ACCOUNT` in each client) — never read
from the chain's `Params.gateway_account`, which still exists on the wire for backward-compat
display only and is ignored by consensus logic. A client that read this from params instead of
hardcoding it would silently trust a stale or wrong configured value; hardcoding closes that off.

From the reference relayer (`oracle/go/relayer/router.go`):

- Inbound transfer to the gateway account, memo starting with `svm-register` → name-registration
  attestation (`MsgSubmitNameRegistration`).
- Any other inbound transfer to the gateway (bare address memo, `svm-deposit <addr>`, unparseable
  memo) → deposit attestation (`MsgAttestDeposit`). The chain — not the client — ultimately decides
  claimability via memo-derived destination parsing.
- **SBD transfers always route as deposits**, regardless of memo content (no name-registration path
  for SBD).
- A transfer FROM the gateway to the gateway is never a deposit: a payout's memo is chosen by the user
  who bridged out.
- Outbound payout → withdrawal payout attestation (`MsgAttestWithdrawalPayout`). A payout is one Steem
  transaction with **exactly two operations**: a `transfer` FROM the gateway, then the `custom_json`
  link naming the withdrawal (§11.4). **The memo never identifies a withdrawal**: it is the user's own
  text and may say anything, including `svm-withdrawal 5`.
  `destination_steem_account`, `memo`, `amount_millisteem` and `asset` on this message MUST be parsed
  from the ACTUAL Steem transfer operation being attested (same amount/symbol parsing as an inbound
  deposit transfer — see the amount-parsing rules in this section), never copied from the on-chain
  `Withdrawal` record's expected value. `op_index` is 0, the transfer. Before attesting, a relay
  compares them with the record and skips (and logs) a payout that differs. The keeper independently
  compares them too and rejects (benign no-op, no confirmation recorded) any attestation that doesn't
  match what the withdrawal actually expects — a
  client that echoes the expected value back instead of reporting what it observed defeats this
  check entirely and must not do so.

## 6. Dedup / idempotency

- Deposits and name registrations: dedup key `(txid, op_index[, validator])`. Query
  `steembridge deposit-by-txid`/`name-registration-by-txid` before submitting — a validator should
  only attest each key once (matches `alreadyAttested` in the reference relayer).
- **Attest a deposit even if other validators already resolved it** (MINTED or UNCLAIMABLE): from
  v0.0.9 an attestation made within `bridge_grace_blocks` of finalization counts as a bridge-duty
  hit. It is fee-exempt and never mints again. Skip it only if this validator already confirmed it,
  it EXPIRED, or the Steem transfer is more than 24 h old (`depositWantsAttestation`).
- Withdrawal payouts: chain-side idempotent — no pre-query strictly required, duplicate attestations
  no-op on-chain.
- Price feed: dedup is inherent to the commit-reveal protocol — one prevote per period per
  validator; the chain overwrites any existing prevote on `Prevote.Set`.

## 7. Price feed: commit-reveal hashing and formatting

- Vote period: `period = current_height / VotePeriod` (query `oracledata` params for `VotePeriod`,
  currently 600 blocks, ~1h). Reveal must land in the period immediately after the commit
  (`prev.PrevotePeriod + 1 == period`) or the commit is abandoned, not late-revealed.
- Commit hash: `GetAggregateVoteHash(salt, exchangeRates, validator) = sha256(f"{salt}:
  {exchangeRates}:{validator}")`, **hex-encoded and truncated to the first 40 characters (20
  bytes)**. `validator` is the bech32 account address (§1).
- Salt: 16 random bytes, hex-encoded (32 hex characters) — fresh per prevote.
- `exchangeRates` string: pairs sorted **lexicographically ascending** (plain byte/codepoint sort —
  note `Price_Feed` sorts FIRST, since `'P' < 'S'`: `Price_Feed` < `SBD/USD_External` <
  `STEEM/SBD_Internal` < `STEEM/USD_External`), rendered as `PAIR:rate` and joined with `,` — **no
  spaces**.
- Rate formatting — **`LegacyDec.String()` canonical decimal, reproduced exactly**: fixed 18
  decimal places, trailing zeros are **never trimmed**. E.g. `1.23` → `"1.230000000000000000"`,
  `0.5` → `"0.500000000000000000"`. A default "format as decimal" call in any language (Python
  `Decimal.normalize()`/`str()`, JS number-to-string, `ethers.formatUnits`) will produce the WRONG
  string here — none of them preserve 18 fixed decimals with no trimming by default. This is the
  single highest-risk formatting detail in the whole protocol: a wrong string either fails
  `ParseExchangeRateTuples` outright (loud, visible) or — worse — produces a *different* string
  than was hashed, which the chain rejects via `ErrHashVerification` on reveal (also loud, but only
  visible one full vote period after the mistake was made).
- Whitelist: `STEEM/USD_External`, `STEEM/SBD_Internal`, `SBD/USD_External`, `Price_Feed`.
  Reject/drop any pair outside the whitelist before building the string — the chain rejects a vote
  carrying a non-whitelisted pair. Note `Price_Feed` is deliberately NOT pair-shaped (no `/`) — it's
  a single blockchain-native value (Steem's own witness-median feed price), not a tradeable market
  rate, so it doesn't get a `BASE/QUOTE` label like the other three. The chain itself doesn't
  enforce any naming format — `Whitelist` is just an opaque list of strings — so this labeling is
  purely a convention this deployment's oracle clients agree on.

### Price source → pair mapping

| Pair | Source |
|---|---|
| `STEEM/USD_External` | CoinMarketCap or CoinGecko (operator-selected via `ORACLE_PRICE_SOURCE`) |
| `SBD/USD_External` | CoinMarketCap or CoinGecko (operator-selected via `ORACLE_PRICE_SOURCE`) |
| `STEEM/SBD_Internal` | Steem `condenser_api.get_ticker`, latest-trade field (internal market) |
| `Price_Feed` | Steem `condenser_api.get_feed_history`, witness median (`current_median_history`) |

`ORACLE_PRICE_SOURCE` (default `cmc`) is a per-validator choice — the two aren't required to agree
across the validator set, since the on-chain `PAIR:price` value never encodes which source produced
it, and the commit-reveal feed's reward-band/miss-band tolerance already absorbs small cross-source
price divergence.

CoinMarketCap: batch `STEEM`+`SBD` into one `quotes/latest?symbol=STEEM,SBD&convert=USD` call
rather than two separate calls.

CoinGecko: batch `steem`+`steem-dollars` (CoinGecko's own coin ids for STEEM/SBD) into one
`simple/price?ids=steem,steem-dollars&vs_currencies=usd` call. Unlike CMC, the API key is optional —
the endpoint works keyless (public rate limit); a demo key (`x-cg-demo-api-key` header) or pro key
(`x-cg-pro-api-key` header, `https://pro-api.coingecko.com` base) only raises the limit.

Both sources: missing/failed pairs are dropped, not fatal — a partial price map is valid (the
chain-side feeder contract treats "fewer pairs than the whitelist" as fine; an empty map for a whole
cycle just means "no vote this period," which the unified slashing engine counts as a price-duty
miss, not a crash).

## 8. State-file schemas

So a validator can switch client language mid-operation without losing progress, both the scan
cursor and the price-feeder's pending commit persist as JSON with this shape (atomic write:
write to a temp file, then rename):

**Steem scan cursor** (`<ORACLE_STATE_DIR>/steem_relayer_state.json`):
```json
{ "last_scanned_block": 12345678 }
```

**Price feeder state** (`<ORACLE_STATE_DIR>/price_feeder_state.json`, kept separate from the
cursor file so the two duties' failure domains stay independent):
```json
{ "prevote_period": 4821, "salt": "a1b2c3...", "exchange_rates": "Price_Feed:0.520000000000000000,..." }
```
Empty/absent file means "nothing pending to reveal."

## 9. Worked test vector

Computed by `oracle/js` (Milestone 2 spike): fixed private key = `1` (32 bytes, big-endian —
secp256k1's generator-point scalar, independently reproducible in any secp256k1 library), a fixed
`MsgAttestDeposit`, and a fixed price-feed rate map. All values below are real output, not
illustrative — reproduce them with `signer.ts`/`priceFeeder.ts` (or an equivalent in another
language) to cross-check a new implementation.

### Key / address

```
private_key_hex:       0000000000000000000000000000000000000000000000000000000000000001
compressed_pubkey_hex: 0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798
address:                steem10e0525sfrf53yh2aljmm3sn9jq5njk7lj48rdt
```

### `MsgAttestDeposit` signing vector

Fixed field values: `validator=<address above>`, `txid="abc123def456abc123def456abc123def456789"`,
`op_index=0`, `steem_block=12345678`, `steem_timestamp="2026-08-17T00:00:00"`, `steem_sender="alice"`,
`gateway_account="steemvm-gateway"`, `amount_millisteem=1000000`,
`memo="svm-deposit steem1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqzxaysz"`, `asset=BRIDGE_ASSET_STEEM`.
`AuthInfo`: single signer, `SIGN_MODE_DIRECT`, `sequence=0`, `fee={amount: [], gas_limit: 600000}`
(fee-exempt). `SignDoc`: `chain_id="steemvm"` (a fixed test value, not the mainnet chain-id
`SteemVM-Manaslu-81630`), `account_number=0`.

```
body_bytes_hex:      0af4010a282f737465656d766d2e737465656d6272696467652e76312e4d73674174746573744465706f73697412c7010a2c737465656d31306530353235736672663533796832616c6a6d6d33736e396a71356e6a6b376c6a3438726474122761626331323364656634353661626331323364656634353661626331323364656634353637383920cec2f1052a13323032362d30382d31375430303a30303a30303205616c6963653a0f737465656d766d2d6761746577617940c0843d4a3873766d2d6465706f73697420737465656d3171717171717171717171717171717171717171717171717171717171717171717a786179737a
auth_info_bytes_hex: 0a580a500a292f636f736d6f732e65766d2e63727970746f2e76312e657468736563703235366b312e5075624b657912230a210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f8179812040a020801120410c0cf24
sign_doc_bytes_hex:  0af7010af4010a282f737465656d766d2e737465656d6272696467652e76312e4d73674174746573744465706f73697412c7010a2c737465656d31306530353235736672663533796832616c6a6d6d33736e396a71356e6a6b376c6a3438726474122761626331323364656634353661626331323364656634353661626331323364656634353637383920cec2f1052a13323032362d30382d31375430303a30303a30303205616c6963653a0f737465656d766d2d6761746577617940c0843d4a3873766d2d6465706f73697420737465656d3171717171717171717171717171717171717171717171717171717171717171717a786179737a12600a580a500a292f636f736d6f732e65766d2e63727970746f2e76312e657468736563703235366b312e5075624b657912230a210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f8179812040a020801120410c0cf241a07737465656d766d
keccak256_digest_hex: 6e0e34f350dc69f8436809664007e133499a17d6137aa36ee1981b8e78afa656
signature_hex:        1b8d87ddc22055791a1529c02e27d2e7995e7ffcf9978c41a5a44a44f9e40fb304ea3be7769a235db03e1dbb99f2c61f0d6f699c5dadb90a4eadad887de882dd00
signature_length:     65 (R||S||V; V = 0x00, a raw recovery id — confirmed low-S: verified against secp256k1.verify(..., {lowS:true}))
```

`tx_bytes` (base64 `TxRaw`, ready to POST as `{"tx_bytes": ..., "mode": "BROADCAST_MODE_SYNC"}` —
note `account_number=0`/`sequence=0` and the placeholder gateway/memo fields mean this exact tx will
be rejected by a real chain unless replayed against an account genuinely at that number/sequence;
it's a byte-format vector, not a tx meant to be broadcast as-is):

```
CvcBCvQBCigvc3RlZW12bS5zdGVlbWJyaWRnZS52MS5Nc2dBdHRlc3REZXBvc2l0EscBCixzdGVlbTEwZTA1MjVzZnJmNTN5aDJhbGptbTNzbjlqcTVuams3bGo0OHJkdBInYWJjMTIzZGVmNDU2YWJjMTIzZGVmNDU2YWJjMTIzZGVmNDU2Nzg5IM7C8QUqEzIwMjYtMDgtMTdUMDA6MDA6MDAyBWFsaWNlOg9zdGVlbXZtLWdhdGV3YXlAwIQ9Sjhzdm0tZGVwb3NpdCBzdGVlbTFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXp4YXlzehJgClgKUAopL2Nvc21vcy5ldm0uY3J5cHRvLnYxLmV0aHNlY3AyNTZrMS5QdWJLZXkSIwohAnm+Zn753LusVaBilc6HCwcCm/zbLc4o2VnygVsW+BeYEgQKAggBEgQQwM8kGkEbjYfdwiBVeRoVKcAuJ9LnmV5//PmXjEGlpEpE+eQPswTqO+d2miNdsD4du5nyxh8Nb2mcXa25Ck6trYh96ILdAA==
```

### Price-feed vector

Fixed salt `a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6` and rate map
`{STEEM/USD_External: "0.523", SBD/USD_External: "1.01", STEEM/SBD_Internal: "0.518", Price_Feed: "0.52"}`:

```
exchangeRates string: Price_Feed:0.520000000000000000,SBD/USD_External:1.010000000000000000,STEEM/SBD_Internal:0.518000000000000000,STEEM/USD_External:0.523000000000000000
validator:             steem10e0525sfrf53yh2aljmm3sn9jq5njk7lj48rdt
commit_hash (sha256, truncated 40 hex chars): aa83a62ac7bebf100aa5d5690d2cbd6af8dbf679
```

(Recomputed after the pair-name rename below §7 — `Price_Feed` now sorts first, changing both the
string and the hash from the original vector.)

**Status: offline vectors confirmed** (all key/address/signing-shape/price-hash values above were
computed and independently re-verified, not assumed — see `oracle/js/test/signingVectors.test.ts`
and `oracle/js/test/decimalFmt.test.ts`).

### Python client (Milestone 1): live-broadcast confirmation

The `go.mod` blocker noted above (mid-flight, concurrent dependency-migration on the main checkout)
was worked around for this spike by building a throwaway isolated devnet from the last known-good
pre-migration commit (`git worktree` at a detached commit, no changes to the main checkout) — the
signing/broadcast wire protocol this section pins down is independent of the Go module graph, so a
pre-migration binary is exactly as valid a target as a post-migration one for this purpose. Using a
different fixed key (mnemonic-derived, not the `private_key=1` vector above — see
`oracle/python/tests/test_signing_vectors.py` for the full reproduction), a real
`MsgAttestDeposit` signed and broadcast against that devnet (fresh genesis, bridge enabled, this
key as the sole bonded validator) returned **`tx_response.code == 0`** at height 12
(`gas_used=171697` of `gas_wanted=600000`), with `deposit_created` → `deposit_confirmed`
(`confirmed_ratio=1.000000000000000000`, single validator = 100% of voting power) →
`deposit_minted` events crediting `998000000000000000asteem` (`1000 millisteem × 10^15` gross,
minus a `2000000000000000asteem` bridge fee) to the destination. Signature: 65 bytes, `R‖S‖V`,
`V=0`, low-S — confirming §2's claims exactly. `GET /cosmos/auth/v1beta1/accounts/{address}`
confirmed a plain `BaseAccount` with `account_number`/`sequence` as JSON strings, per §4.

This closes out the "live-broadcast confirmation still outstanding" gap for at least one client
language; **JS (Milestone 2) and Go should still re-run their own live-broadcast half of the spike**
once the Part A dependency migration lands on the main checkout, since their vectors above are
offline-only.

### JS client (Milestone 2): live-broadcast confirmation

Re-run after the cosmos/evm v0.6.0→v0.7.0 migration landed on the main checkout (commits `7c378a2`,
`c439eb6`), so this spike built the current post-migration `steemvmd` directly — no worktree/old-commit
workaround needed. Devnet: fresh `steemvmd init` (not the tracked `Instructions/genesis.json`, which is
real production validator data and not bootable standalone — see the top of this file's history), with
`app_state.steembridge.params.bridge_enabled = true` and `gateway_account = "steemvm-gateway"` patched
in, `name_service_enabled` left `false` (so the validator-identity ante gate — `app/ante_steembridge.go`
— stays waived and a plain `MsgCreateValidator` gentx works), and `app_state.bank.denom_metadata`
populated with the standard `asteem`/`steem` entry (a fresh `steemvmd init` genesis omits this, and
`cosmos/evm`'s `x/vm` `InitGenesis` panics without it: `"error initializing evm coin info: denom
metadata asteem could not be found"` — unrelated to the bridge, needed for any fresh non-production
genesis on this chain). Also needed: `config.toml`'s `[mempool] type = "app"` (this app always wires its
own EVM-aware mempool as of cosmos/evm v0.7.0; the CometBFT default `"flood"` fails startup with `"EVM
mempool enabled, but comet-bft has invalid config.toml:mempool.type"`), `api.enable = true` and
`api.address = "tcp://0.0.0.0:1317"` in `app.toml` (both default off/loopback-only). One `eth_secp256k1`
key (`steemvmd keys add --key-type eth_secp256k1`) as the sole gentx validator, exported via `steemvmd
keys unsafe-export-eth-key` for use as `SPIKE_PRIVATE_KEY_HEX`.

Using `oracle/js/src/signer.ts` and `src/broadcast.ts` completely unmodified — no hand-rolled
signing/broadcast path — via a throwaway `oracle/js/scripts/spike.ts` that builds a real
`MsgAttestDeposit` and calls `broadcastAttestations()`. Result: **`tx_response.code == 0`** at height 25
(`gas_used=168015` of `gas_wanted=600000`), with `deposit_created` → `deposit_confirmed`
(`confirmed_ratio=1.000000000000000000`, single validator = 100% of voting power) → `deposit_minted`
crediting `997500000000000000000asteem` to the destination (`1,000,000` millisteem × `10^15` =
`1e21` gross, minus the `25`bps bridge fee = `2.5e18`, net `9.975e20` — arithmetic matches
`x/oracle/bridge/types/amounts.go` and the `BridgeFeeBps` default exactly). `GET
/cosmos/auth/v1beta1/accounts/{address}` confirmed a plain `BaseAccount` with `account_number`/
`sequence` as JSON strings, per §4 — `broadcast.ts`'s `fetchAccount()` doc comment is updated to cite
this run directly instead of the earlier, not-yet-backed "empirically verified" claim. Signature format
is confirmed 65 bytes `R‖S‖V` low-S by construction (`signer.ts`'s `signDirect()` always emits that
shape, asserted offline in `test/signingVectors.test.ts`) and confirmed *sufficient* by this run, since
a malformed signature would have failed `SigVerificationDecorator` and never reached deposit resolution.

This closes the JS live-broadcast gap alongside Python's. The throwaway devnet (its container and the
`steemvm-js-devnet-home` volume) was torn down after this spike; nothing under `oracle/js/` depends on
it existing. The shared `steemvm-build-gopath`/`steemvm-build-cache` build-cache volumes were reused
(not created by this spike) and were left in place. **Go (`oracle/go`) is the one client that still
hasn't re-run its own live-broadcast half of the spike** against the post-migration build.

## 10. Duty gate: bonded and not jailed

A client broadcasts **nothing** — no bridge attestation, no price prevote, no price vote — unless
its validator can have those txs accepted: the REST/gRPC staking `validator` record exists, its
`status` is `BOND_STATUS_BONDED`, **and** `jailed` is `false`. Any other state is rejected by the
chain, and price-feed txs are not fee-exempt (§3), so broadcasting them anyway only pays gas for
guaranteed failures every vote period.

- **Bridge cycle:** checked every poll; idle while the gate is closed (logged once).
- **Price feeder:** checked once per *new* vote period, **before** fetching prices or building
  messages — so a jailed validator also makes no external price-API calls.
  - A definitive answer (jailed / not bonded / not a validator) marks the period handled: skipped.
  - A failed lookup (node unreachable) broadcasts nothing and does **not** mark the period
    handled — it retries on the next poll.
  - Idle and resume are each logged once per change, not every poll.
- Skipping periods needs no special handling: the feeder only ever reveals the commit from the
  period immediately before (§7), so a commit stranded by a jailed gap is abandoned, never
  mis-revealed. After an unjail the feeder simply starts with a fresh prevote.

Implementations: `oracle/go/relayer/validatorgate.go`,
`oracle/python/src/steemvm_oracle/validator_gate.py`, `oracle/js/src/validatorGate.ts` — each with
the same test table.

## 11. svm.bank multisig signer

Opt-in (`ORACLE_MULTISIG_ENABLED=true`). Each client runs it in its own loop beside the relay:
it pays SVM withdrawals out of **@svm.bank** and keeps svm.bank's authority equal to the
validators' stake, through the `svm_ms` proposal protocol in `oracle/multisigguide.md` §2.
Implementations: `oracle/go/multisig` + `oracle/go/steemtx`,
`oracle/python/src/steemvm_oracle/multisig/`, `oracle/js/src/multisig/`.

**Conformance.** `oracle/multisig/vectors.json` is shared by all three clients. It holds
mainnet transactions (serialization, digest, ID, signature recovery), a key, assets, exact
apportionment cases, and real `svm_ms` metadata with the approvals it must verify. Every client
runs it at startup and refuses to start unless it passes. The three clients produce byte-identical
`svm_ms` content for the same inputs.

### 11.1 Keys

The validator's Steem **active** key is the only Steem secret (`ORACLE_STEEM_ACTIVE_WIF`).

- svm.bank's owner, active and posting authorities hold only validator `account_auths`. Steem
  resolves each through the validator's *active* authority, so owner changes are signed with
  active keys too.
- The `account_update2` that publishes votes is posting-level. Active authority satisfies it.

A client refuses to start if any of these is set: `ORACLE_STEEM_OWNER_WIF`, `ORACLE_STEEM_OWNER`,
`ORACLE_STEEM_POSTING_WIF`, `ORACLE_STEEM_MASTER_PASSWORD`, `ORACLE_STEEM_PASSWORD`, `OWNER`,
`POSTING`, `MASTER_PASSWORD`.

It also refuses to start (and retries every 30 s) unless all of these hold:

- its Steem account is its validator's moniker, an ACTIVE name link owned by the operator;
- the key meets that account's active threshold;
- the key is **not** one of the account's owner keys.

### 11.2 Stake-proportional authority (exact)

**Input.** Validators that are bonded, not jailed, and whose moniker is an ACTIVE name link owned by
the operator. Each gives `(steem_account, tokens)`, with tokens an arbitrary-precision integer.

1. Drop zero stakes. Sort by tokens descending, then account ascending (byte order). Keep the top
   40.
2. `T = Σ tokens`. For each validator, `q_i = (10000·t_i) div T` and `r_i = (10000·t_i) mod T`.
3. `deficit = 10000 − Σ q_i`. Add 1 to the `deficit` entries with the largest `r_i`, breaking ties by
   account ascending.
4. Minimum weight 1. In account order, set each zero weight to 1 and take that unit from the current
   largest weight (ties by account ascending).
5. `threshold = ceil(10000 · P / 100)`, where `P = ORACLE_MULTISIG_THRESHOLD_PERCENT` (default 75,
   giving 7500).
6. Sort `account_auths` by name, with `key_auths = []`. Owner, active and posting are identical, and
   `memo_key` is copied unchanged.

Weights sum to exactly 10000. This replaces the float rounding of an earlier chain's hand-built
authority, which drifted to 10003 / 7503. Mainnet's svm.bank authority is maintained by this
algorithm.

### 11.3 Snapshot rule (validator-set proposals)

Checkpoints are `S = floor((H − 10) / 1000) · 1000`, where `H` is the SVM tip.

- **Proposer.** Computes the authority at height `S` and titles the proposal `Validator set @svm:<S>`.
- **Reviewers.** Recompute at `S` using historical reads (`x-cosmos-block-height` / query height).
  A reviewer approves only if all of these hold:
  - `S` is a multiple of 1000;
  - `S` is at most 3000 blocks old;
  - owner, active and posting each equal the recomputed authority byte for byte;
  - the memo key is unchanged;
  - the change exceeds the tolerance (below).
- **Abstain** when the reviewer's node is below `S` or `S` has been pruned.

**When to propose.** Only when membership changes or a weight moves by more than
`ORACLE_MULTISIG_REWEIGHT_TOLERANCE` points (default 50). Also wait 60 minutes after the last owner
change, which is a Steem rule.

### 11.4 Payouts

A payout is one Steem transaction with exactly two operations, in this order:

```json
["transfer", { "from": "svm.bank", "to": "<destination>", "amount": "12.345 STEEM", "memo": "<the user's memo>" }]
["custom_json", { "required_auths": ["svm.bank"], "required_posting_auths": [], "id": "svm-withdrawal", "json": "{\"withdrawal_id\":\"7\"}" }]
```

The `custom_json` is the **link**. Only svm.bank's active authority can sign it, so it can't be forged,
and it needs nothing beyond the active authority the transfer already needs. Its `json` is exactly
`{"withdrawal_id":"<id>"}`: decimal in a string, no leading zeros, no whitespace, no other keys.
`required_auths` is exactly `["svm.bank"]` and `required_posting_auths` is empty. The relays read this
link and then attest the payout with `MsgAttestWithdrawalPayout`, and the withdrawal becomes PROCESSED.

The memo is the one the user gave when bridging out, byte for byte, so an exchange deposit tag arrives
intact. It carries no meaning for the bridge. The chain limits it to 256 bytes of UTF-8 with no control
characters, because every signer copies it into a proposal in its account metadata.

It is approved only if all of these hold:

- withdrawal `<id>` is REQUESTED on SVM;
- `to` is its `destination_steem_account`;
- `amount` is its **net** `amount_millisteem`, formatted with 3 decimals, STEEM or SBD per its asset;
- `memo` is exactly its `memo`;
- the refund margin holds: `created_at + withdrawal_timeout_blocks − height ≥
  ORACLE_MULTISIG_PAYOUT_MARGIN_BLOCKS` (default 14400). A payout never races the automatic refund.
- svm.bank's history has no link for `<id>`. A memo in the history never counts as a payment.
- it is the **earliest correct live** proposal for that withdrawal, ordered by (created, id);
- this signer has not approved another unexpired proposal for that withdrawal. This is checked against
  its published votes *and* its local approval journal (§11.6).

Deny is final, so the policy only denies content that can never become correct. Anything that may
clear later is an **abstain**, re-reviewed every pass: a failed read, a withdrawal the node has not
seen yet, an earlier live duplicate, or an unexpired own approval of another proposal. Treasury and
recovery operations always abstain, so a human decides. A transfer without its link, any other
multi-operation proposal, and unknown proposals are denied.

The optional `ORACLE_MULTISIG_MAX_PER_TX_STEEM` / `_SBD` caps are unset by default. A payout over a
cap is abstained.

### 11.5 Proposing and executing

**Designated proposer.** The member at index `id mod N` for payouts, or `(S/1000) mod N` for the
validator set, where members are in name order. A member `k` places after it proposes once the
intent has been due for `k × 120 s`. Each signer approves at most one proposal per withdrawal, so
duplicates are harmless.

**Payout intents.** One per REQUESTED withdrawal that:

- is unpaid;
- has no live proposal;
- is outside the refund margin;
- is covered by svm.bank's balance.

**Execution.** Anyone may broadcast a `ready` proposal that its own policy still approves.

- It carries the minimal signature set, walked in sorted authority order.
- The creator broadcasts at once; others wait `4 s × (rank + 1)`.
- `Duplicate transaction` counts as success.
- Proposals live 58 minutes. Votes and the proposal go out in one `account_update2` per pass, signed
  with the active key, as a read-modify-write that preserves every other metadata key.

### 11.6 State files (`ORACLE_STATE_DIR`, shared by all three clients)

**History index** (`svm_bank_history.json`). Paid withdrawal IDs, executed trx IDs and the last
owner change. Deleting the file only triggers a rescan.

The node asserts `start ≥ limit` and returns `[start − limit, start]`, so a sync takes two kinds
of request:

- **Newest window**, with `start = head_block_number`. The node clamps it to the newest entry, and
  because it changes every block a caching node can't serve it stale.
- **Gap behind it**, paged forward with `start = next_seq + 100`. That history is immutable.

An empty answer is an error, never an empty history: every account's history starts with its
creation. When no node serves the history, the index is rebuilt from raw blocks instead
(`multisigguide.md` §4.1). `scanned_block` is the Steem block up to which the index is complete;
a history sync sets it to `head_block_number − 20`. Go omits it while it is 0.
```json
{ "next_seq": 101, "paid": { "6": "<trx_id>" }, "executed": { "<trx_id>": "2026-10-14T12:00:00" }, "last_owner_change": "2026-10-11T00:44:03", "scanned_block": 111398514 }
```

**Approval journal** (`svm_bank_approvals.json`). This is write-ahead: it is saved before any
signature is published. A corrupt journal stops the signer; delete it only after the signer has been
stopped for over an hour.
```json
{ "approvals": { "<proposal id>": { "subject": "withdrawal:6", "expiration": "2026-10-14T12:58:00" } } }
```

**One signer per validator.** The signer holds an exclusive `flock` on `svm_bank_signer.lock`.

### 11.7 Environment

| Variable | Default |
|---|---|
| `ORACLE_MULTISIG_ENABLED` | `false` |
| `ORACLE_STEEM_ACTIVE_WIF` | required when enabled |
| `ORACLE_STEEM_RPCS` | none: comma-separated extra Steem nodes, own node first. `ORACLE_STEEM_RPC` is appended and duplicates are dropped. The whole oracle uses the list (relay, prices, signer) with failover and cooldown (`multisigguide.md` §4.1). |
| `ORACLE_MULTISIG_INTERVAL` | `10s` |
| `ORACLE_MULTISIG_THRESHOLD_PERCENT` | `75` |
| `ORACLE_MULTISIG_REWEIGHT_TOLERANCE` | `50` |
| `ORACLE_MULTISIG_PAYOUT_MARGIN_BLOCKS` | `14400` |
| `ORACLE_MULTISIG_PROPOSE` / `ORACLE_MULTISIG_EXECUTE` | `true` |
| `ORACLE_MULTISIG_DRY_RUN` | `false` (logs decisions, publishes nothing) |
| `ORACLE_MULTISIG_MAX_PER_TX_STEEM` / `_SBD` | unset (no cap) |

The threshold, tolerance and margin must be identical on every validator: they are consensus rules
between signers.

## 12. Steem anchor

A chain's genesis records the **Steem anchor**: the Steem block the chain starts from, and that
block's ID. They are the bridge params `relayer_start_block` and `relayer_start_block_id`.
`launch-genesis.sh` records Steem's last irreversible block at genesis time. A Steem block ID begins
with the block number in 8 hex digits, and the chain's param validation checks the two agree.

**On-chain.** Any `MsgAttestDeposit`, `MsgSubmitNameRegistration` or `MsgAttestWithdrawalPayout`
whose `steem_block` is below `relayer_start_block` is rejected with `ErrSteemBlockBeforeAnchor`.
This applies in both the msg servers and the ante fee-exemption pre-checks. Steem history from
before the chain existed can therefore never be attested. That covers a previous chain's deposits to
the same gateway, and its payouts, whose withdrawal IDs collide with this chain's.

**Every oracle**, before attesting anything:

1. If `relayer_start_block_id` is set, fetch block `relayer_start_block` from its own Steem RPC
   (`condenser_api.get_block`). Compare its `block_id`.
   - If the IDs differ, the RPC is on another network, or this node has the wrong genesis. The
     oracle attests nothing, logs `steem anchor mismatch` every cycle, and never caches it as
     verified.
   - Once the ID matches, it is verified for the life of the process. If governance moves the anchor,
     the oracle verifies the new one.
2. Never scan below the anchor. The cursor (the last scanned block) is at least
   `relayer_start_block − 1`, both on first run (even with a lower `ORACLE_START_BLOCK`) and for a
   saved cursor, such as a state volume kept from a previous chain.

`relayer_start_block = 0` means no anchor: nothing is verified or rejected.

Implementations: `oracle/go/relayer/anchor.go`, `oracle/python/src/steemvm_oracle/relayer.py`
(`verify_steem_anchor`, `_anchored_cursor`), `oracle/js/src/steemAnchor.ts`. Each has the same
tests.

## 13. Bridge to BNB Chain

Specified in `docs/evm-bridge/SPEC.md`; the Go client (`oracle/go/evmbridge/`) is the reference. What a client in another
language must do exactly the same way:

- **Weights and digests:** reproduce `oracle/evmbridge/vectors.json`. Contract ABIs are in `oracle/evmbridge/abi/`.
- **Never sign what only the hub or a public RPC says.** Compute digests locally. Read withdrawals from the operator's own node,
  and recompute a validator set from stake at the set's block. If the node no longer has that block, compare with current stake,
  allowing 50 points per weight.
- **Tokens:** read the list from `SvmBridgeTokens.listed()` on the operator's own node. Hold back the confirmation of a transfer whose
  token isn't on it yet. Before confirming `ADD_TOKEN`, check that two providers show the token at `wrappedAt(asset)` (home SteemVM) or at
  its own address (home BNB). Amounts have the token's own decimals.
- **BNB records:** two different providers, finalized blocks, three requests each (newest block, at most 3 minutes old; finalized height; then `snapshot`).
  If one fails, is stuck, or they contradict each other, ask further ones until two agree. One provider counts once, however often it repeats something.
- **Providers:** compare names in lower case with only `a`-`z` and `0`-`9`; refuse names with anything but those and ` .-_`. Two names on the same https host are one provider.
  Check `eth_chainId`, don't follow redirects, and limit each answer to 5 MB after unpacking. Ask them in an order nobody else can work out (Go derives it from the bridge key).
- **Text from a contract or a provider** (names, symbols, addresses, errors) is shown with everything but printable ASCII escaped. Never log a provider's full address: it may hold an API key.
- **Turns:** sort addresses by `keccak256(utf8(item) ‖ address)`. The turn number is `floor((now − start) / length) mod count`, and
  only that messenger may send. `length` is 20 s (60 s on Sepolia). A pause has no turns: every messenger sends it at once. `address` is the messenger's operator address. In item names the
  contract address is the EIP-55 string:

  | Item | Name | Start |
  |---|---|---|
  | Withdrawal | `deliver <minter> <id>` | when it first reached 7500 (`signaturesOf`) |
  | Validator set | `set <set hash> <level>` (1 with 6667, 2 with 7500, 3 with 9000) | level 3: when it first reached 7500; level 2: 10 minutes later; level 1: an hour after `createdAt` |
  | Action | `action <minter> <number>` | `passedAt` |
  | End of a wait on BNB | `apply <minter> <number>`; for a validator set `apply set <set hash>` | `readyAt` + 5 s |

- **Messenger fee:** every member of the active set calls `SvmBridgeFees.reportFee` when its own report is over 12 hours old or more than 10% off,
  at most every 10 minutes: `gas × gasPrice × 1.15 × 1.10 × (STEEM per BNB)`, rounded up to 0.001 STEEM. `gas` is 300,000 + 1,000 per validator in the set
  + 6,200 per signature needed to reach 7500, heaviest first. `gasPrice` is the middle answer of all providers (the higher
  of two), and the messenger pays that price × 1.15, so the fee covers it.
  STEEM per BNB is Chainlink's BNB/USD on BNB Chain (`0x0567F2323251f0Aab15c8dFb1967E4e8A7D42aeE`; testnet `0x2514895c72f50D8bd4B4F9b1110F0D6bD2c97526`;
  the lower answer of two providers, at most 3 hours old) over `STEEM/USD_External` from the price precompile `0x…0902` (at most 24 hours old). If either is missing,
  take both prices from `ORACLE_PRICE_SOURCE`. Without a price, report nothing.
  The hub's fee at most doubles per hour: while `messengerFee == 2 × hourFee` and an hour has passed since `hourStart`, report again.
- **Votes only BNB puts into effect** (add or remove a messenger or token, upgrade there): if one passed more than a day ago and was never carried, propose the same again instead of signing the old one.
  While BNB's waiting upgrade is for the other contract, don't send one. An unpause with the value 0 opened a new bridge and isn't carried. With 9000 weight, an unpause is also carried while BNB runs, if BNB's `lifted` is lower and the pause it names
  is less than 2 days old.
- **A validator set's nonce** is `createdAt << 32 | number`. Compare only the lower 32 bits when you ask which set comes next. Send up to 9000 weight of signatures, not just 7500.
- **A set already waits on BNB** (`nextSet`, with its `level`): send the hub's pending set only if nothing waits, or
  - it's the same set and yours has a higher level, if the waiting one has level 1 or BNB is paused;
  - the waiting one has level 1 and yours a higher one;
  - the hub never made the waiting one, or BNB is paused and the two differ by a member or more than 50 points, and yours has a higher level, or level 3 and the higher nonce.
- **While a set waits,** start no other one, unless the waiting one has level 1, the hub never made it, or the bridge is paused. Warn every hour about a waiting set with level 1.
- **A strange set with level 3** raises the alarm but is no reason to pause again: a pause doesn't delete it.
- **An unsigned validator set:** if the pending set has no 6667 weight of signatures an hour after `createdAt`, start another one, unless this operator is `starter` or `barredUntil` hasn't passed.
- **Signatures:** anyone may hand them in. A repeated one changes nothing and costs its gas; a wrong one gives `NotValidator`.
- **Alarm:** stop signing at once, remember it across restarts, and vote to pause (SPEC §9). If the bridge key holds less than 0.02 STEEM, propose and hand in its signature from the operator address. Don't send it STEEM: whoever stole it takes that. Remember what an operator has cleared, and raise it again only for something new. While the bridge is
  paused, go on registering the validator's own new bridge key and signing validator sets.
- **Payouts** run beside the loop that reads BNB, never in it. After three failures try once a day. Skip SteemVM's module accounts: the chain refuses them only when the block is made, so there's no receipt.
- **Opening a new bridge:** only while the hub is started, paused and `pauseNonce` is 0, so it was never open. If the release names this hub (`oracle/evmbridge/published.json`), check that every proxy was created by the
  published transaction (mined, right sender and nonce, creation code of the release), that its code is in `code.json`, that BNB knows set 1 and isn't paused, and that the tokens are the same on both sides. Then vote for `unpause` with value 0. After any later pause, never vote by yourself.
- **Set 1 lists operator addresses.** While a set names this validator's operator address, the operator key signs for it, and the bridge key sends (`SvmBridgeSets.memberOf` resolves it). If BNB's set and the hub's name different keys of this validator, sign with both.
- **The bridge key's first STEEM:** send it 1 STEEM from the operator address, once per key, if the operator keeps at least 0.2.
- **A new bridge key** counts from the next validator set on. Until then the previous key signs that set.
- **A validator set made while a key was being replaced** may list the validator's other key: accept it if `SvmBridgeSets.operatorOfKey` names the same operator, or if it's the
  operator address itself (or its placeholder, `keccak256(abi.encode(operator))`): the validator registered its first key in that very block.
- **After a set change** repeat every report that isn't final yet: the hub then recounts it against the new set.
- State is in `evm_bridge_state.json` and the generated key in `evm_bridge_key` (both in `ORACLE_STATE_DIR`).

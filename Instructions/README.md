# Running a SteemVM Node & Becoming a Validator

This guide takes you from nothing to a running, staked validator using the
`docker-compose.yml` in the repository root. The compose setup seeds the node
config from the templates in this directory (`app.toml.example`,
`config.toml.example`) and, the first time it starts on an empty node home,
copies in `client.toml`/`genesis.json` (an existing home keeps its own copies).

The same guide, with more detail on the oracle, slashing and upgrades, is on the
documentation site: <https://docs.svmapp.com/validate> (source:
[blazeapps007/SvmDocs](https://github.com/blazeapps007/SvmDocs)).

> **New node?** Mainnet (`SteemVM-Manaslu-81630`) launched on release v0.0.8 and
> upgraded to v0.0.9 at block 595,320. One binary can't replay both sides of an
> upgrade, so a new node state-syncs from a recent snapshot on v0.0.9.
> `new-validator.sh` does this for you; section 2 covers a manual setup.

> **Read this first — validators must have a Steem identity.** SteemVM does not
> let anonymous validators join. To create a validator you must prove you own a
> Steem account by linking it to your chain address through the name service.
> Concretely, your validator's **moniker must be your Steem username**, and that
> username must have an **ACTIVE** name link pointing at **your validator key's
> address**. Since v0.0.9 your `details` field is free text.
> Steps 5 and 6 below do the linking; `create-validator` (step 9) is rejected
> until they are done.

## One-click validator on DigitalOcean

[![Run a SteemVM validator on DigitalOcean](https://img.shields.io/badge/DigitalOcean-Run%20a%20validator-0080FF?style=for-the-badge&logo=digitalocean&logoColor=white)](https://m.do.co/c/ca4fa7f3ca18)

The button is a DigitalOcean referral link: new accounts get trial credit. A
validator runs on a Droplet (a normal VPS). DigitalOcean's App Platform
"Deploy" button can't host one, because App Platform has no persistent disk
(the validator's keys and chain data would be lost on every restart) and no
raw TCP port for p2p.

1. Click the button and sign up (or log in).
2. **Create → Droplets**: **Ubuntu 24.04 LTS**, a Basic plan with at least
   **2 vCPU / 4 GB RAM / 80 GB SSD** (4 vCPU / 8 GB recommended), any region,
   and an SSH key or a root password.
3. Open the Droplet and click **Console** (a terminal in your browser — no
   SSH client needed).
4. Paste:

   ```sh
   curl -fsSL https://raw.githubusercontent.com/blazeapps007/SteemVirtualMachine-EVM/release/v0.0.9/install.sh | sudo bash
   ```

5. Enter your **Steem username** and your **Steem active private key** (shown
   as you paste it, so you can check it). It is checked against your account,
   used to pay the 0.001 STEEM name registration, and saved only in
   `oracle/.env` on your Droplet for the oracle's svm.bank signer. Never enter
   your owner key, posting key or master password.

The installer ([`install.sh`](../install.sh)) installs Docker, git and jq,
opens p2p port 26656 if `ufw` is on, clones this repository to `/opt/steemvm`,
and runs `new-validator.sh` with your answers (CoinGecko prices, state-sync
from `https://rpc.steemvmscan.com`). The setup then registers your name,
asks to send the 414 STEEM stake transfer from your account, waits for it to
arrive, creates the validator with 400 STEEM staked, and starts the oracle with
its svm.bank signer on.
If it stops part-way (a registration or funding timeout), finish with
`cd /opt/steemvm && ./reset.sh --rejoin-only`.

## Three ways to run a node

Pick one before diving in — all three end up as the same bonded validator,
they just differ in how much of the setup is automated and whether you run
under Docker at all.

- **Automated (`new-validator.sh`) — recommended for most people.** One
  interactive script drives everything steps 1–10 below do by hand: it fetches
  your Steem account's public keys, asks you to pick a price source
  (CoinMarketCap or CoinGecko), fetches the live genesis and peer list, starts
  the node and waits for it to sync (with automatic state-sync when the chain
  is old enough to serve snapshots — see the state-sync note in step 3), makes
  your key, sends the 0.001 STEEM name registration itself (signed with your
  Steem **active** key, which it asks for once — shown as you paste it,
  checked against your account — and saves to `oracle/.env` for the oracle's
  svm.bank signer), confirms the name with retries, sends the stake transfer
  (414 STEEM by default, after you confirm) and waits for it to be bridged in,
  builds `validator.json`, creates the validator with 400 STEEM, and wires up
  the oracle client. Still requires Docker. Run it from the repository root:

  ```sh
  ./new-validator.sh
  ```

  See the script's own header comment for flags (`--cleanup`,
  `--cleanup-full`, `--fix-config`) and env vars you can override
  (`STAKE_AMOUNT`, `BRIDGE_STEEM`, `ORACLE_PROFILE`, etc.). If anything about your setup is
  non-standard, or you'd rather understand/control each step yourself, use the
  manual path below instead — it's exactly what the script automates.
- **Already ran a node on an earlier SteemVM chain (e.g. a testnet)? Run
  `./reset.sh`** from the repository root (or `./update.sh`, which hands over to
  it when the release moves to a new chain). It keeps your keys, address and
  `oracle/.env`, moves the node to `SteemVM-Manaslu-81630` (its genesis, checked
  against the network's; EVM chain-id `81630`; state-sync from
  `https://rpc.steemvmscan.com`), then rejoins as a validator: it asks for your
  Steem **active** key once (unless `oracle/.env` already has it), sends the
  0.001 STEEM name registration, confirms the name, waits until your address
  holds the stake (bridge it in yourself: a 414 STEEM transfer covers the
  default `STAKE_AMOUNT` of 400 STEEM plus the 0.25% fee), creates the validator
  — always leaving at least 1 STEEM liquid for fees — and restarts your oracle
  on its published image. `./reset.sh --rejoin-only` resumes after a funding
  timeout.
- **Manual Docker Compose** — steps 1–10 below, one command at a time. Use
  this if the script doesn't fit your setup, or you want to understand what
  each step actually does before trusting it to automation.
- **Build from source / bare-metal (no Docker)** — see
  [Running without Docker](#running-without-docker) below. Same validator
  onboarding (key, name link, `validator.json`, staking) as the Docker path —
  the only thing that differs is how you build and run `steemvmd` itself.

**The manual Docker Compose path at a glance:**

| Step | What |
|---|---|
| 1–3 | Install Docker, start the node, wait for sync |
| 4 | Create your key (your chain address) |
| 5 | Send `0.001 STEEM` with memo `svm-register <address>` |
| 6 | Confirm the name is yours → link goes ACTIVE |
| 7 | Bridge in STEEM for the self-stake |
| 8–9 | Build `validator.json` and create the validator |
| 10 | Run an oracle client: attestations, price feed, svm.bank signer |

> **Placeholders**: anything in `<angle brackets>` below is a value you must
> substitute — replace the brackets too. Pasting `<your-address>` literally
> makes the shell try to read from a file and fail with
> `bash: your-address: No such file or directory`.

## 1. Prerequisites: Docker and Docker Compose

Make sure both are installed before anything else:

```sh
docker --version
docker compose version
```

If either command fails, install [Docker Desktop](https://docs.docker.com/get-docker/)
(Windows/macOS) or [Docker Engine + the Compose plugin](https://docs.docker.com/engine/install/)
(Linux), then re-check.

## 2. Start the node

A new node must state-sync: replaying from genesis stops, because the chain has
been through an upgrade. Before the first start, copy
`Instructions/config.toml.example` to `Instructions/config.toml` and fill in its
`[statesync]` section (steps 2 and 3 of "Faster resync via state-sync" in
Troubleshooting). Optionally set your moniker in the same file, then start the node.

### (Optional) set your node moniker

Open [`Instructions/config.toml`](config.toml) and change the moniker from
`your_username` to your Steem username:

```toml
# A custom human readable name for this node
moniker = "blazed007"
```

This is only the node's cosmetic P2P label (shown in RPC `/status` and to peers).
It is **not verified** and is **not** your on-chain validator identity — that is
the separate `moniker` you set in `validator.json` (step 8), which *must* be your
Steem username and *is* verified. Set it in `Instructions/config.toml` **before
the first start**: the compose setup copies `app.toml`, `config.toml` and
`client.toml` from `Instructions/` into the node home only when it initializes
an empty home. After that the node reads its own copy, `~/.steemvm/config/config.toml`
on the host; to change the moniker later, edit that file and restart the node
(`docker compose restart steemvm`).

### Then start the node

From the repository root:

```sh
docker compose up -d
docker compose logs -f
```

The first start pulls the published `steemblazer/steemvmd:v0.0.9` image (if it
can't be pulled, compose builds it once from the repo-root `Dockerfile`). Once
the image is ready the node restores a recent snapshot and follows the chain via
normal block sync. The node's home — keys,
config and chain data — is your host's `~/.steemvm` (override with
`STEEMVM_HOME`), bind-mounted into the container. The oracle client is a
separate service you start later with a Compose profile (section 10); it does
not start with `docker compose up -d`.

## 3. Wait for block sync

The node must be fully synced before you do anything else. Check sync status:

```sh
curl -s http://localhost:26657/status | grep catching_up
```

Wait until it reports `"catching_up": false`. You can also watch the block
height climb in the logs (`docker compose logs -f`). Docker keeps at most 20 MB of
logs per container (`x-logging` in `docker-compose.yml`).

Every start of the node container first refreshes `persistent_peers` from the
live network (`update_peers.sh`, about 10 seconds). To keep your own peer list,
set `UPDATE_PEERS=0` in the repo-root `.env`; a node with `pex = false` (behind
sentries) is skipped by itself.

> **Serving snapshots (for state-sync).** So that *future* validators can
> state-sync, nodes need to produce snapshots. `Instructions/app.toml` ships with
> `[state-sync] snapshot-interval = 1000`, so a fresh node serves them
> automatically. If you're an **existing** operator (your `app.toml` predates
> this), set `snapshot-interval = 1000` in `Instructions/app.toml` and restart
> (`docker compose up -d`) to start serving. State-sync fetches snapshot chunks
> over p2p from your `persistent_peers`, so at least a couple of reachable peers
> must have snapshots for it to work — the first one appears at the next block
> height that's a multiple of 1000 after you enable it.

## 4. Create your address (key)

Create a key inside the running container. `blazed007` is just the **local
keyring name** — use whatever you like, but use the same name everywhere below:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd keys add blazed007 --key-type eth_secp256k1 --keyring-backend test --home /root/.steemvm
```

This prints your `steem...` address **and a mnemonic phrase. Write the
mnemonic down and keep it safe — it is the only way to recover the key.**

Print the address again any time (you will need it in step 5):

```sh
docker exec steemvm-node /root/go/bin/steemvmd keys show blazed007 -a --keyring-backend test --home /root/.steemvm
```

> **Key type**: SteemVM uses Ethermint/Evmos-style `eth_secp256k1` keys at
> BIP44 coin type 60 (this is the binary's default; the explicit
> `--key-type eth_secp256k1` just guards against older builds). This means
> your mnemonic is **MetaMask-compatible**: importing it into MetaMask gives
> you the exact same account — the `steem...` address and the `0x...`
> address are two views of the same key. Do NOT create keys with the plain
> `secp256k1` type: those accounts cannot sign EVM transactions and their
> mnemonic derives a different address in MetaMask.

> The `test` keyring stores keys unencrypted in the node home
> (`~/.steemvm/keyring-test` on the host). Back up the mnemonic, keep the host
> locked down, and keep only what the validator needs on this key.

## 5. Link your Steem account (send 0.001 STEEM)

From **the Steem account you want your validator to be known as**, send a
transfer on the Steem blockchain:

| Field | Value |
|---|---|
| **To** | `svm.bank` (the gateway account) |
| **Amount** | `0.001 STEEM` (the minimum; more is fine) |
| **Memo** | `svm-register <your steem1... address from step 4>` |

Example memo:

```
svm-register steem1rjy2n2gcu9qjdcftz3vhu5hy2r2lh6kvht06gk
```

Use any Steem wallet (steemit.com wallet, Keychain, etc.). Two things that
trip people up:

- **The sending account is the name that gets linked.** If you send from
  `blazed007`, then `blazed007` is the username you must later use as your
  validator moniker. Sending from the wrong account links the wrong name.
- **The memo address must be your validator key's address** (step 4). The
  chain checks that the linked address is the same account that creates the
  validator — a link to some other address will not let you validate.
  A `0x...` address works too; it is the same account.

Validators' relayers watch Steem's last irreversible block and attest your
transfer automatically — usually within a minute or two. Once validators
holding at least 2/3 of bonded stake have attested it, the registration
moves to `AWAITING_CONFIRMATION`. Watch for it:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge \
  awaiting-name-registrations-by-destination <your-address>
```

Note the `id` in the output — that is your `registration_id` for step 6.
You can also list every registration ever made for your Steem name:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge \
  name-registrations-by-account blazed007
```

> At this point the chain also credits the `0.001 STEEM` you sent to your
> address as `asteem`, so a brand-new address has a little gas to work with.

## 6. Confirm the name is yours

Attestation proves the transfer happened; **confirmation proves you control
the destination address.** The link is not ACTIVE until you confirm it, and
only the address in the memo can do so.

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd tx steembridge confirm-name <registration-id> \
  --from blazed007 --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 --fees 0asteem -y
```

Valid confirmations are **fee-exempt on the CLI path**, so `--fees 0asteem`
works even with an empty balance. (Prefer MetaMask? Call
`confirmName(<registration-id>)` on the precompile at
`0x0000000000000000000000000000000000000900` — see section 11. That path pays
normal gas, which the credited registration fee covers.)

Verify the link is live — this must print **your** address:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge resolve-name blazed007
```

The reverse lookup should list your name:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge names-by-address <your-address>
```

Only once `resolve-name` returns your address are you allowed to create a
validator. (Re-linking later is allowed: a newer confirmed registration
supersedes the old link.)

## 7. Bridge in your stake

**There is no inflation and no faucet: every coin on the chain was bridged in
from Steem** (the genesis validator's allocation too, backed by a transfer to
`svm.bank` before launch). Before creating a validator, send STEEM from your
Steem account to `svm.bank` with memo `svm-deposit <your steem1... address>`
(the bare address works too) and wait until it arrives. You need enough to
cover the self-stake (the `amount` in step 8), a little extra for gas, and the
bridge's 0.25% fee. `new-validator.sh` does this for you: by default it asks to
send 414 STEEM, which arrives as 412.965 STEEM; it stakes 400 and leaves 12.965
liquid. You can stake more later (see "Add more stake later" in step 9).
Check your balance with:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query bank balances $(docker exec steemvm-node /root/go/bin/steemvmd keys show blazed007 -a --keyring-backend test --home /root/.steemvm)
```

## 8. Create validator.json

First get **your node's** consensus public key:

```sh
docker exec steemvm-node /root/go/bin/steemvmd comet show-validator --home /root/.steemvm
```

Then collect your Steem account's three **public** keys. They are public data —
fetch them straight from a Steem node (replace `blazed007` with your account):

```sh
curl -s https://api.steemit.com -X POST -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","method":"condenser_api.get_accounts","params":[["blazed007"]],"id":1}' \
  | python3 -c "import sys,json; d=json.load(sys.stdin)['result'][0]; \
print('owner  ', d['owner']['key_auths'][0][0]); \
print('active ', d['active']['key_auths'][0][0]); \
print('posting', d['posting']['key_auths'][0][0])"
```

> These are **public** keys (they start with `STM`). Never put a private key
> (`5...` / `P5...`) in this file — it would be published on-chain forever.

Now create `validator.json` in the **repository root** (the repo is mounted
into the container at `/workspace`, so the file appears there as
`/workspace/validator.json`). Paste your own consensus pubkey and your own
Steem keys — the values below are examples and will NOT work on your node:

```sh
cat > validator.json <<'EOF'
{
  "pubkey": {"@type":"/cosmos.crypto.ed25519.PubKey","key":"xZYrcNf4q0nRQ7h/BTsjcR82HH28UnkeZzBWeZQKNJo="},
  "amount": "1000000000000000000000asteem",
  "moniker": "blazed007",
  "identity": "",
  "website": "",
  "security": "",
  "details": "owner=STM<your-owner-key>;active=STM<your-active-key>;posting=STM<your-posting-key>",
  "commission-rate": "0.10",
  "commission-max-rate": "0.20",
  "commission-max-change-rate": "0.01",
  "min-self-delegation": "1"
}
EOF
```

Field notes:

- **`moniker` must be your Steem username** — the exact account you sent the
  `svm-register` transfer from in step 5, now ACTIVE-linked to this key. It is
  no longer a free-form display name: the chain verifies this username resolves
  to this validator's own account.
- **`details` until the v0.0.9 upgrade height** is mandatory and must parse as
  `owner=STM…;active=STM…;posting=STM…` — the three keys from above, separated
  by `;`, in any order. Do **not** put your username here; the moniker carries
  it. Each key is format-checked on-chain, so a malformed `STM…` value is
  rejected. **From v0.0.9, `details` is free text** (or empty): the keys are no
  longer required, and leaving them in is harmless.
- `amount` is your self-stake in `asteem` (18 decimals):
  `1000000000000000000000asteem` = 1000 STEEM. It must be covered by your
  bridged balance (step 7).
- `commission-*` and `min-self-delegation` are standard Cosmos staking
  settings; the values above are sane defaults.

## 9. Stake (create the validator)

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd tx staking create-validator /workspace/validator.json \
  --from blazed007 --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 \
  --gas-prices 1000000000asteem -y
```

Confirm your validator is live and bonded:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query staking validators
```

Your moniker should appear with `status: BOND_STATUS_BONDED`. Read your
recorded Steem identity back at any time (accepts `steemvaloper…`, `steem1…`,
or `0x…`):

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge validator-identity <your-valoper-address>
```

> **Editing later**: `tx staking edit-validator` is held to the same rule. An
> edit that leaves the moniker untouched is fine (from v0.0.9 you may change
> `details` freely), but one that changes the moniker to something that doesn't
> resolve to a valid, owned, ACTIVE identity is rejected — you cannot strip your
> identity after the fact.

### Add more stake later

`create-validator` only ever **creates** a validator — running it again won't
top up your stake. To increase the stake on a validator that already exists you
**delegate** to it; delegating from your own operator key is how you raise your
own self-stake.

First grab your validator's operator address (`--bech val` prints the
`steemvaloper1...` encoding of the same key):

```sh
docker exec steemvm-node /root/go/bin/steemvmd keys show blazed007 --bech val -a --keyring-backend test --home /root/.steemvm
```

Then delegate. Capturing it in a shell variable avoids copy/paste mistakes:

```sh
VALOPER=$(docker exec steemvm-node /root/go/bin/steemvmd keys show blazed007 --bech val -a --keyring-backend test --home /root/.steemvm)

docker exec -it steemvm-node /root/go/bin/steemvmd tx staking delegate \
  "$VALOPER" 5000000000000000000000asteem \
  --from blazed007 --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 \
  --gas-prices 1000000000asteem -y
```

`5000000000000000000000asteem` is 5 followed by 21 zeros — 5000 STEEM at 18
decimals. Your balance must cover the amount **plus** gas.

Verify the new total — `tokens` should have grown by the delegated amount:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query staking validator "$VALOPER"
```

> Delegating does **not** re-check your Steem identity: the validator gate only
> runs on `create-validator` / `edit-validator`, so you can top up freely.

## 10. Validator duties: the oracle client

Once you are a **bonded validator**, you have three duties, all run by one
oracle client container:

1. **Bridge attestations** — attest transfers sent to the gateway account on
   Steem (deposits, and other people's `svm-register` transfers like the one you
   sent in step 5), and the gateway's payouts for bridge-outs. When validators
   holding at least 2/3 of bonded voting power have submitted **identical**
   facts, the chain acts on them.
2. **Price feed** — commit-reveal votes on STEEM/USD, SBD/USD, STEEM/SBD and
   Steem's own feed price, once per vote period (600 blocks, about an hour).
3. **svm.bank signer** — approve and execute `svm.bank` multisig transactions
   on Steem: paying bridge-outs, and keeping `svm.bank`'s signer weights equal
   to each validator's share of bonded stake. It uses your Steem **active** key
   only.

Missing price votes or bridge attestations counts against you in the oracle
module's slashing window, so keep the client running.

**Memo formats users send to the gateway on Steem:**

| Memo | Meaning |
|---|---|
| `svm-deposit <address>` (or just `<address>`) | Bridge deposit — mints `asteem` (STEEM) or `asbd` (SBD) to the address, minus the 0.25% fee |
| `svm-register <address>` (≥ 0.001 STEEM) | Name registration — links the sender's Steem account to the address (the address must then confirm) |

`<address>` is either a `steem1...` or a `0x...` address. SBD transfers are
always deposits. A transfer whose memo has no valid address is recorded as
UNCLAIMABLE rather than minted to a guess.

### The bridge oracle (recommended)

Attesting is handled by a **separate oracle container**, not the node
binary — so your validator's signing key lives only in the oracle's environment,
never in the chain config. Three interchangeable implementations are wired into
`docker-compose.yml` (Go, Python, JS — pick whichever you're comfortable
operating; see [`oracle/README.md`](../oracle/README.md)). None starts by
default — you bring up exactly one with its Compose profile.

Your validator key already lives in the node's keyring (you created it in
step 4). The oracle just needs that key exported into its own environment.

1. **Export the private key** from the keyring — use the same account you
   validate with (only a bonded validator's attestations count and are
   fee-exempt):

   ```sh
   docker exec steemvm-node /root/go/bin/steemvmd keys unsafe-export-eth-key blazed007 \
     --keyring-backend test --home /root/.steemvm
   ```

   This prints the raw `eth_secp256k1` private key as 64 hex characters (the same
   key MetaMask uses). **Treat it like a password** — anyone who has it controls
   your validator's signing and funds.

2. **Create `oracle/.env`** from the template and paste your key in (the file
   is `.gitignore`d — never commit it):

   ```sh
   cp oracle/.env.example oracle/.env
   ```

   Then edit `oracle/.env`:

   ```sh
   ORACLE_PRIVATE_KEY=<paste the hex from step 1>   # a leading 0x is fine too
   ORACLE_STEEM_RPC=https://api.steemit.com          # already the default
   # More Steem nodes: reads are spread over all of them and a failing or
   # rate-limiting node is skipped, so one IP never hits a public node too hard.
   ORACLE_STEEM_RPCS=https://api.steemit.com,https://api.steemitdev.com,https://api.steem.fans,https://api.steememory.com,https://api.moecki.online,https://api.campingclub.me,https://api.pennsif.net,https://steemapi.boylikegirl.club,https://api.justyy.com,https://api2.justyy.com,https://api3.justyy.com,https://steem.senior.workers.dev,https://api.symbionts.io,https://api.steemyy.com,https://steemd.steemworld.org

   # Price feed: CoinMarketCap (needs a key) or CoinGecko (key optional)
   ORACLE_PRICE_SOURCE=coingecko

   # svm.bank signer
   ORACLE_MULTISIG_ENABLED=true
   ORACLE_STEEM_ACTIVE_WIF=<your Steem ACTIVE private key>
   ```

   > Prefer not to export a raw key? Set `ORACLE_MNEMONIC="word1 … word24"` (the
   > mnemonic from step 4) instead of `ORACLE_PRIVATE_KEY`.

   **Only your Steem active key belongs here.** Never put your owner key,
   posting key or master password in `oracle/.env`: the client refuses to start
   if it finds one, and also if the active key doesn't belong to your validator's
   Steem account (its moniker) or is also an owner key. `new-validator.sh` and
   `reset.sh` write all of this for you.

3. **Start (or restart) the stack**, bringing up ONE oracle client alongside
   the node (never more than one at a time against the same key):

   ```sh
   docker compose --profile go up -d       # or: --profile python / --profile js
   ```

The oracle reaches your node at `http://steemvm:26657` over the compose network,
polls Steem's **last irreversible block** every 15 seconds by default
(`ORACLE_POLL_INTERVAL`), scans transfers to and
from the gateway account, and broadcasts the matching deposit, payout and
name-registration attestations automatically (fee-exempt for bonded
validators). Its scan cursor and signer state persist in the `oracle-data`
volume; it broadcasts nothing while your validator is jailed or not bonded,
and catches up automatically after downtime. It also checks that its Steem RPC
agrees with the chain's Steem anchor block before attesting anything.

The price feed is on by default and pays 1 gwei gas
(`ORACLE_GAS_PRICES=1000000000asteem`), so the validator account needs a small
liquid `asteem` balance. `ORACLE_PRICE_SOURCE` picks CoinMarketCap (`cmc`, the
client default, needs `ORACLE_CMC_API_KEY`) or CoinGecko (`coingecko`,
`ORACLE_COINGECKO_API_KEY` optional; the one-click installer uses this) — see
[`oracle/PROTOCOL.md`](../oracle/PROTOCOL.md).

The svm.bank signer publishes its votes in your Steem account's
`posting_json_metadata` and needs a little Steem RC to do so. Its rules are in
[`oracle/PROTOCOL.md`](../oracle/PROTOCOL.md) §11, and the background in
[`oracle/multisigguide.md`](../oracle/multisigguide.md). To watch it without
signing anything, set `ORACLE_MULTISIG_DRY_RUN=true` first.

Follow it:

```sh
docker compose logs -f oracle-go     # or oracle-python / oracle-js
```

**The bridge to BNB Chain** is part of the Go oracle from `v0.0.9a` on. It isn't on mainnet yet. Once it is,
updating the oracle is all a validator does to join: [`BRIDGE_VALIDATOR_GUIDE.md`](BRIDGE_VALIDATOR_GUIDE.md).

### Manual attestation (fallback)

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd tx steembridge attest-deposit \
  <txid> <op-index> <steem-block> <steem-timestamp> <steem-sender> <gateway-account> <amount-millisteem> <memo> <asset> \
  --from blazed007 --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 \
  --gas-prices 1000000000asteem -y
```

Example — Steem tx `bce1dd3184e39bcd9bdd7886b22681268a708e03` where `alice`
sent `1000.000 STEEM` to the gateway with an EVM address as the memo:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd tx steembridge attest-deposit \
  bce1dd3184e39bcd9bdd7886b22681268a708e03 0 95000000 2026-07-10T08:00:00 alice svm.bank 1000000 0x9b379Dfd7d22eA756eA79a19B3336192d64DcD1a BRIDGE_ASSET_STEEM \
  --from blazed007 --keyring-backend test --home /root/.steemvm \
  --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 \
  --gas-prices 1000000000asteem -y
```

Field-by-field:

| Field | Meaning |
|---|---|
| `txid` | The Steem transaction ID containing the transfer |
| `op-index` | Index of the transfer operation inside that transaction (usually `0`) |
| `steem-block` | Steem block number the transaction was included in |
| `steem-timestamp` | The Steem block timestamp, exactly as Steem reports it |
| `steem-sender` | Steem account that sent the transfer |
| `gateway-account` | The gateway account the transfer was sent to — must match the hardcoded chain constant (`svm.bank`) or the tx is rejected |
| `amount-millisteem` | Amount in millisteem: STEEM × 1000, so `1000.000 STEEM` = `1000000` |
| `memo` | The transfer's memo, verbatim — a `steem...` bech32 address or a `0x...` EVM address; this decides who receives the minted `asteem` |
| `asset` | Which Steem asset was transferred: `BRIDGE_ASSET_STEEM` or `BRIDGE_ASSET_SBD` |

(For a name registration, the same fields minus `asset` go to
`tx steembridge submit-name-registration` instead.)

For the full command reference — every bridge and price-feed duty, plus query
commands for verification — see
[`Instructions/ORACLE_COMMANDS.md`](ORACLE_COMMANDS.md).

Rules that matter:

- **Every field must exactly match what is on Steem** (and what the other
  validators submit). A submission that disagrees with the already-pending
  deposit is ignored (with an on-chain mismatch event) and does not count
  toward the threshold.
- **Each validator can confirm a given `(txid, op-index)` only once.**
- **Nothing before the chain's Steem anchor counts.** A `steem-block` below the
  bridge param `relayer_start_block` (the Steem block mainnet's genesis started
  from) is rejected.
- **Copy the memo verbatim — do not "fix" or convert it.** The chain itself
  derives the destination from the raw memo in consensus. An unparseable memo
  makes the deposit UNCLAIMABLE rather than minting to a guess.
- **Honest confirmations are free**: valid submissions from bonded validators
  are fee-exempt (up to 100 per validator per block), so the tx succeeds even
  with a zero fee. Submissions that would be rejected pay normal fees.
- A pending deposit that doesn't reach the threshold within
  `deposit_timeout_blocks` (~3.5 days) expires and can be submitted fresh.

Track deposit status:

```sh
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge pending-deposits
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge deposit-by-txid <txid> <op-index>
docker exec -it steemvm-node /root/go/bin/steemvmd query steembridge bridge-statistics
```

## 11. Name service & bridge-out from MetaMask (precompile)

The chain exposes the steembridge module to EVM wallets and smart contracts
through a precompiled contract at:

```
0x0000000000000000000000000000000000000900
```

The full interface is [`precompiles/steembridge/ISteemBridge.sol`](../precompiles/steembridge/ISteemBridge.sol):

- `confirmName(uint64 registrationId)` — the step-6 confirmation, from
  MetaMask. Must be sent **from the address the memo pointed at**; any other
  sender reverts. (The Cosmos CLI equivalent,
  `steemvmd tx steembridge confirm-name`, is gas-free; this path pays normal
  gas.)
- `bridgeOut(string destinationSteemAccount, uint256 amountAsteem, string memo)` —
  burn asteem from your account and queue a withdrawal to Steem. The amount
  must be a positive multiple of 10^15 (whole millisteem). STEEM only; SBD is
  bridged out with the CLI (below).
- `resolveName(string steemAccount)` / `namesOf(address)` /
  `awaitingRegistrationIds(address)` — read-only lookups; `resolveName`
  returns `address(0)` for unlinked names instead of reverting, so contracts
  can resolve Steem account names on-chain.

Example with ethers.js against the chain's JSON-RPC (port 8545):

```js
const abi = ["function confirmName(uint64 registrationId) returns (bool)",
             "function awaitingRegistrationIds(address destination) view returns (uint64[])",
             "function resolveName(string steemAccount) view returns (address addr, uint64 registrationId, uint64 linkedAt)"];
const bridge = new ethers.Contract("0x0000000000000000000000000000000000000900", abi, signer);
const ids = await bridge.awaitingRegistrationIds(await signer.getAddress());
await bridge.confirmName(ids[0]);           // MetaMask pops up, signs, done
console.log(await bridge.resolveName("blazed007"));
```

### How a bridge-out is paid

1. `bridgeOut` (or `steemvmd tx steembridge bridge-out <steem-account>
   <amount> <memo> <BRIDGE_ASSET_STEEM|BRIDGE_ASSET_SBD>`) burns the coins and
   creates a `REQUESTED` withdrawal. The 0.25% fee goes to stakers; the rest is
   what arrives on Steem.
2. The validators' oracle clients propose, approve and broadcast the payout
   from `svm.bank` as one Steem transaction: a transfer to your account carrying
   **your memo unchanged** (so an exchange deposit tag arrives intact), plus a
   `custom_json` naming the withdrawal. This takes approvals from validators
   holding 75% of `svm.bank`'s signer weight, usually within minutes.
3. The validators attest the payout and the withdrawal becomes `PROCESSED`.

If no payout is attested within `withdrawal_timeout_blocks` (about 3.5 days),
the chain refunds the net amount to the sender automatically. The rules a
bridge-out must meet:

- the memo is at most 256 bytes with no control characters;
- the destination can't be `svm.bank` itself (`null` is allowed, as a
  provable burn);
- the chain never lets more of an asset be bridged out than was bridged in
  (`query steembridge bridge-statistics`).

Check a withdrawal with `steemvmd query steembridge get-withdrawal <id>`.

## 12. Public HTTPS endpoints (nginx reverse proxy + Let's Encrypt)

The network's own public endpoints, which you can use instead of running one:

| Service | URL |
|---|---|
| Project site (supply, `svm.bank` reserves, solvency) | <https://svmapp.com> |
| EVM JSON-RPC (MetaMask: chain ID `81630`, currency `STEEM`) | `https://evm.steemvmscan.com` |
| EVM JSON-RPC WebSocket (`eth_subscribe`) | `wss://evm-ws.steemvmscan.com` |
| CometBFT RPC | `https://rpc.steemvmscan.com` |
| Cosmos REST | `https://api.steemvmscan.com` |
| Explorer, Cosmos txs | <https://steemvmscan.com> |
| Explorer, EVM txs | <https://evmscan.steemvmscan.com> |

The rest of this section is for running your own. By default the node publishes its RPC ports on the host
(`docker-compose.yml`): EVM JSON-RPC on `8545`/`8546`, CometBFT RPC on `26657`,
the Cosmos REST API on `1317`. To serve these to the public over HTTPS — so
MetaMask, dApps, and explorers get a proper `https://`/`wss://` URL — put
[`nginx.conf`](nginx.conf) in front as a TLS-terminating reverse proxy and issue
certificates with [certbot](https://certbot.eff.org/).

> This is for a **public RPC provider** node. A pure validator should keep these
> ports firewalled and not expose them at all — the only port a validator must
> open to the world is the p2p port `26656` (which is a raw protocol and is
> **not** proxied by nginx).

### What maps where

| Public host | Backend | Purpose |
|---|---|---|
| `evm.<domain>` | `127.0.0.1:8545` | EVM JSON-RPC (HTTP) — MetaMask "New RPC URL" |
| `evm-ws.<domain>` | `127.0.0.1:8546` | EVM JSON-RPC (WebSocket) — `wss://` subscriptions |
| `rpc.<domain>` | `127.0.0.1:26657` | CometBFT RPC (incl. `/websocket`) |
| `api.<domain>` | `127.0.0.1:1317` | Cosmos REST API (LCD) |
| `grpc.<domain>` | `127.0.0.1:9090` | gRPC (optional; disabled in the config by default) |

### Prerequisites

- A host with a public IP and ports **80** and **443** open in the firewall.
- **DNS A/AAAA records** for each subdomain you want (`evm`, `evm-ws`, `rpc`,
  `api`) pointing at the host. certbot's HTTP-01 challenge needs these live
  first.
- nginx and certbot installed (Debian/Ubuntu):

  ```sh
  sudo apt update
  sudo apt install -y nginx certbot python3-certbot-nginx
  ```

### Steps

1. **Install the proxy config.** Copy `Instructions/nginx.conf` into nginx and
   replace the `example.com` domains with yours:

   ```sh
   sudo cp Instructions/nginx.conf /etc/nginx/conf.d/steemvm.conf
   sudo sed -i 's/example\.com/mychain.io/g' /etc/nginx/conf.d/steemvm.conf
   sudo nginx -t && sudo systemctl reload nginx
   ```

2. **Issue certificates.** The `--nginx` plugin obtains the certs over HTTP-01
   and edits each server block in place to add the `listen 443 ssl` block plus an
   HTTP→HTTPS redirect — you don't hand-write any TLS directives:

   ```sh
   sudo certbot --nginx \
     -d evm.mychain.io \
     -d evm-ws.mychain.io \
     -d rpc.mychain.io \
     -d api.mychain.io \
     --redirect --agree-tos -m you@mychain.io --no-eff-email
   ```

   Re-run `sudo nginx -t && sudo systemctl reload nginx` if you make further
   edits afterward.

3. **Confirm auto-renewal.** The certbot package installs a systemd timer that
   renews certs before they expire (90-day lifetime). Dry-run it:

   ```sh
   sudo certbot renew --dry-run
   systemctl list-timers | grep certbot
   ```

### Harden the exposure

- **The backends are already bound to localhost.** `docker-compose.yml` publishes
  `8545`, `8546`, `26657`, `1317` and `9090` on `127.0.0.1` only; `26656` (p2p) is
  the sole port on all interfaces, because p2p needs it. nginx on `443` is then
  the only internet-facing service. Nothing to change here — and do not widen
  those binds to expose an endpoint publicly, put nginx in front instead.

  > **If you are a seed/RPC node for other validators**, note that binding
  > `26657` to localhost makes your node invisible to the peer-discovery and
  > state-sync helpers (`update_peers.sh`, `update.sh`, `new-validator.sh`),
  > which read `http://<ip>:26657/status` across hosts. Either keep `26657`
  > public on the designated seed nodes, or serve it over TLS via `rpc.<domain>`
  > below and point those scripts' `SEED_RPC` at the `https://` URL.
- **Serve public RPC from a separate full node that holds no account keys**, not
  from your validator.
- **Consider dropping the `debug` JSON-RPC namespace for a public endpoint.**
  The container's `docker-entrypoint.sh` starts the node with
  `--json-rpc.api "eth,net,web3,txpool,debug"`; `debug_*` methods (e.g.
  `debug_traceTransaction`) are expensive and a DoS vector when open to the
  world. Explorers need them, so either keep them and rely on nginx rate
  limiting, or block `debug_*` at the proxy for everyone but your explorer.
- **Rate limiting** is already applied per client IP in `nginx.conf`
  (`limit_req_zone ... rate=25r/s`); adjust to your capacity.
- CometBFT RPC (`26657`) has `cors_allowed_origins = ["*"]` and the REST API
  (`1317`) has `enabled-unsafe-cors = true` in the shipped configs. That is fine
  for a permissionless public endpoint but review it if you intend to restrict
  access.

### Use it

- **MetaMask** → *Add network manually*: RPC URL `https://evm.mychain.io`, Chain
  ID `81630`, currency `STEEM`. WebSocket subscriptions use
  `wss://evm-ws.mychain.io`.
- **CometBFT RPC**: `https://rpc.mychain.io/status`,
  `https://rpc.mychain.io/net_info`, etc.
- **REST / LCD**: `https://api.mychain.io/cosmos/bank/v1beta1/...`.

## 13. Updating to a new release

From the repository root:

```sh
./update.sh                       # pull the current branch, stage what the chain has scheduled
./update.sh release/vX.Y.Z        # switch to a release branch first
./update.sh --stage vX.Y.Z        # stage a version before its proposal has passed
```

**Coming from v0.0.8:** switch branches with git first, then run the new
script. v0.0.8's own `update.sh` is an older design: given the new branch, it
finds no `stage-v0.0.9` service and falls back to resetting and re-syncing the
node.

```sh
git fetch origin
git checkout release/v0.0.9
./update.sh --stage v0.0.9
```

Upgrades are cosmovisor upgrades: the node keeps running, keeps its data, and
switches binaries by itself at the height the governance proposal set. You
don't reset, re-sync or restart anything. `update.sh` never wipes data unless you
pass `--resync`.

What a plain `./update.sh` does:

1. Pulls this checkout (scripts, `docker-compose.yml`, docs).
2. Asks your node whether an upgrade is scheduled. If one is (say `v0.0.9` at
   height H), it pulls `steemblazer/steemvmd:v0.0.9`, checks that the binary
   reports that version, copies it into `cosmovisor/upgrades/v0.0.9/bin`
   (through a throwaway container, so the running node isn't touched) and
   checks that it runs in your node's image. It prints how many blocks remain.
   Run it any time between the proposal passing and the height. Running it
   again is harmless.
3. If your node already **halted** at an upgrade height without the binary, it
   stages the binary, points cosmovisor at it and restarts the node once. The
   node then carries on from where it stopped. Unjail afterwards if it was
   jailed.
4. Moves your oracle (the go, python or js container) to this release's
   image straight away. The oracle isn't part of consensus, so it doesn't wait
   for the upgrade height, and each release's oracle works with the chain both
   before and after the upgrade. It then checks that the oracle stays up for 20
   seconds. If it doesn't, the script shows the oracle's last log lines (for a
   bad `oracle/.env`, try `./fix-oracle.sh` for the Steem RPC). It won't start
   an oracle you stopped yourself, because two oracles must never run at once.
   If the release's image can't be pulled, it builds the oracle from this
   checkout.
5. Refreshes the node image only when that image is a rebuild of the version
   your node already runs.

`--stage vX.Y.Z` stages a version before its proposal passes, for example as
soon as a release is announced. cosmovisor only uses it if a plan with exactly
that name reaches its height.

Don't switch the node container to a newer image yourself before the upgrade
height. From v0.0.9 the image's entrypoint refuses to run a newer binary early
and only stages it, but older images would run it and halt ("BINARY UPDATED
BEFORE TRIGGER"). After the height it doesn't matter, because cosmovisor keeps
running the upgraded binary.

**`--resync` is only for a broken node:** corrupt data, an AppHash mismatch,
or too far behind to catch up from peers. A node that was simply stopped,
even for days, catches up by itself once started. `--resync` asks you to type
`RESYNC`. It then wipes chain data (keys and config are kept), points
cosmovisor at the binary the chain runs today, state-syncs from
`https://rpc.steemvmscan.com`, and unjails if needed. `--reset` is the old name
for the same thing.

If the release moves the network to a new chain, `update.sh` hands over to
`./reset.sh`.

Keep `docker-compose.yml`'s image tags as shipped. Pinning `STEEMVM_IMAGE` or
an oracle image in the repo-root `.env` overrides every later release, so the
scripts comment such pins out.

**Without Docker** (`./update.sh --bare-metal`, detected automatically when
cosmovisor or steemvmd runs on the host): the same steps, except that it
builds the scheduled version from source (the tag `vX.Y.Z`, or the
`release/vX.Y.Z` branch) into a scratch directory and copies it into
`$DAEMON_HOME/cosmovisor/upgrades/vX.Y.Z/bin`. The binary you're running is
never overwritten. Without cosmovisor it builds the binary and tells you what to
swap at the height.

## Running without Docker

Everything in steps 4–11 above (creating a key, linking your Steem name,
`validator.json`, staking, attesting) is the same Cosmos CLI regardless of how
`steemvmd` is running — only "how you run the node" differs. This section
covers that part.

### Build

See the root [`readme.md`](../readme.md#building-from-source) for the exact
prerequisites (Go 1.26.6+, a C compiler with `CGO_ENABLED=1` — cosmos/evm's
secp256k1 bindings are cgo-based, so the binary can't be cross-compiled).
From the repository root:

```sh
git checkout release/v0.0.9
make install
steemvmd version     # prints 0.0.9
```

This installs `steemvmd` to `$GOBIN` (or `$GOPATH/bin` if `GOBIN` is unset) —
the same target every subsequent `make install` overwrites, regardless of
which branch or checkout you build from.

### Run under cosmovisor (recommended)

Running directly with `steemvmd start` works, but every future coordinated
upgrade then needs you to manually stop the process, swap the binary, and
restart at the exact right block height. Running under
[cosmovisor](https://docs.cosmos.network/main/build/tooling/cosmovisor)
instead makes that automatic: stage the new binary ahead of time and
cosmovisor halts the old process and swaps to the new one by itself, at the
coordinated height, restarting on its own — no manual timing required.

1. Install cosmovisor once (this repo's Docker image uses the same version):

   ```sh
   go install cosmossdk.io/tools/cosmovisor/cmd/cosmovisor@v1.7.3
   ```

   Older notes here pinned `GOTOOLCHAIN=go1.25.10` for this; v1.7.3 no longer
   needs it. The Docker image goes one step further and rebuilds cosmovisor
   against current `golang.org/x/*` and gRPC — see [`SECURITY.md`](../SECURITY.md)
   — which a plain `go install` cannot do. That only affects vulnerability
   scanning, not behaviour, so the plain install above is fine for running a node.
2. Set the env vars cosmovisor needs — put these wherever you currently
   launch `steemvmd` (shell profile, systemd unit's `Environment=` lines):

   ```sh
   export DAEMON_HOME=<your --home, e.g. $HOME/.steemvm>
   export DAEMON_NAME=steemvmd
   export DAEMON_RESTART_AFTER_UPGRADE=true
   export DAEMON_ALLOW_DOWNLOAD_BINARIES=false
   export UNSAFE_SKIP_BACKUP=true
   ```
3. Point cosmovisor's `genesis/bin` at whatever binary you're currently
   running:

   ```sh
   cosmovisor init "$(which steemvmd)"
   ```
4. Switch your supervisor (systemd `ExecStart=`, a screen/tmux command, etc.)
   from `steemvmd start ...` to `cosmovisor run start ...` (same flags) and
   restart once. This is a behavioral no-op — `cosmovisor/current` still
   points at `genesis`, so it launches the exact same binary, just supervised
   by cosmovisor now.
5. **When a future upgrade is coordinated**, run `./update.sh --bare-metal`
   from the repository root. It reads the scheduled plan from your node,
   builds that version and stages it as below. By hand: build the new binary
   (`git pull && make install`), confirm `steemvmd version` prints the new
   version, then stage it into cosmovisor's upgrade slot **without running
   it**:

   ```sh
   mkdir -p "$DAEMON_HOME/cosmovisor/upgrades/<upgrade-name>/bin"
   cp "$(go env GOBIN)/steemvmd" "$DAEMON_HOME/cosmovisor/upgrades/<upgrade-name>/bin/steemvmd"
   ```

   `<upgrade-name>` must exactly match the on-chain upgrade plan's name (announced
   ahead of the coordinated height). At that height, cosmovisor halts the old
   process, swaps `current` to the staged binary, and restarts automatically.

A minimal systemd unit, once cosmovisor is initialized as above:

```ini
[Unit]
Description=SteemVM node (cosmovisor)
After=network-online.target

[Service]
User=steemvm
Environment=DAEMON_HOME=/home/steemvm/.steemvm
Environment=DAEMON_NAME=steemvmd
Environment=DAEMON_RESTART_AFTER_UPGRADE=true
Environment=DAEMON_ALLOW_DOWNLOAD_BINARIES=false
Environment=UNSAFE_SKIP_BACKUP=true
ExecStart=/home/steemvm/go/bin/cosmovisor run start --home /home/steemvm/.steemvm
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

### Fully manual (no cosmovisor)

If you'd rather not run cosmovisor: build ahead of time
(`git pull && make install`), confirm `steemvmd version` shows the new
version, then watch your node's height approach the coordinated upgrade
height. `x/upgrade` halts the old binary gracefully at that height (not a
crash) — stop the process, replace the binary, restart with the same
`--home` you already use. There's no automation here, so time it as close to
the halt as you can manage.

## Troubleshooting

**Oracle: Steem RPC errors, bridge transfers not attested**

- **`invalid character '<' looking for beginning of value`, `history: Internal Error`,
  `Bad Cast`, or `oracle exited … ORACLE_START_BLOCK`**: a Steem node is rate-limiting or
  blocking your server, or doesn't serve account history. Run, from the checkout:

  ```sh
  git pull && ./fix-oracle.sh        # --dry-run to only show what it would change
  ```

  It finds your oracle client (go, python or js), tests every public Steem node
  from your server, writes the working ones to `ORACLE_STEEM_RPCS` (backing up
  `oracle/.env` first), pulls the fixed image and restarts only the oracle. The
  oracle spreads its reads round-robin over every node, skips and benches one
  that fails, and resumes from its saved cursor, so missed deposits and payouts
  get attested.
- **Validator jailed with `oracle_slash` / `bridge_duty_floor` or `price_duty_floor`**:
  the oracle missed every bridge event (or every price period) in an x/oracle
  slash window (14,400 blocks, ~1 day, from the v0.0.9 upgrade;
  100,800 blocks, ~7 days, before it). Fix the oracle and unjail in one go, and let
  cron keep it that way:

  ```sh
  git pull
  ./unjail.sh --check          # why it is jailed, and when an unjail can succeed
  ./unjail.sh                  # fix + unjail now if possible
  ./unjail.sh --install-cron   # every 10 min: unjail as soon as possible, keep the oracle caught up
  ```

  It reads the jail type from the chain and only sends an unjail that can
  succeed, so no fee is wasted:

  | Jail type | What it does |
  |---|---|
  | x/oracle (`bridge_duty_floor`, `price_duty_floor`, `below_min_valid`) | No lock time: unjails now, after the checks below |
  | Downtime (missed blocks) | Waits until `jailed_until` (10 min after the jail); the cron unjails then |
  | Self-delegation below `min_self_delegation` | Stops: delegate more first |
  | Tombstoned (double-sign) | Stops: permanent, no unjail is possible. Create a new validator with a new consensus key |

  Before unjailing it checks four things:

  - **Node:** synced and committing blocks. A node that has just restarted
    answers "validator still jailed" until its next block. If yours still does,
    the script sends the unjail through `https://rpc.steemvmscan.com`.
  - **Oracle:** healthy, configured and signing for this validator. The script
    runs `fix-oracle.sh` and requires the validator key and the price API key in
    `oracle/.env`.
  - **Oracle scan cursor:** near the Steem head. A jailed validator's oracle
    stops scanning, so after an unjail it would resume hours or days behind,
    attest no new bridge event in time, and be jailed again at the next window.
    The script moves the cursor up to the head and restarts the oracle. It never
    moves past a bridge event that is still waiting for attestations.
  - **Slash window and fee:** the x/oracle slash window must not be about to
    close, and the fee must be spendable. The unjail costs about 0.0002 STEEM.

  While the validator is bonded, the cron also catches up an oracle that falls
  more than an hour behind Steem, before that turns into a jail. Its log is
  `unjail.log`; remove the cron with `./unjail.sh --remove-cron`. The cron can
  sign only with the `test` keyring that `new-validator.sh` sets up.

**Identity / validator creation**

- **`create-validator` rejected: "has no active name-service registration"** —
  your moniker isn't a live linked name. Either you skipped steps 5–6, or the
  registration is still `AWAITING_CONFIRMATION` (run `confirm-name`), or the
  moniker is misspelled. `query steembridge resolve-name <moniker>` must return
  your address.
- **`create-validator` rejected: "registered to a different account"** — the
  name is linked, but to a different address than the key you are creating the
  validator with. The `svm-register` memo must contain *this* key's address.
  Re-register with the correct address (a newer confirmed link supersedes the
  old one).
- **`create-validator` rejected: mentions Description.details / public key**
  (only before the v0.0.9 upgrade) — `details` is missing, malformed, or a key
  isn't a valid `STM…` value. It must read `owner=STM…;active=STM…;posting=STM…`
  with no `steem=` entry.
- **Registration never appears** — validators only attest Steem's *irreversible*
  blocks, so allow a minute or two. Confirm you sent to `svm.bank`, sent at
  least `0.001 STEEM`, and used the `svm-register ` prefix followed by a space
  and the address.
- **`confirm-name` fails** — it must be signed by the address in the memo, and
  the registration must be in `AWAITING_CONFIRMATION`. Check with
  `query steembridge awaiting-name-registrations-by-destination <your-address>`.

**Node / staking**

- **New node halts during sync with `wrong Block.Header.AppHash` / an app-hash
  mismatch**: your `genesis.json` doesn't match the running network's (or your
  node home has stale state from a different genesis). Make sure
  `Instructions/genesis.json` is the network's genesis (sha256 it against a
  live node's `/genesis`), then run `./reset.sh`: it wipes only the chain data
  in `~/.steemvm/data`, keeps every key, and state-syncs.
- **Node won't start after a genesis change**: chain data in `~/.steemvm` no
  longer matches the new genesis. `./reset.sh` detects the new chain-id and
  moves the node over with the same keys. Never delete `~/.steemvm` wholesale:
  it holds your `priv_validator_key.json` and keyring.
- **`create-validator` fails with insufficient funds**: your balance must
  cover `amount` + gas. Bridge in more (step 7).
- **Validator jailed**: your node fell out of sync or was offline too long, or
  your oracle client missed too many price votes or attestations. Run
  `./unjail.sh --check` to see which and when it can be unjailed, then
  `./unjail.sh` (see the x/oracle entry above). The manual command is:
  `docker exec -it steemvm-node /root/go/bin/steemvmd tx slashing unjail --from blazed007 --keyring-backend test --home /root/.steemvm --chain-id SteemVM-Manaslu-81630 --gas auto --gas-adjustment 1.5 --gas-prices 1000000000asteem -y`

**Faster resync via state-sync**

`./reset.sh` does all of this for you; the steps below are the manual
equivalent. Mainnet can't be replayed from genesis with one binary since its v0.0.9 upgrade, so
this is the only way back after a wipe. Once the chain is past its
`snapshot-interval` (`Instructions/app.toml.example` ships
`snapshot-interval = 1000`, and live peers need to actually be running with
that set to have snapshots to serve), you can state-sync: fetch a
recent trusted height/hash from a live peer and the node bootstraps from a
snapshot instead of replaying every block. `new-validator.sh` already does
this automatically for a brand-new validator (`fetch_statesync_trust` /
`enable_statesync` in the script); this is the equivalent for an **existing**
node after a manual wipe.

1. Stop the node and wipe its chain data (keys are kept), but do **not** start
   the node yet:

   ```sh
   docker compose stop steemvm
   docker compose run --rm --no-deps --entrypoint /root/go/bin/steemvmd steemvm \
     comet unsafe-reset-all --home /root/.steemvm --keep-addr-book
   ```
2. Fetch a trust anchor from a live, synced peer's RPC — a height comfortably
   behind the tip (so a snapshot at/before it reliably exists) and that
   height's block hash:

   ```sh
   SEED_RPC=https://rpc.steemvmscan.com    # or http://<a-live-peer>:26657
   LATEST=$(curl -fsS "$SEED_RPC/status" | jq -r '.result.sync_info.latest_block_height')
   TRUST_HEIGHT=$((LATEST - 1000))
   TRUST_HASH=$(curl -fsS "$SEED_RPC/commit?height=$TRUST_HEIGHT" | jq -r '.result.signed_header.commit.block_id.hash')
   echo "trust_height=$TRUST_HEIGHT trust_hash=$TRUST_HASH"
   ```
3. Edit `Instructions/config.toml`'s `[statesync]` section:

   ```toml
   [statesync]
   enable = true
   rpc_servers = "https://rpc.steemvmscan.com:443,http://<another-live-peer>:26657"
   trust_height = <TRUST_HEIGHT from above>
   trust_hash = "<TRUST_HASH from above>"
   ```

   `rpc_servers` needs **2 or more** witnesses — the light client cross-checks
   them against each other. Two independent peers are stronger than reusing
   the same one twice.
4. `docker compose up -d` and follow the logs — you should see state-sync
   discover and apply snapshot chunks instead of a block-by-block replay, then
   fall through to normal following once caught up. Once synced, `enable` can
   be left `true` or set back to `false`; it only affects the initial
   bootstrap of an empty node home.

If no reachable peer has a snapshot, state-sync's "discovering snapshots" phase
hangs with nothing to discover. Right after a chain upgrade, wait for the first
snapshot taken after the upgrade height (one every 1,000 blocks): the new binary
refuses to run from an older one. Only a chain younger than one
`snapshot-interval`, such as a new testnet, can be replayed from genesis instead.

# Validator Guide: the Bridge to BNB Chain

This guide is for SteemVM validators. It covers joining the bridge, which takes one command, and what to do when something goes wrong.

> **The contracts are on mainnet since 27 December 2026** ([addresses](https://github.com/blazeapps007/evm-bridge/blob/main/DEPLOYMENTS.md)). The bridge is closed until enough validators have updated.
> If you installed `v0.0.9a` before that date, run the command in [step 1](#1-update-your-oracle) again: the earlier image doesn't know the addresses.
> No independent auditor has checked the contracts.

**In short**

| Step | What you do | You need |
|---|---|---|
| 1 | Update the oracle to `v0.0.9a` | At least 1.2 STEEM at your operator address |
| 2 | Nothing: your oracle checks the contracts and votes to open the bridge | |
| If you like | Become a messenger, who carries transfers to BNB for a fee | At least 0.005 BNB |

- **Only the oracle changes.** This isn't a chain upgrade: you don't reset or re-sync your node.
- **Only the Go oracle has the bridge.** If you run Python or JS, [switch to Go](#if-you-run-the-python-or-js-oracle).
- **Every validator should join.** Transfers need 75% of the stake online. With only the largest seven, one large validator offline would stop them.

## 1. Update your oracle

From the repository root:

```sh
./update.sh release/v0.0.9a
```

This switches your checkout to the release and moves your oracle to the new image. Your `oracle/.env` stays as it is, and there is nothing to add to it.
Check the result:

```sh
docker compose logs --tail 100 oracle-go | grep -i bridge
```

The log should show `bridge started` and, within a minute, `bridge key registered`. If it shows nothing about the bridge, your image is from before the
deployment: run the command again.

### If you run the Python or JS oracle

The Go oracle reads the same `oracle/.env` and continues from the same saved state. Never run two oracles at once, so stop yours first:

```sh
docker compose --profile python stop oracle-python        # or: --profile js stop oracle-js
docker compose --profile go up -d --no-deps oracle-go
docker compose logs -f oracle-go
```

## 2. What your oracle does by itself

1. **It makes a bridge key.** The bridge signs with its own key, never with your validator key. The key is kept in the oracle's data volume.
2. **It sends that key 1 STEEM** from your operator address, once, to pay for its reports. They cost well under 0.001 STEEM each. If your address holds less than
   1.2 STEEM, the log asks you to send some.
3. **It checks the contracts:** that each one was created by the published transaction, that its code is part of this release, and that no one but the validators can change it.
4. **It votes to open the bridge**, but only if every check passes. If one fails, the log says `NOT VOTING TO OPEN IT` and why. It tries again later.

**The bridge opens by itself** as soon as validators with 90% of the stake have voted. From 48 hours after the deployment, 75% is enough. The log then says
`THE BRIDGE IS OPEN`. If you join later, your oracle simply takes part from then on.

Your oracle does this only for the first opening. After a pause, the bridge opens again only when operators vote for it by hand.

**Look at the result:**

```sh
docker exec steemvm-oracle-go steem-oracle-go bridge status
```

Before the opening it shows how much has voted. After it, for each token, what is `locked` and what is `minted`. Those two should match. They can differ for a moment
while a transfer is on its way.

**In the first day or so you're listed under your operator address,** and `bridge status` says that your bridge key has weight 0. That's normal: your bridge key takes
over with the first validator update.

### If you want to decide yourself

Everything here is optional, in `oracle/.env`. Restart the oracle afterwards: `docker compose --profile go up -d --no-deps oracle-go`.

| Setting | What it does |
|---|---|
| `ORACLE_BRIDGE_AUTO_OPEN=false` | Your oracle takes part but doesn't vote for the opening. Check with `bridge verify-deployment`, then vote with `bridge unpause` |
| `ORACLE_BRIDGE_ENABLED=false` | Your oracle takes no part in the bridge |

**If your node runs without Docker:** set `enable = true` under `[json-rpc]` in `app.toml`, with `address = "127.0.0.1:8545"` if the oracle
runs on the same machine, and restart the node. Then add `ORACLE_NODE_EVM_RPC=http://127.0.0.1:8545` to the oracle's settings. The Docker setup does all this
by itself. Always use **your own** node here, never a public one: your oracle signs what this node says.

## 3. Optional: become a messenger

Validators see transfers **from** BNB by themselves. Transfers **to** BNB must be carried there, and messengers do that.

| You earn | You pay |
|---|---|
| Half of the 0.10% bridge fee on every transfer you deliver | The BNB gas for your deliveries |
| The messenger fee in STEEM: the estimated gas plus 10% | The BNB gas when you carry validator updates and votes. Nobody pays that back |

1. Send BNB (on BNB Chain) to your validator's **own** `0x` address, the `operator` line of `bridge address`. You need at least 0.005 BNB to be listed. With
   0.02 BNB you won't fall below that right away.
2. Add this to `oracle/.env`, then restart the oracle (`docker compose --profile go up -d --no-deps oracle-go`):

   ```sh
   ORACLE_MESSENGER_ENABLED=true
   # Optional. Most BNB per day for transfers whose fee doesn't cover the gas, and as much again
   # for validator updates and votes. Pauses have no limit.
   # ORACLE_MESSENGER_MAX_BNB_PER_DAY=0.01
   ```

The other oracles check your balance and approve you by themselves. After some minutes, `bridge status` shows you as `listed`. Messengers take turns, so
several can run at once. If your BNB runs low you're only skipped, and there is no penalty. To stop, set it to `false` and restart.

At least three validators should be messengers, so that one can fail without stopping transfers.

## Everyday use

Every command below starts with `docker exec -it steemvm-oracle-go steem-oracle-go`. A shortcut for your shell:

```sh
alias bridge='docker exec -it steemvm-oracle-go steem-oracle-go bridge'
```

| Command | What it does |
|---|---|
| `bridge status` | Shows the bridge as your validator sees it |
| `bridge actions` | Lists open votes |
| `bridge approve <number>` | Shows a vote, asks, and votes for it |
| `bridge pause` | Votes to stop both sides |
| `bridge unpause` | Votes to open them again |
| `bridge tokens` | Lists the accepted tokens and their limits |
| `bridge help` | Shows everything else, such as fees, limits, tokens and upgrades |

**What it takes**

| Decision | Weight |
|---|---|
| Pause | 67%, at once |
| Open again | 75%, 48 hours after the pause, or 90% at once |
| New code, a higher limit, the bridge fee, a new data provider | 75%, then 48 hours |
| Most other things, like a new token or a lower limit | 75%, with no wait |

- **Your oracle never votes on settings or new code by itself.** Read what `bridge approve` shows before you type `yes`. By itself it only signs
  transfers, new validator lists and messengers, votes for the first opening, and votes to pause when something is wrong.
- **For an upgrade,** update your oracle first. It refuses to vote for code that isn't part of its own release.
- **Your share of the bridge fee** goes to your operator address automatically. To use another one, set `ORACLE_BRIDGE_PAYEE=0x...`.

## What the log tells you

| Message | Meaning | What to do |
|---|---|---|
| `bridge started` | The bridge part runs | Nothing |
| `send about 1 STEEM to the bridge key` | It has no STEEM for gas, and your operator address has too little to send it some | Send about 1 STEEM to the bridge key: `bridge address` shows it |
| `NOT VOTING TO OPEN IT` | A check of the contracts failed. Your oracle tries again later | If it stays, tell the other validators, and don't vote by hand |
| `waiting for the other validators to vote` | Your vote counts. It shows how much has voted | Nothing |
| `bridge idle … isn't in the validator set yet` | You became a validator after the start | Wait: you're in after the next validator update, at most once a day plus about 6 hours |
| `THE BRIDGE ISN'T RUNNING` | A setting is wrong. Price votes and Steem duties go on | Fix what the message names, then restart |
| `skipping an RPC provider for now` | One BNB data provider failed | Nothing. The oracle asks others |
| `this oracle can't tell what happens on BNB` | No two providers agree | Check your server's internet connection. If it lasts, add providers of your own with `ORACLE_EVM_RPCS_56` |
| `address already reserved`, once | You sent a transaction from your validator's address, for example with MetaMask, just when the oracle sent a price vote | Nothing. The oracle sends the vote again after some seconds |
| `this validator's node is … behind` | Your node isn't in sync, or the clock is wrong | Fix the node or the clock |
| `BRIDGE UPGRADE` | New code is waiting on the bridge | If you don't know about it, ask at once, and vote `bridge pause` |
| `only two thirds signed the validator set` | A validator list with less than 75% waits its 28 days | Check why. A pause stops it |
| `BRIDGE ALARM` | Something is wrong. Your oracle stopped signing and votes to pause | See below |

## If there's an alarm

1. **Don't clear it yet.** Run `bridge status`: it shows what your oracle saw.
2. **Talk to the other validators.** Do their oracles say the same?
3. **If it's real and the bridge isn't paused yet,** vote `bridge pause`.
4. **Only when you all understand the cause,** run `bridge clear-alarm`, then vote `bridge unpause`. The same problem won't raise the alarm again, but a new one will.

## If your bridge key was stolen or lost

**Stolen, or you aren't sure:** act quickly.

1. Tell the other validators. If several keys may be affected, vote `bridge pause`.
2. Run `bridge new-key`. It prints the new address.
3. Send it about 1 STEEM and restart the oracle: `docker compose restart oracle-go`.

The new key counts after the next validator update. Until then the old one signs only that update and a pause. If you set `ORACLE_BRIDGE_KEY` in
`oracle/.env` yourself, put the new key there and the one before it in `ORACLE_BRIDGE_KEY_OLD`.

**If your server was broken into,** your validator key and Steem active key were on it as well. Treat all of them as stolen.

**Lost** (new server, deleted volume): just start the oracle. It makes a new key. Fund that one, and you're back after the next validator update.

The key is in the `oracle-data` volume, in the file `evm_bridge_key`. `docker compose down -v` deletes that volume, so don't use `-v`.

## Safety rules

- **Never send anyone** your `oracle/.env` or any private key. Nobody needs them to help you.
- **Never use your validator key** as `ORACLE_BRIDGE_KEY`. The oracle refuses it.
- **Take addresses only from the official sources.** Anyone can create a token called `wSTEEM`.
- **Stay online.** There is no penalty for missing bridge duties in this phase, but the bridge stops when less than 75% of the weight signs. Tell the others before
  longer maintenance.
- **Know the risk.** The bridge starts without a limit on transfers, so the validators' keys protect everything in it. No independent audit has been done yet.

## More

- [How the bridge works, in detail](../docs/evm-bridge/SPEC.md)
- [Contracts, test results and addresses on the test networks](https://github.com/blazeapps007/evm-bridge/blob/main/DEPLOYMENTS.md)
- [Every oracle setting](../oracle/.env.example)

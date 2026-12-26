# Validator Guide: the Bridge to BNB Chain

This guide is for SteemVM validators. It covers updating your oracle to `v0.0.9a`, switching the bridge on, opening it
together, and what to do when something goes wrong.

> **The bridge isn't on mainnet yet.** There is no official hub address so far. You can do [step 1](#1-update-your-oracle)
> now: the bridge stays off, and everything else works as before. Do the other steps once the address is announced.

**In short**

| When | What you do | You need |
|---|---|---|
| Now | Update the oracle to `v0.0.9a` | Nothing extra |
| When the hub address is announced | Switch the bridge on and fund your bridge key | About 1 STEEM |
| When the contracts are deployed | Check them, then vote to open the bridge | The published `deploy.json` |
| If you like | Become a messenger, who carries transfers to BNB for a fee | At least 0.005 BNB |

- **Only the oracle changes.** This isn't a chain upgrade: you don't reset or re-sync your node.
- **Only the Go oracle has the bridge.** If you run Python or JS, [switch to Go](#if-you-run-the-python-or-js-oracle) before step 2.
- **The bridge starts only when validators with 90% of the stake have joined.** After that, transfers need 75% online. So every validator should join before the start: with only the largest seven, one large validator offline would stop transfers.

## 1. Update your oracle

From the repository root:

```sh
./update.sh release/v0.0.9a
```

This switches your checkout to the release and moves your oracle to the new image. Your `oracle/.env` stays as it is.
Check the version:

```sh
docker exec steemvm-oracle-go steem-oracle-go version     # prints v0.0.9a
docker compose logs --tail 20 oracle-go
```

The log should show `oracle key loaded … version=v0.0.9a` and no repeated errors. You're done for now.

### If you run the Python or JS oracle

The Go oracle reads the same `oracle/.env` and continues from the same saved state. Never run two oracles at once, so stop yours first:

```sh
docker compose --profile python stop oracle-python        # or: --profile js stop oracle-js
docker compose --profile go up -d --no-deps oracle-go
docker compose logs -f oracle-go
```

## 2. Switch the bridge on

Wait for the official hub address, and take it only from the official announcement or this repository.

1. **Add these lines to `oracle/.env`:**

   ```sh
   ORACLE_BRIDGE_ENABLED=true
   ORACLE_BRIDGE_HUB=0x...        # the official hub address
   ```

2. **Restart the oracle:**

   ```sh
   docker compose --profile go up -d --no-deps oracle-go
   ```

3. **Get your bridge key's address.** The bridge signs with its own key, never with your validator key. The oracle makes it at
   the first start and keeps it in its data volume.

   ```sh
   docker exec steemvm-oracle-go steem-oracle-go bridge address
   ```

   ```
   operator   0x… = steem1…
   bridge key 0x… = steem1…
   ```

4. **Send about 1 STEEM to the bridge key.** It pays the gas for reports, which cost well under 0.001 STEEM each. Send it from MetaMask to
   the `0x` address, or from your node to the `steem1` address. Replace `<your key name>` and `<bridge key>`:

   ```sh
   docker exec -it steemvm-node /root/go/bin/steemvmd tx bank send <your key name> <bridge key: steem1…> \
     1000000000000000000asteem --keyring-backend test --home /root/.steemvm --chain-id SteemVM-Manaslu-81630 \
     --gas auto --gas-adjustment 1.5 --gas-prices 1000000000asteem
   ```

5. **Check that it worked.** Within a minute the log shows `bridge key registered`:

   ```sh
   docker compose logs --tail 50 oracle-go | grep -i bridge
   ```

**Is there anything else to install?** No. The BNB data providers come from the hub contract, so you need no BNB node and no API key.

**If your node runs without Docker:** set `enable = true` under `[json-rpc]` in `app.toml`, with `address = "127.0.0.1:8545"` if the oracle
runs on the same machine, and restart the node. Then add `ORACLE_NODE_EVM_RPC=http://127.0.0.1:8545` to the oracle's settings. The Docker setup does all this
by itself. Always use **your own** node here, never a public one: your oracle signs what this node says.

## 3. Check the contracts and open the bridge

Once validators with 90% of the stake have registered, one of them runs `bridge start`. Then the BNB side is deployed, and a file is published,
`deploy.json`, with the transactions that created the contracts. **The bridge is still paused at this point, and it opens only by your vote.**

1. **Check the contracts yourself:**

   ```sh
   docker cp deploy.json steemvm-oracle-go:/tmp/deploy.json
   docker exec steemvm-oracle-go steem-oracle-go bridge verify-deployment /tmp/deploy.json
   ```

   Every contract must say `ok`, and the last line must say that only the validators can replace the code. Compare the settings it prints
   with the announcement. If your node started from a snapshot after the deployment, it doesn't have the old transactions. Add
   `--node https://evm.steemvmscan.com` in that case.

   **If any line says `WRONG`, don't vote.** Tell the other validators.

2. **Vote to open it:**

   ```sh
   docker exec steemvm-oracle-go steem-oracle-go bridge unpause
   ```

   With 90% of the weight the bridge opens at once, with 75% after 48 hours. Your vote tells everyone that you did the check.

3. **Look at the result:**

   ```sh
   docker exec steemvm-oracle-go steem-oracle-go bridge status
   ```

   It shows your weight, all validators and messengers, the fees, and for each token what is `locked` and what is `minted`. Those two should match. They can differ
   for a moment while a transfer is on its way.

## 4. Optional: become a messenger

Validators see transfers **from** BNB by themselves. Transfers **to** BNB must be carried there, and messengers do that.

| You earn | You pay |
|---|---|
| Half of the 0.10% bridge fee on every transfer you deliver | The BNB gas for your deliveries |
| The messenger fee in STEEM: the estimated gas plus 10% | The BNB gas when you carry validator updates and votes. Nobody pays that back |

1. Send BNB (on BNB Chain) to your validator's **own** `0x` address, the `operator` line of `bridge address`. You need at least 0.005 BNB to be listed. With
   0.02 BNB you won't fall below that right away.
2. Add this to `oracle/.env`, then restart the oracle as in step 2:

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
  transfers, new validator lists and messengers, and it votes to pause when something is wrong.
- **For an upgrade,** update your oracle first. It refuses to vote for code that isn't part of its own release.
- **Your share of the bridge fee** goes to your operator address automatically. To use another one, set `ORACLE_BRIDGE_PAYEE=0x...`.

## What the log tells you

| Message | Meaning | What to do |
|---|---|---|
| `bridge started` | The bridge part runs | Nothing |
| `send about 1 STEEM to the bridge key` | It has no STEEM for gas | Fund it (step 2) |
| `bridge idle … isn't in the validator set yet` | You joined after the start | Wait: you're in after the next validator update, at most once a day plus about 6 hours |
| `THE BRIDGE ISN'T RUNNING` | A setting is wrong. Price votes and Steem duties go on | Fix what the message names, then restart |
| `skipping an RPC provider for now` | One BNB data provider failed | Nothing. The oracle asks others |
| `no contract at …`, before the BNB contracts are deployed | The oracle looks for contracts that don't exist yet. `this oracle can't tell what happens on BNB` and an error at the end of `bridge status` belong to it | Nothing. It ends with the deployment |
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

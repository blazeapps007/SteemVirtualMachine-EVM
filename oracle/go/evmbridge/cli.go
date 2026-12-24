package evmbridge

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Usage lists the operator's commands. Every vote is signed with the bridge key
// and takes effect only once validators with enough weight cast the same one.
const Usage = `usage: steem-oracle-go bridge <command>

  run                              run only the bridge (without the Steem oracle)
  status                           show the bridge as this validator sees it
  address                          print the operator and bridge addresses
  start                            start the bridge with the first validator set
  actions [--all]                  list open votes
  approve <number>                 vote for an open action
  pause | unpause                  vote to stop or resume both sides
  tokens                           list the tokens the bridge accepts
  add-token <chain id> <token address> <cap> <daily limit> <minimum>
                                   vote to accept a token; the chain id is its home, SteemVM or BNB
  close-token <token>              vote to stop new transfers away from its home; the way back stays open
  open-token <token>
  set-cap <token> <amount>         vote for a new supply cap
  set-daily-limit <token> <amount>
  set-min <token> <amount>         vote for a new minimum transfer
  set-messenger-balance <amount>   vote for the gas coin a messenger must hold
  set-messenger-reward <amount>    vote for the STEEM paid per set update or setting
  set-bridge-fee <percent>         vote for the share of a transfer that is the bridge fee, like 0.10; at most 1
  add-rpc <provider> <url>         vote to add a shared RPC address
  remove-rpc <provider> <url>
  migrate <new minter address>     vote to replace the contract on the other chain; the current
                                   contract's own address cancels a migration that is waiting
  clear-alarm                      let this oracle sign again after an alarm

<token> is a symbol from the list (steem, sbd, sherpa) or <chain id>:<token address>.
`

// Command runs one operator command.
func Command(ctx context.Context, cfg Config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(Usage)
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "address":
		fmt.Fprintf(out, "operator   %s\nbridge key %s\n", crypto.PubkeyToAddress(cfg.OperatorKey.PublicKey), crypto.PubkeyToAddress(cfg.BridgeKey.PublicKey))
		return nil
	case "clear-alarm":
		was, err := ClearAlarm(cfg.StateDir, cfg.Hub)
		if err == nil {
			fmt.Fprintf(out, "cleared: %q. Restart the oracle.\n", was)
		}
		return err
	}
	h, err := OpenHub(ctx, cfg.NodeEVM, cfg.Hub, cfg.BridgeKey)
	if err != nil {
		return err
	}
	switch cmd {
	case "status":
		return status(ctx, cfg, h, out)
	case "start":
		if err := h.Send(ctx, &hubABI, h.Addr, "start"); err != nil {
			return err
		}
		fmt.Fprintln(out, "started")
		return nil
	case "tokens":
		return listTokens(ctx, h, out)
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	switch cmd {
	case "actions":
		fs := flag.NewFlagSet("actions", flag.ContinueOnError)
		all := fs.Bool("all", false, "include finished ones")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return listActions(ctx, h, v, *all, out)
	case "approve":
		if len(args) != 1 {
			return errors.New("approve needs the action number")
		}
		n, err := strconv.ParseUint(args[0], 10, 64)
		if err != nil {
			return err
		}
		a, err := h.Action(ctx, n)
		if err != nil {
			return err
		}
		if a.Kind == KindAddToken {
			info, err := h.TokenInfo(ctx, targetAsset(a.Target))
			if err != nil {
				return err
			}
			real, err := inspectToken(ctx, cfg, h, info.ChainId, info.Token)
			if err != nil {
				return err
			}
			if real.Name != info.Name || real.Symbol != info.Symbol || real.Decimals != info.Decimals || TokenHash(info).Big().Cmp(a.Value) != 0 {
				return fmt.Errorf("not voting: the contract is %q (%s) with %d decimals, the proposal says %q (%s) with %d",
					real.Name, real.Symbol, real.Decimals, info.Name, info.Symbol, info.Decimals)
			}
		}
		if a.Kind == KindMigrate {
			if err := checkMigration(ctx, cfg, h, v, a.Target); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "voting for action %d: %s\n", n, describe(ctx, h, a))
		return already(SignAction(ctx, h, cfg.BridgeKey, v.Domain, n, a))
	}
	kind, target, value, err := proposal(ctx, cfg, h, v, out, cmd, args)
	if err != nil {
		return err
	}
	n, _, err := Vote(ctx, h, cfg.BridgeKey, v, kind, target, value)
	if err != nil {
		return already(err)
	}
	fmt.Fprintf(out, "voted for action %d: %s\nOthers approve it with: bridge approve %d\n", n,
		describe(ctx, h, Action{Kind: kind, Target: target, Value: value}), n)
	return nil
}

// proposal turns a command into an action.
func proposal(ctx context.Context, cfg Config, h *Hub, view *View, out io.Writer, cmd string, args []string) (uint8, common.Address, *big.Int, error) {
	none, zero := common.Address{}, new(big.Int)
	fail := func(err error) (uint8, common.Address, *big.Int, error) { return 0, none, nil, err }
	want := func(n int) error {
		if len(args) != n {
			return fmt.Errorf("%s needs %d argument(s)\n\n%s", cmd, n, Usage)
		}
		return nil
	}
	switch cmd {
	case "pause", "unpause":
		if err := want(0); err != nil {
			return fail(err)
		}
		if cmd == "pause" {
			return KindPause, none, zero, nil
		}
		value, err := pauseToLift(ctx, cfg, h, view, out)
		return KindUnpause, none, value, err
	case "set-cap", "set-daily-limit", "set-min":
		if err := want(2); err != nil {
			return fail(err)
		}
		id, t, err := findToken(ctx, h, args[0])
		if err != nil {
			return fail(err)
		}
		v, err := ParseUnitsOf(args[1], t.Info.Decimals)
		if err != nil {
			return fail(err)
		}
		if cmd == "set-daily-limit" {
			if err := warnLarger(ctx, h, view, out, id, t, v); err != nil {
				return fail(err)
			}
		}
		return map[string]uint8{"set-cap": KindSetCap, "set-daily-limit": KindSetDailyLimit, "set-min": KindSetMinAmount}[cmd], assetTarget(id), v, nil
	case "add-token":
		if err := want(5); err != nil {
			return fail(err)
		}
		id, hash, err := describeToken(ctx, cfg, h, args)
		if err != nil {
			return fail(err)
		}
		return KindAddToken, assetTarget(id), hash.Big(), nil
	case "close-token", "open-token":
		if err := want(1); err != nil {
			return fail(err)
		}
		id, _, err := findToken(ctx, h, args[0])
		if err != nil {
			return fail(err)
		}
		if cmd == "open-token" {
			zero.SetInt64(1)
		}
		return KindSetTokenOpen, assetTarget(id), zero, nil
	case "set-messenger-balance", "set-messenger-reward":
		if err := want(1); err != nil {
			return fail(err)
		}
		v, err := ParseUnits(args[0])
		if err != nil {
			return fail(err)
		}
		if cmd == "set-messenger-balance" {
			return KindMessengerBalance, none, v, nil
		}
		return KindMessengerReward, none, v, nil
	case "set-bridge-fee":
		if err := want(1); err != nil {
			return fail(err)
		}
		v, err := parsePercent(args[0])
		if err != nil {
			return fail(err)
		}
		return KindSetBridgeFee, none, v, nil
	case "add-rpc", "remove-rpc":
		if err := want(2); err != nil {
			return fail(err)
		}
		id := RPCID(args[0], args[1])
		if cmd == "remove-rpc" {
			return KindRemoveRPC, none, id.Big(), nil
		}
		if err := checkRPC(ctx, h.RemoteChainID, args[1]); err != nil {
			return fail(err)
		}
		known, err := h.RPCByID(ctx, id)
		if err != nil {
			return fail(err)
		}
		if known.Url != "" {
			return KindAddRPC, none, id.Big(), nil
		}
		if err := h.Send(ctx, &hubABI, h.Addr, "describeRpc", args[0], args[1]); err != nil {
			return fail(err)
		}
		return KindAddRPC, none, id.Big(), nil
	case "migrate":
		if err := want(1); err != nil {
			return fail(err)
		}
		if !common.IsHexAddress(args[0]) {
			return fail(fmt.Errorf("%q is not an address", args[0]))
		}
		target := common.HexToAddress(args[0])
		if err := checkMigration(ctx, cfg, h, view, target); err != nil {
			return fail(err)
		}
		return KindMigrate, target, zero, nil
	}
	return fail(fmt.Errorf("unknown command %q\n\n%s", cmd, Usage))
}

// parsePercent reads a percentage as parts of 10000.
func parsePercent(s string) (*big.Int, error) {
	v, err := ParseUnitsOf(strings.TrimSuffix(s, "%"), 2)
	if err != nil {
		return nil, fmt.Errorf("%q is not a percentage with up to 2 decimals", s)
	}
	if v.Cmp(big.NewInt(100)) > 0 {
		return nil, errors.New("the bridge fee can be 1% at most")
	}
	return v, nil
}

// checkMigration refuses a new BridgeMinter that wasn't deployed to replace the one
// in use. The contract checks the same, but only when the vote is carried. The
// address in use is fine: it cancels a waiting migration.
func checkMigration(ctx context.Context, cfg Config, h *Hub, v *View, target common.Address) error {
	if target == v.Minter {
		return nil
	}
	remote, err := openRemote(ctx, cfg, h)
	if err != nil {
		return err
	}
	type origin struct {
		Previous, Hub common.Address
		Chain         uint64
	}
	got, _, err := onTwo(ctx, remote, func(ctx context.Context, c *ethclient.Client) (o origin, err error) {
		if code, err := c.CodeAt(ctx, target, nil); err != nil || len(code) == 0 {
			return o, err
		}
		if o.Previous, err = read1[common.Address](ctx, c, &minterABI, target, nil, "previous"); err != nil {
			return o, err
		}
		if o.Hub, err = read1[common.Address](ctx, c, &minterABI, target, nil, "svmHub"); err != nil {
			return o, err
		}
		o.Chain, err = read1[uint64](ctx, c, &minterABI, target, nil, "svmChainId")
		return o, err
	})
	if err != nil {
		return fmt.Errorf("can't check the new contract: %w", err)
	}
	for _, o := range got {
		if o != (origin{v.Minter, h.Addr, h.chainID.Uint64()}) {
			return fmt.Errorf("not voting: %s wasn't deployed to replace %s", target, v.Minter)
		}
	}
	return nil
}

// pauseToLift is the nonce of the latest pause on either side: what an unpause has
// to name, so it can't lift one that comes later.
func pauseToLift(ctx context.Context, cfg Config, h *Hub, v *View, out io.Writer) (*big.Int, error) {
	latest := v.PauseNonce
	remote, err := openRemote(ctx, cfg, h)
	if err != nil {
		return nil, err
	}
	got, _, err := onTwo(ctx, remote, func(ctx context.Context, c *ethclient.Client) (*big.Int, error) {
		return read1[*big.Int](ctx, c, &minterABI, v.Minter, nil, "lastPause")
	})
	if err != nil {
		return nil, fmt.Errorf("can't read the latest pause on the other chain: %w", err)
	}
	for _, x := range got {
		latest = max(latest, x.Uint64())
	}
	if latest == 0 {
		return nil, errors.New("the bridge was never paused")
	}
	fmt.Fprintf(out, "lifting every pause up to the one of %s\n", timeOf(latest).UTC().Format(time.DateTime+" MST"))
	return bigU(latest), nil
}

// warnLarger tells the operator which open transfers a lower daily limit would
// hold back: the other chain never lets a single one above the limit through.
func warnLarger(ctx context.Context, h *Hub, v *View, out io.Writer, asset uint32, t TokenRow, limit *big.Int) error {
	const look = 5000
	list, err := h.Withdrawals(ctx, upTo(max(1, v.LastID-min(v.LastID, look)), v.LastID))
	if err != nil {
		return err
	}
	n, sum := 0, new(big.Int)
	for _, w := range list {
		if w.Asset == asset && !w.Delivered && w.Amount.Cmp(limit) > 0 {
			n++
			sum.Add(sum, w.Amount)
		}
	}
	if n > 0 {
		fmt.Fprintf(out, "WARNING: %d open transfer(s) are larger than this limit, %s %s together. They can't be delivered until the limit is raised again.\n",
			n, UnitsOf(sum, t.Info.Decimals), t.Info.Symbol)
	}
	return nil
}

func already(err error) error {
	if isRevert(err, "AlreadyDone") {
		return errors.New("this validator has already voted for it")
	}
	return err
}

// RPCID is an RPC address's id on the hub.
func RPCID(provider, url string) common.Hash {
	str, _ := abi.NewType("string", "", nil)
	b, _ := abi.Arguments{{Type: str}, {Type: str}}.Pack(provider, url)
	return crypto.Keccak256Hash(b)
}

func checkRPC(ctx context.Context, chainID uint64, url string) error {
	c, err := ethclient.DialContext(ctx, url)
	if err != nil {
		return err
	}
	defer c.Close()
	id, err := c.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("%s doesn't answer: %w", url, err)
	}
	if id.Uint64() != chainID {
		return fmt.Errorf("%s is chain %s, not %d", url, id, chainID)
	}
	_, err = finalized(ctx, c)
	return err
}

func describe(ctx context.Context, h *Hub, a Action) string {
	name := KindName(a.Kind)
	switch a.Kind {
	case KindSetCap, KindSetDailyLimit, KindSetMinAmount:
		return name + " " + h.Amount(ctx, targetAsset(a.Target), a.Value)
	case KindAddToken:
		t, err := h.TokenInfo(ctx, targetAsset(a.Target))
		if err != nil {
			return name + " " + a.Target.Hex()
		}
		return fmt.Sprintf("%s %s (%s) %s:%s, %d decimals, cap %s, daily limit %s, minimum %s", name, t.Symbol, t.Name,
			h.chainName(t.ChainId), t.Token, t.Decimals, UnitsOf(t.Cap, t.Decimals), UnitsOf(t.DailyLimit, t.Decimals), UnitsOf(t.MinAmount, t.Decimals))
	case KindSetTokenOpen:
		verb := "close-token "
		if a.Value.Sign() != 0 {
			verb = "open-token "
		}
		t, err := h.TokenInfo(ctx, targetAsset(a.Target))
		if err != nil {
			return verb + a.Target.Hex()
		}
		return verb + t.Symbol
	case KindAddMessenger, KindRemoveMessenger, KindMigrate:
		return name + " " + a.Target.Hex()
	case KindMessengerBalance, KindMessengerReward:
		return name + " " + Units(a.Value)
	case KindSetBridgeFee:
		return name + " " + UnitsOf(a.Value, 2) + "%"
	case KindAddRPC, KindRemoveRPC:
		if e, err := h.RPCByID(ctx, common.BigToHash(a.Value)); err == nil && e.Url != "" {
			return fmt.Sprintf("%s %s %s", name, e.Provider, e.Url)
		}
		return fmt.Sprintf("%s id %#x", name, a.Value)
	}
	return name
}

func listActions(ctx context.Context, h *Hub, v *View, all bool, out io.Writer) error {
	shown := 0
	list, err := h.ActionList(ctx, upTo(1, v.Actions))
	if err != nil {
		return err
	}
	for n := v.Actions; n > 0; n-- {
		a := list[n-1]
		if finished(a) && !all {
			continue
		}
		who, _, _, err := h.Signatures(ctx, Digest(v.Domain, a.hash(n)))
		if err != nil {
			return err
		}
		weight := 0
		for _, s := range who {
			weight += int(v.Active.weightOf(s))
		}
		state := "open"
		if a.PassedAt != 0 {
			state = "passed"
		}
		if a.Applied {
			state += ", applied on SteemVM"
		}
		if a.Carried {
			state += ", carried to the other chain"
		}
		fmt.Fprintf(out, "%4d  %-60s weight %5d  %s\n", n, describe(ctx, h, a), weight, state)
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(out, "no open votes")
	}
	return nil
}

func status(ctx context.Context, cfg Config, h *Hub, out io.Writer) error {
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "hub %s\ncustody %s\nminter %s on chain %d\n", h.Addr, h.Custody, v.Minter, h.RemoteChainID)
	fmt.Fprintf(out, "started %t, paused %t, retired %t, transfers out %d, votes %d\n", v.started(), v.Paused, v.Retired, v.LastID, v.Actions)
	fmt.Fprintf(out, "this bridge key %s has weight %d\n", h.Self, v.Active.weightOf(h.Self))
	st, err := openStore(cfg.StateDir, h.Addr)
	if err != nil {
		return err
	}
	if a := st.alarm(); a != "" {
		fmt.Fprintf(out, "ALARM: %s\n", a)
	}
	fmt.Fprintf(out, "validator set %d", v.Active.Nonce)
	if v.Pending.Nonce > v.Active.Nonce {
		fmt.Fprintf(out, " (set %d is waiting)", v.Pending.Nonce)
	}
	fmt.Fprintln(out)
	for i, op := range v.Active.Operators {
		fmt.Fprintf(out, "  %s  %5d  signs with %s\n", op, v.Active.Weights[i], v.Active.Signers[i])
	}
	messengers, err := h.Messengers(ctx)
	if err != nil {
		return err
	}
	list := make([]common.Address, 0, len(messengers))
	for a := range messengers {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Cmp(list[j]) < 0 })
	fmt.Fprintln(out, "messengers")
	for _, a := range list {
		fmt.Fprintf(out, "  %s  %s\n", a, map[uint8]string{0: "left", 1: "pending", 2: "listed", 3: "leaving"}[messengers[a].Status])
	}
	tokens, err := h.Listed(ctx)
	if err != nil {
		return err
	}
	if err := feeStatus(ctx, cfg, h, tokens, out); err != nil {
		return err
	}

	remote, err := openRemote(ctx, cfg, h)
	if err != nil {
		return err
	}
	a, names, err := remote.snapshot(ctx, v.Minter, cursors{Return: 1}, nil)
	if err != nil {
		return err
	}
	s := a.States[0]
	fmt.Fprintf(out, "chain %d (from %s): set %d, paused %t\n", h.RemoteChainID, strings.Join(names, " and "), s.SetNonce, s.Paused)
	if s.Next.ReadyAt != 0 {
		note := ""
		if set, err := h.Set(ctx, s.Next.Hash); err != nil {
			return err
		} else if set.Nonce == 0 {
			note = ". STEEMVM NEVER MADE IT: vote to pause"
		}
		fmt.Fprintf(out, "  set %d takes effect there after %s%s\n", s.Next.Nonce, unix(s.Next.ReadyAt).UTC().Format(time.DateTime+" MST"), note)
	}
	for _, id := range tokenIDs(tokens) {
		t := tokens[id]
		here, err := h.held(ctx, id, t)
		if err != nil {
			return err
		}
		there := new(big.Int)
		if x := s.asset(id); x != nil {
			there = x.Amount
		}
		locked, minted := here, there
		if t.Info.ChainId == h.RemoteChainID {
			locked, minted = there, here
		}
		fmt.Fprintf(out, "  %-8s from %s: locked %s, minted %s%s\n", t.Info.Symbol, h.chainName(t.Info.ChainId),
			UnitsOf(locked, t.Info.Decimals), UnitsOf(minted, t.Info.Decimals), closed(t))
	}
	return nil
}

// feeStatus prints what sending costs and who can collect what.
func feeStatus(ctx context.Context, cfg Config, h *Hub, tokens map[uint32]TokenRow, out io.Writer) error {
	var bps, fee, reward, pool *big.Int
	for _, f := range []struct {
		name string
		to   **big.Int
	}{{"bridgeFeeBps", &bps}, {"messengerFee", &fee}, {"messengerReward", &reward}, {"rewardPool", &pool}} {
		var err error
		if *f.to, err = feesRead[*big.Int](ctx, h, f.name); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "fees: %s%% of a transfer, and at least %s STEEM for the messenger\n", UnitsOf(bps, 2), Units(fee))
	fmt.Fprintf(out, "  %s STEEM per set update or setting, from a pool of %s\n", Units(reward), Units(pool))
	treasury, err := feesRead[common.Address](ctx, h, "treasury")
	if err != nil {
		return err
	}
	ids := tokenIDs(tokens)
	for _, a := range []struct {
		name string
		addr common.Address
	}{{"this validator", crypto.PubkeyToAddress(cfg.OperatorKey.PublicKey)}, {"treasury", treasury}} {
		payee, err := feesRead[common.Address](ctx, h, "payeeOf", a.addr)
		if err != nil {
			return err
		}
		amounts, err := h.Claimable(ctx, a.addr, ids)
		if err != nil {
			return err
		}
		var parts []string
		for _, id := range ids {
			if amounts[id].Sign() > 0 {
				parts = append(parts, UnitsOf(amounts[id], tokens[id].Info.Decimals)+" "+tokens[id].Info.Symbol)
			}
		}
		if len(parts) == 0 {
			parts = []string{"nothing"}
		}
		fmt.Fprintf(out, "  %s, paid to %s, can collect: %s\n", a.name, payee, strings.Join(parts, ", "))
	}
	return nil
}

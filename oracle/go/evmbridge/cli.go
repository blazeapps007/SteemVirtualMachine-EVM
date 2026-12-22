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
  set-cap <steem|sbd> <amount>     vote for a new supply cap
  set-daily-limit <steem|sbd> <amount>
  set-min <steem|sbd> <amount>     vote for a new minimum transfer
  set-relayer-balance <amount>     vote for the gas coin a relayer must hold
  set-relay-reward <amount>        vote for the STEEM paid per set update or setting
  add-rpc <provider> <url>         vote to add a shared RPC address
  remove-rpc <provider> <url>
  migrate <new minter address>     vote to replace the contract on the other chain
  clear-alarm                      let this oracle sign again after an alarm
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
		fmt.Fprintf(out, "voting for action %d: %s\n", n, describe(ctx, h, a))
		return already(SignAction(ctx, h, cfg.BridgeKey, v.Domain, n, a.Kind, a.Target, a.Value))
	}
	kind, target, value, err := proposal(ctx, h, cmd, args)
	if err != nil {
		return err
	}
	n, err := vote(ctx, cfg, h, v, kind, target, value)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "voted for action %d: %s\nOthers approve it with: bridge approve %d\n", n,
		describe(ctx, h, Action{Kind: kind, Target: target, Value: value}), n)
	return nil
}

// proposal turns a command into an action.
func proposal(ctx context.Context, h *Hub, cmd string, args []string) (uint8, common.Address, *big.Int, error) {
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
		return KindUnpause, none, zero, nil
	case "set-cap", "set-daily-limit", "set-min":
		if err := want(2); err != nil {
			return fail(err)
		}
		var target common.Address
		switch strings.ToLower(args[0]) {
		case "steem":
		case "sbd":
			target[19] = AssetSBD
		default:
			return fail(fmt.Errorf("%q must be steem or sbd", args[0]))
		}
		v, err := ParseUnits(args[1])
		if err != nil {
			return fail(err)
		}
		return map[string]uint8{"set-cap": KindSetCap, "set-daily-limit": KindSetDailyLimit, "set-min": KindSetMinAmount}[cmd], target, v, nil
	case "set-relayer-balance", "set-relay-reward":
		if err := want(1); err != nil {
			return fail(err)
		}
		v, err := ParseUnits(args[0])
		if err != nil {
			return fail(err)
		}
		if cmd == "set-relayer-balance" {
			return KindRelayerBalance, none, v, nil
		}
		return KindRelayReward, none, v, nil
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
		known, err := h.RPCList(ctx)
		if err != nil {
			return fail(err)
		}
		for _, e := range known {
			if e.Provider == args[0] && e.Url == args[1] {
				return KindAddRPC, none, id.Big(), nil
			}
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
		return KindMigrate, common.HexToAddress(args[0]), zero, nil
	}
	return fail(fmt.Errorf("unknown command %q\n\n%s", cmd, Usage))
}

// vote joins an open action that says the same, or creates it.
func vote(ctx context.Context, cfg Config, h *Hub, v *View, kind uint8, target common.Address, value *big.Int) (uint64, error) {
	n := v.Actions + 1
	for i := v.Actions; i > 0 && i+200 > v.Actions; i-- {
		a, err := h.Action(ctx, i)
		if err != nil {
			return 0, err
		}
		if a.Kind == kind && a.Target == target && a.Value.Cmp(value) == 0 && a.PassedAt == 0 && !finished(a) {
			n = i
			break
		}
	}
	return n, already(SignAction(ctx, h, cfg.BridgeKey, v.Domain, n, kind, target, value))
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
		return fmt.Sprintf("%s %s %s", name, assetName(a.Target[19]), Units(a.Value))
	case KindAddRelayer, KindRemoveRelayer, KindMigrate:
		return name + " " + a.Target.Hex()
	case KindRelayerBalance, KindRelayReward:
		return name + " " + Units(a.Value)
	case KindAddRPC, KindRemoveRPC:
		if list, err := h.RPCList(ctx); err == nil {
			for _, e := range list {
				if RPCID(e.Provider, e.Url).Big().Cmp(a.Value) == 0 {
					return fmt.Sprintf("%s %s %s", name, e.Provider, e.Url)
				}
			}
		}
		return fmt.Sprintf("%s id %#x", name, a.Value)
	}
	return name
}

func listActions(ctx context.Context, h *Hub, v *View, all bool, out io.Writer) error {
	shown := 0
	for n := v.Actions; n > 0; n-- {
		a, err := h.Action(ctx, n)
		if err != nil {
			return err
		}
		if finished(a) && !all {
			continue
		}
		who, _, _, err := h.Signatures(ctx, Digest(v.Domain, HashAction(bigU(n), a.Kind, a.Target, a.Value)))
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
	relayers, err := h.Relayers(ctx)
	if err != nil {
		return err
	}
	list := make([]common.Address, 0, len(relayers))
	for a := range relayers {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Cmp(list[j]) < 0 })
	fmt.Fprintln(out, "relayers")
	for _, a := range list {
		i := relayers[a]
		fmt.Fprintf(out, "  %s  %-7s  min fee %s, owed %s STEEM\n", a,
			map[uint8]string{0: "left", 1: "pending", 2: "listed", 3: "leaving"}[i.Status], Units(i.MinFee), Units(i.Owed))
	}

	remote := NewRemote(h.RemoteChainID, h.Self)
	rpcs := cfg.RPCs
	if len(rpcs) == 0 {
		if rpcs, err = h.RPCList(ctx); err != nil {
			return err
		}
	}
	if err := remote.Load(rpcs); err != nil {
		return err
	}
	a, names, err := remote.snapshot(ctx, v.Minter, cursors{Return: 1}, nil)
	if err != nil {
		return err
	}
	s := a.States[0]
	fmt.Fprintf(out, "chain %d (from %s): set %d, paused %t\n", h.RemoteChainID, strings.Join(names, " and "), s.SetNonce, s.Paused)
	for asset := range uint8(assetCount) {
		locked, err := custodyRead[*big.Int](ctx, h, "locked", asset)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "  %-5s locked %s, minted %s\n", assetName(asset), Units(locked), Units(s.Supply[asset]))
	}
	return nil
}

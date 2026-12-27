package evmbridge

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// Usage lists the operator's commands. Every vote is signed with the bridge key
// and takes effect only once validators with enough weight cast the same one.
const Usage = `usage: steem-oracle-go bridge <command>

  run                              run only the bridge (without the Steem oracle)
  status                           show the bridge as this validator sees it
  verify-deployment <file> [--node <SteemVM EVM RPC>]
                                   check how the contracts were created, before the first transfer. The file has the
                                   creation transactions and is published with the addresses
  address                          print the operator and bridge addresses, in both forms
  start                            start the bridge with the first validator set
  actions [--all]                  list open votes
  approve <number> [--yes]         show an open action and vote for it; --yes doesn't ask first. New code must be
                                   the one this release was made with (or add --unpublished)
  pause | unpause                  vote to stop or resume both sides
  tokens                           list the tokens the bridge accepts
  add-token <chain id> <token address> <cap> <daily limit> <minimum>
                                   vote to accept a token; the chain id is its home, SteemVM or BNB.
                                   A cap or daily limit can be: none
  close-token <token>              vote to stop new transfers away from its home; the way back stays open
  open-token <token>
  set-cap <token> <amount>         vote for a new supply cap
  set-daily-limit <token> <amount>
  set-min <token> <amount>         vote for a new fixed minimum, for both directions
  set-min-usd <dollars>            vote for the least worth of a transfer to BNB, like 5; 0 switches it off
  set-price-feed <token> <name>    vote for the price a token is counted at, like STEEM/USD_External, or: none
  set-price-rate <token> <rate>    vote for what one token counts of that price: 0.004 for SHERPA in STEEM
  set-messenger-balance <amount>   vote for the gas coin a messenger must hold
  set-bridge-fee <percent>         vote for the share of a transfer that is the bridge fee, like 0.10; at most 1
  add-rpc <provider> <url>         vote to add a shared RPC address
  remove-rpc <provider> <url>
  upgrade <contract> <address of the new code> [--unpublished]
                                   vote to run new code. Contracts: minter and vault on the other chain;
                                   hub, custody, votes, sets, rpcs, tokens and fees on SteemVM. The code
                                   must be the one this release was made with, unless --unpublished
  upgrade <contract> cancel        vote for the code in use, which stops an upgrade that is waiting
  new-key                          replace this validator's bridge key, for example after a leak
  clear-alarm                      let this oracle sign again after an alarm; what was wrong is remembered

<token> is a symbol from the list (steem, sbd, sherpa, bnb.usdc) or <chain id>:<token address>.
`

// Command runs one operator command.
func Command(ctx context.Context, cfg Config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(Usage)
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "address":
		for _, x := range []struct {
			name string
			key  *ecdsa.PrivateKey
		}{{"operator", cfg.OperatorKey}, {"bridge key", cfg.BridgeKey}} {
			a := crypto.PubkeyToAddress(x.key.PublicKey)
			same, err := bech32.ConvertAndEncode("steem", a[:]) // for steemvmd tx bank send
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%-10s %s = %s\n", x.name, a, same)
		}
		return nil
	case "clear-alarm":
		cfg, err := cfg.resolved(ctx)
		if err != nil {
			return err
		}
		was, err := ClearAlarm(cfg.StateDir, cfg.Hub)
		if err == nil {
			fmt.Fprintf(out, "The oracle signs again in a moment. It won't raise the alarm for these any more, only for something new:\n  %s\n", strings.Join(was, "\n  "))
		}
		return err
	}
	cfg, err := cfg.resolved(ctx)
	if err != nil {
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
	case "verify-deployment":
		return verifyDeployment(ctx, cfg, h, args, out)
	case "new-key":
		return newKey(ctx, cfg, h, out)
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
		args, unpublished := withoutFlag(args, "--unpublished")
		args, yes := withoutFlag(args, "--yes")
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
				return fmt.Errorf("not voting: the contract is %+q (%+q) with %d decimals, the proposal says %+q (%+q) with %d",
					real.Name, real.Symbol, real.Decimals, info.Name, info.Symbol, info.Decimals)
			}
		}
		if a.Kind == KindUpgradeRemote || a.Kind == KindUpgradeLocal {
			if err := checkUpgradeVote(ctx, cfg, h, a, unpublished, out); err != nil {
				return err
			}
		}
		if a.Kind == KindAddRPC {
			e, err := h.RPCByID(ctx, common.BigToHash(a.Value))
			if err != nil {
				return err
			}
			if err := checkRPC(ctx, h.RemoteChainID, e.Url); err != nil {
				return fmt.Errorf("not voting: %w", err)
			}
		}
		fmt.Fprintf(out, "action %d: %s\n  kind %d (%s), target %s, value %s\n  proposed %s\n", n, describe(ctx, h, a),
			a.Kind, KindName(a.Kind), a.Target, a.Value, unix(a.CreatedAt).UTC().Format(time.DateTime+" MST"))
		if !yes && !confirmed(cfg.In, out, "Vote for it? Type yes: ") {
			return errors.New("not voted")
		}
		who, _, _, err := h.Signatures(ctx, Digest(v.Domain, a.hash(n)))
		if err != nil {
			return err
		}
		keys := cliSigners(cfg, v)
		if slices.Contains(who, keys[0].addr) {
			fmt.Fprintln(out, "this validator had voted for it already; it's only counted again, with today's weights")
		}
		for _, s := range keys {
			if err := SignAction(ctx, h, s.key, v.Domain, n, a); err != nil {
				return err
			}
		}
		return nil
	}
	kind, target, value, err := proposal(ctx, cfg, h, v, out, cmd, args)
	if err != nil {
		return err
	}
	from := h
	if kind == KindPause {
		if from = h.payer(ctx, cfg.OperatorKey); from != h {
			fmt.Fprintln(out, "the bridge key has no STEEM, so the operator address pays for this vote")
		}
	}
	keys := cliSigners(cfg, v)
	n, a, err := Vote(ctx, from, keys[0].key, v, kind, target, value)
	if err != nil {
		return err
	}
	for _, s := range keys[1:] {
		if err := SignAction(ctx, from, s.key, v.Domain, n, a); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "voted for action %d: %s\nOthers approve it with: bridge approve %d\n", n,
		describe(ctx, h, Action{Kind: kind, Target: target, Value: value}), n)
	return nil
}

// cliSigners are the keys a command signs with: at least the bridge key, whose refusal says what's wrong.
func cliSigners(cfg Config, v *View) []signer {
	if s := signersOf(cfg, v); len(s) > 0 {
		return s
	}
	return []signer{signerOf(cfg.BridgeKey)}
}

func confirmed(in io.Reader, out io.Writer, question string) bool {
	if in == nil {
		return false
	}
	fmt.Fprint(out, question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "yes")
}

// newKey makes another bridge key. The old one stays, only to sign the validator-set
// update that brings the new one in.
func newKey(ctx context.Context, cfg Config, h *Hub, out io.Writer) error {
	if stored, _, err := BridgeKey("", cfg.StateDir); err != nil {
		return err
	} else if !stored.Equal(cfg.BridgeKey) {
		return errors.New("the bridge key comes from ORACLE_BRIDGE_KEY: put a new one there, and the one so far into ORACLE_BRIDGE_KEY_OLD")
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	// After two changes in a row the set still holds the first key.
	keep := !v.member(h.Self) && cfg.OldKey != nil && v.member(crypto.PubkeyToAddress(cfg.OldKey.PublicKey))
	addr, err := NewBridgeKey(cfg.StateDir, keep)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The new bridge key is %s. Now:\n  1. send it about 1 STEEM\n  2. restart the oracle, which registers it\n"+
		"It counts once the next validator set is on the other chain. Until then the old key %s keeps signing for that,\nso leave a little STEEM on it.\n", addr, h.Self)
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
		parse := ParseLimitOf
		if cmd == "set-min" {
			parse = ParseUnitsOf
		}
		v, err := parse(args[1], t.Info.Decimals)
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
	case "set-min-usd", "set-messenger-balance":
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
		return KindSetMinUSD, none, v, nil
	case "set-price-feed", "set-price-rate":
		if err := want(2); err != nil {
			return fail(err)
		}
		id, _, err := findToken(ctx, h, args[0])
		if err != nil {
			return fail(err)
		}
		if cmd == "set-price-rate" {
			v, err := ParseUnits(args[1])
			return KindSetPriceRate, assetTarget(id), v, err
		}
		v, err := feedValue(args[1])
		if err != nil {
			return fail(err)
		}
		if v.Sign() != 0 {
			now, err := tokensRead[*big.Int](ctx, h, "priceNow", [32]byte(common.BigToHash(v)))
			if err != nil {
				return fail(err)
			}
			if now.Sign() == 0 {
				return fail(fmt.Errorf("SteemVM has no price called %q from the last day", args[1]))
			}
		}
		return KindSetPriceFeed, assetTarget(id), v, nil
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
		if _, ok := companyOf(args[0]); !ok {
			return fail(fmt.Errorf("%+q can't be a provider's name: use letters, digits, spaces, dots, - and _", args[0]))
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
	case "upgrade":
		return upgradeVote(ctx, cfg, h, args, out)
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
		if !v.Paused {
			return nil, errors.New("the bridge was never paused")
		}
		fmt.Fprintln(out, "opening the bridge for the first time")
		return new(big.Int), nil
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
			n, UnitsOf(sum, t.Info.Decimals), t.Info.Label())
	}
	return nil
}

// RPCID is an RPC address's id on the hub.
func RPCID(provider, url string) common.Hash {
	str, _ := abi.NewType("string", "", nil)
	b, _ := abi.Arguments{{Type: str}, {Type: str}}.Pack(provider, url)
	return crypto.Keccak256Hash(b)
}

func checkRPC(ctx context.Context, chainID uint64, url string) error {
	client, err := rpc.DialOptions(ctx, url, rpc.WithHTTPClient(remoteClient()))
	if err != nil {
		return remoteError{err}
	}
	c := ethclient.NewClient(client)
	defer c.Close()
	id, err := c.ChainID(ctx)
	if err != nil {
		return remoteError{fmt.Errorf("%s doesn't answer: %w", url, err)}
	}
	if id.Cmp(bigU(chainID)) != 0 {
		return remoteError{fmt.Errorf("%s is chain %s, not %d", url, id, chainID)}
	}
	if err := fresh(ctx, c); err != nil {
		return remoteError{err}
	}
	if _, err = finalized(ctx, c); err != nil {
		return remoteError{err}
	}
	return nil
}

func describe(ctx context.Context, h *Hub, a Action) string {
	name := KindName(a.Kind)
	switch a.Kind {
	case KindSetCap, KindSetDailyLimit, KindSetMinAmount:
		if t, err := h.TokenInfo(ctx, targetAsset(a.Target)); err == nil && a.Value.Cmp(maxAmount) >= 0 {
			return name + " " + t.Label() + " none"
		}
		return name + " " + h.Amount(ctx, targetAsset(a.Target), a.Value)
	case KindAddToken:
		t, err := h.TokenInfo(ctx, targetAsset(a.Target))
		if err != nil {
			return name + " " + a.Target.Hex()
		}
		return fmt.Sprintf("%s %s (%s) %s:%s, %d decimals, cap %s, daily limit %s, minimum %s", name, t.Label(), plain(t.Name),
			h.chainName(t.ChainId), t.Token, t.Decimals, LimitOf(t.Cap, t.Decimals), LimitOf(t.DailyLimit, t.Decimals), UnitsOf(t.MinAmount, t.Decimals))
	case KindSetTokenOpen:
		verb := "close-token "
		if a.Value.Sign() != 0 {
			verb = "open-token "
		}
		t, err := h.TokenInfo(ctx, targetAsset(a.Target))
		if err != nil {
			return verb + a.Target.Hex()
		}
		return verb + t.Label()
	case KindAddMessenger, KindRemoveMessenger:
		return name + " " + a.Target.Hex()
	case KindUpgradeRemote, KindUpgradeLocal:
		return fmt.Sprintf("%s %s to the code %s", name, h.contractName(ctx, a.Target), common.BigToAddress(a.Value))
	case KindMessengerBalance:
		return name + " " + Units(a.Value)
	case KindSetMinUSD:
		return name + " $" + Units(a.Value)
	case KindSetPriceFeed, KindSetPriceRate:
		v := Units(a.Value)
		if a.Kind == KindSetPriceFeed {
			v = feedName(common.BigToHash(a.Value))
		}
		if t, err := h.TokenInfo(ctx, targetAsset(a.Target)); err == nil {
			return name + " " + t.Label() + " " + v
		}
		return name + " " + a.Target.Hex() + " " + v
	case KindSetBridgeFee:
		return name + " " + UnitsOf(a.Value, 2) + "%"
	case KindAddRPC, KindRemoveRPC:
		if e, err := h.RPCByID(ctx, common.BigToHash(a.Value)); err == nil && e.Url != "" {
			return fmt.Sprintf("%s %s %s", name, plain(e.Provider), plain(e.Url))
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
	if v.Paused && v.PauseNonce == 0 {
		if err := openingStatus(ctx, h, v, out); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "this bridge key %s has weight %d\n", h.Self, v.Active.weightOf(h.Self))
	if me := crypto.PubkeyToAddress(cfg.OperatorKey.PublicKey); selfListed(v.Active, me) {
		fmt.Fprintf(out, "this validator is listed under its operator address %s, with weight %d; its bridge key takes over with the next set\n", me, v.Active.weightOf(me))
	}
	st, err := openStore(cfg.StateDir, h.Addr)
	if err != nil {
		return err
	}
	if a := st.alarm(); a != "" {
		fmt.Fprintf(out, "ALARM: %s\n", a)
		for _, p := range st.s.Problems {
			fmt.Fprintf(out, "  %s\n", p.Why)
		}
	}
	if cfg.OldKey != nil {
		old := crypto.PubkeyToAddress(cfg.OldKey.PublicKey)
		fmt.Fprintf(out, "the bridge key before it, %s, has weight %d\n", old, v.Active.weightOf(old))
	}
	fmt.Fprintf(out, "validator set %d", numberOf(v.Active.Nonce))
	if v.hasNext() {
		fmt.Fprintf(out, " (set %d is waiting)", numberOf(v.Pending.Nonce))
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
	fmt.Fprintf(out, "chain %d (from %s): set %d, paused %t\n", h.RemoteChainID, strings.Join(names, " and "), numberOf(s.SetNonce), s.Paused)
	if s.Next.ReadyAt != 0 {
		note := map[uint8]string{setSlow: ", signed by two thirds: a pause stops it", setStrong: ", signed by 90%: a pause doesn't stop it"}[s.Next.Level]
		if set, err := h.Set(ctx, s.Next.Hash); err != nil {
			return err
		} else if set.Nonce == 0 && s.Next.Level >= setStrong {
			note += ". STEEMVM NEVER MADE IT: only a new set signed by 90% can take its place"
		} else if set.Nonce == 0 {
			note += ". STEEMVM NEVER MADE IT: vote to pause"
		}
		fmt.Fprintf(out, "  set %d takes effect there after %s%s\n", numberOf(s.Next.Nonce), clock(s.Next.ReadyAt), note)
	}
	if u := s.Upgrade; u.ReadyAt != 0 {
		note := ""
		if strange, err := strangeUpgrade(&bnbView{Upgrade: u}, func(n uint64) (Action, error) { return h.Action(ctx, n) }); err != nil {
			return err
		} else if strange {
			note = ". STEEMVM'S VALIDATORS DIDN'T VOTE FOR IT: vote to pause"
		}
		fmt.Fprintf(out, "  %s gets the code %s there after %s%s\n", h.contractName(ctx, u.Target), u.Code, unix(u.ReadyAt).UTC().Format(time.DateTime+" MST"), note)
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
		fmt.Fprintf(out, "  %-8s from %s: locked %s, minted %s%s\n", t.Info.Label(), h.chainName(t.Info.ChainId),
			UnitsOf(locked, t.Info.Decimals), UnitsOf(minted, t.Info.Decimals), closed(t))
	}
	return nil
}

// feeStatus prints what sending costs and who can collect what.
func feeStatus(ctx context.Context, cfg Config, h *Hub, tokens map[uint32]TokenRow, out io.Writer) error {
	var bps, fee *big.Int
	for _, f := range []struct {
		name string
		to   **big.Int
	}{{"bridgeFeeBps", &bps}, {"messengerFee", &fee}} {
		var err error
		if *f.to, err = feesRead[*big.Int](ctx, h, f.name); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "fees: %s%% of a transfer, and at least %s STEEM for the messenger\n", UnitsOf(bps, 2), Units(fee))
	usd, err := tokensRead[*big.Int](ctx, h, "minUsd")
	if err != nil {
		return err
	}
	var least, unpriced []string
	for _, id := range tokenIDs(tokens) {
		t := tokens[id]
		v, err := h.Minimum(ctx, id)
		if err != nil {
			return err
		}
		least = append(least, UnitsOf(v, t.Info.Decimals)+" "+t.Info.Label())
		if v.Cmp(t.Info.MinAmount) == 0 {
			unpriced = append(unpriced, t.Info.Label())
		}
	}
	fmt.Fprintf(out, "  a transfer must be worth $%s: at least %s\n", Units(usd), strings.Join(least, ", "))
	if len(unpriced) > 0 && usd.Sign() > 0 {
		fmt.Fprintf(out, "  no recent price or none set, so only the fixed minimum counts: %s\n", strings.Join(unpriced, ", "))
	}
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
				parts = append(parts, UnitsOf(amounts[id], tokens[id].Info.Decimals)+" "+tokens[id].Info.Label())
			}
		}
		if len(parts) == 0 {
			parts = []string{"nothing"}
		}
		fmt.Fprintf(out, "  %s, paid to %s, can collect: %s\n", a.name, payee, strings.Join(parts, ", "))
	}
	return nil
}

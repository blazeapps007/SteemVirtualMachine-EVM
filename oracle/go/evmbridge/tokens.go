package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// The operator's side of the token list. A token is <chain id>:<address>, where
// the chain is its home: SteemVM or BNB.

func tokenIDs(m map[uint32]TokenRow) []uint32 {
	ids := make([]uint32, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func closed(t TokenRow) string {
	if t.Open {
		return ""
	}
	return ", CLOSED"
}

func (h *Hub) chainName(id uint64) string { return strconv.FormatUint(id, 10) }

func listTokens(ctx context.Context, h *Hub, out io.Writer) error {
	list, err := h.Listed(ctx)
	if err != nil {
		return err
	}
	for _, id := range tokenIDs(list) {
		t := list[id]
		limit, err := custodyRead[*big.Int](ctx, h, "dailyLimitOf", id)
		if err != nil {
			return err
		}
		limitCap, err := custodyRead[*big.Int](ctx, h, "capOf", id)
		if err != nil {
			return err
		}
		d := t.Info.Decimals
		here, there := plain(t.Info.Symbol), "w"+plain(t.Info.Symbol)
		if t.Info.ChainId == h.RemoteChainID {
			here, there = t.Info.Label(), plain(t.Info.Symbol)
		}
		fmt.Fprintf(out, "%d  %s  %d:%s%s\n   on SteemVM %-8s %s\n   on BNB     %-8s %s\n   cap %s, daily limit %s, minimum %s\n",
			id, t.Info.Label(), t.Info.ChainId, t.Info.Token, closed(t), here, t.SvmToken, there, t.RemoteToken,
			LimitOf(limitCap, d), LimitOf(limit, d), UnitsOf(t.MinAmount, d))
		least, err := h.Minimum(ctx, id)
		if err != nil {
			return err
		}
		if least.Cmp(t.MinAmount) > 0 {
			fmt.Fprintf(out, "   to BNB at least %s now\n", UnitsOf(least, d))
		}
	}
	return nil
}

func parseTokenID(s string) (uint64, common.Address, bool) {
	chain, addr, ok := strings.Cut(s, ":")
	id, err := strconv.ParseUint(chain, 10, 64)
	return id, common.HexToAddress(addr), ok && err == nil && common.IsHexAddress(addr)
}

// findToken finds a listed token by symbol (USDC or bnb.USDC) or <chain id>:<address>.
// Anyone can give a token any symbol, so an ambiguous one is refused.
func findToken(ctx context.Context, h *Hub, s string) (uint32, TokenRow, error) {
	list, err := h.Listed(ctx)
	if err != nil {
		return 0, TokenRow{}, err
	}
	chain, addr, exact := parseTokenID(s)
	var found []uint32
	for id, t := range list {
		if (exact && t.Info.ChainId == chain && t.Info.Token == addr) || (!exact && (strings.EqualFold(t.Info.Symbol, s) || strings.EqualFold(t.Info.Label(), s))) {
			found = append(found, id)
		}
	}
	switch len(found) {
	case 0:
		return 0, TokenRow{}, fmt.Errorf("%q isn't on the token list; see: bridge tokens", s)
	case 1:
		return found[0], list[found[0]], nil
	}
	return 0, TokenRow{}, fmt.Errorf("several listed tokens are called %q; use <chain id>:<token address>", s)
}

func openRemote(ctx context.Context, cfg Config, h *Hub) (*Remote, error) {
	rpcs := cfg.RPCs
	if len(rpcs) == 0 {
		var err error
		if rpcs, err = h.RPCList(ctx); err != nil {
			return nil, err
		}
	}
	remote := NewRemote(h.RemoteChainID, orderOf(cfg.BridgeKey))
	return remote, remote.Load(rpcs)
}

// tokenFacts is what a token contract says about itself.
func tokenFacts(ctx context.Context, c caller, chain uint64, addr common.Address) (Token, error) {
	t := Token{ChainId: chain, Token: addr}
	var err error
	if t.Name, err = read1[string](ctx, c, &tokenABI, addr, nil, "name"); err != nil {
		return t, err
	}
	if t.Symbol, err = read1[string](ctx, c, &tokenABI, addr, nil, "symbol"); err != nil {
		return t, err
	}
	t.Decimals, err = read1[uint8](ctx, c, &tokenABI, addr, nil, "decimals")
	return t, err
}

// inspectToken reads a token on its home chain: SteemVM through the validator's
// own node, BNB through two providers that must agree.
func inspectToken(ctx context.Context, cfg Config, h *Hub, chain uint64, addr common.Address) (Token, error) {
	var t Token
	var err error
	switch chain {
	case h.chainID.Uint64():
		t, err = tokenFacts(ctx, h.c, chain, addr)
	case h.RemoteChainID:
		var remote *Remote
		if remote, err = openRemote(ctx, cfg, h); err != nil {
			return t, err
		}
		t, err = agreeing(ctx, remote, func(ctx context.Context, c *ethclient.Client) (Token, error) {
			return tokenFacts(ctx, c, chain, addr)
		})
	default:
		return t, fmt.Errorf("chain %d is neither SteemVM (%d) nor the other side (%d)", chain, h.chainID, h.RemoteChainID)
	}
	if err != nil {
		return t, fmt.Errorf("%s on chain %d isn't a readable token: %w", addr, chain, err)
	}
	if t.Decimals > 18 || t.Symbol == "" || t.Name == "" {
		return t, fmt.Errorf("%s has %d decimals and symbol %+q: the bridge can't take it", addr, t.Decimals, t.Symbol)
	}
	return t, nil
}

// describeToken records a token on the hub's list, unless the same description
// is there already, and returns its number and hash to vote on.
func describeToken(ctx context.Context, cfg Config, h *Hub, args []string) (uint32, common.Hash, error) {
	chain, addr, ok := parseTokenID(args[0] + ":" + args[1])
	if !ok {
		return 0, common.Hash{}, fmt.Errorf("%s %s isn't a chain id and a token address", args[0], args[1])
	}
	list, err := h.Listed(ctx)
	if err != nil {
		return 0, common.Hash{}, err
	}
	for _, t := range list {
		if t.Info.ChainId == chain && t.Info.Token == addr {
			return 0, common.Hash{}, fmt.Errorf("%s is on the list already", t.Info.Label())
		}
	}
	t, err := inspectToken(ctx, cfg, h, chain, addr)
	if err != nil {
		return 0, common.Hash{}, err
	}
	for i, to := range []**big.Int{&t.Cap, &t.DailyLimit, &t.MinAmount} {
		parse := ParseLimitOf
		if i == 2 {
			parse = ParseUnitsOf
		}
		if *to, err = parse(args[2+i], t.Decimals); err != nil {
			return 0, common.Hash{}, err
		}
	}
	hash := TokenHash(t)
	find := func() (uint32, bool, error) {
		n, err := tokensRead[*big.Int](ctx, h, "count")
		if err != nil {
			return 0, false, err
		}
		for i := n.Int64() - 1; i >= 0 && i >= n.Int64()-200; i-- {
			id := uint32(i) //nolint:gosec // the contract's ids are uint32
			can, err := tokensRead[bool](ctx, h, "canList", bigU(uint64(id)), [32]byte(hash))
			if err != nil || can {
				return id, can, err
			}
		}
		return 0, false, nil
	}
	if id, ok, err := find(); ok || err != nil {
		return id, hash, err
	}
	if err := h.Send(ctx, &tokensABI, h.Tokens, "describe", t); err != nil {
		return 0, hash, err
	}
	id, ok, err := find()
	if err == nil && !ok {
		err = errors.New("the description isn't on the list")
	}
	return id, hash, err
}

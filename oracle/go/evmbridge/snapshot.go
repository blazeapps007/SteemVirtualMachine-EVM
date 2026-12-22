package evmbridge

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

const pageSize = 50

var errDisagree = errors.New("RPC providers disagree")

// carriedAction is what the BNB contract remembers of an action it accepted.
type carriedAction struct {
	Nonce   uint64
	Relayer common.Address
	Block   uint64
	Hash    common.Hash
}

// remoteState is one provider's view of the BNB contract.
type remoteState struct {
	Finalized  uint64
	SetNonce   uint64
	SetBlock   uint64
	SetHash    common.Hash
	SetCarrier common.Address
	Paused     bool
	MigratedTo common.Address
	Previous   common.Address
	Supply     [assetCount]*big.Int
	Returns    []Return
	Deliveries []Delivery
	Actions    []carriedAction
}

type cursors struct {
	Return   uint64 // next return number to read (from 1)
	Delivery uint64 // next delivery position to read (from 0)
}

// readRemote reads stored records with plain calls: most free BNB RPCs refuse
// log queries. The finalized height is read FIRST, so a record at or below it
// was written in a block that can't be undone.
func readRemote(ctx context.Context, c *ethclient.Client, minter common.Address, cur cursors, actions []uint64) (*remoteState, error) {
	var s remoteState
	var err error
	if s.Finalized, err = finalized(ctx, c); err != nil {
		return nil, err
	}
	get := func(dst any, method string, args ...any) {
		if err != nil {
			return
		}
		switch d := dst.(type) {
		case *uint64:
			*d, err = read1[uint64](ctx, c, &minterABI, minter, nil, method, args...)
		case *bool:
			*d, err = read1[bool](ctx, c, &minterABI, minter, nil, method, args...)
		case *common.Address:
			*d, err = read1[common.Address](ctx, c, &minterABI, minter, nil, method, args...)
		case *common.Hash:
			var b [32]byte
			b, err = read1[[32]byte](ctx, c, &minterABI, minter, nil, method, args...)
			*d = b
		case *[]Return:
			*d, err = read1[[]Return](ctx, c, &minterABI, minter, nil, method, args...)
		case *[]Delivery:
			*d, err = read1[[]Delivery](ctx, c, &minterABI, minter, nil, method, args...)
		}
	}
	get(&s.SetNonce, "setNonce")
	get(&s.SetBlock, "setBlock")
	get(&s.SetHash, "setHash")
	get(&s.SetCarrier, "setCarrier")
	get(&s.Paused, "paused")
	get(&s.MigratedTo, "migratedTo")
	get(&s.Previous, "previous")
	get(&s.Returns, "returnsFrom", bigU(cur.Return), big.NewInt(pageSize))
	get(&s.Deliveries, "deliveriesFrom", bigU(cur.Delivery), big.NewInt(pageSize))
	for a := range uint8(assetCount) {
		var token common.Address
		get(&token, "tokenOf", a)
		if err != nil {
			return nil, err
		}
		if s.Supply[a], err = read1[*big.Int](ctx, c, &tokenABI, token, nil, "totalSupply"); err != nil {
			return nil, err
		}
	}
	for _, n := range actions {
		if err != nil {
			return nil, err
		}
		var out []any
		if out, err = read(ctx, c, &minterABI, minter, nil, "carried", bigU(n)); err != nil {
			return nil, err
		}
		if r := out[0].(common.Address); r != (common.Address{}) {
			s.Actions = append(s.Actions, carriedAction{n, r, out[1].(uint64), out[2].([32]byte)})
		}
	}
	return &s, err
}

// agreed is what two providers both reported.
type agreed struct {
	Returns    []Return
	Deliveries []Delivery
	Actions    []carriedAction
	// Set is nil unless two providers agree on it in a finalized block.
	Set *remoteState
	// Latest deliveries, finalized or not, that two providers agree on. Used only
	// to notice trouble early.
	Recent []Delivery
	States []*remoteState
}

// snapshot reads two providers and keeps what both say. If they contradict each
// other on a finalized record it asks a third, and takes the majority.
func (r *Remote) snapshot(ctx context.Context, minter common.Address, cur cursors, actions []uint64) (*agreed, []string, error) {
	for _, n := range []int{2, 3} {
		states, names, err := onN(ctx, r, n, func(ctx context.Context, c *ethclient.Client) (*remoteState, error) {
			return readRemote(ctx, c, minter, cur, actions)
		})
		if err != nil {
			return nil, names, err
		}
		if a, ok := combine(states); ok {
			return a, names, nil
		} else if n == 3 {
			return nil, names, errDisagree
		}
	}
	return nil, nil, errDisagree
}

func combine(states []*remoteState) (*agreed, bool) {
	a := &agreed{States: states}
	var rets [][]Return
	var dels, recent [][]Delivery
	var sets []*remoteState
	acts := map[uint64][]carriedAction{}
	for _, s := range states {
		rets = append(rets, until(s.Returns, func(r Return) bool { return r.BlockNumber <= s.Finalized }))
		dels = append(dels, until(s.Deliveries, func(d Delivery) bool { return d.BlockNumber <= s.Finalized }))
		recent = append(recent, s.Deliveries)
		if s.SetBlock <= s.Finalized {
			sets = append(sets, s)
		}
		for _, x := range s.Actions {
			if x.Block <= s.Finalized {
				acts[x.Nonce] = append(acts[x.Nonce], x)
			}
		}
	}
	var ok1, ok2 bool
	a.Returns, ok1 = majority(rets)
	a.Deliveries, ok2 = majority(dels)
	if !ok1 || !ok2 {
		return nil, false
	}
	a.Recent, _ = majority(recent)
	for _, list := range acts {
		x, found, clash := pick(list)
		if clash {
			return nil, false
		}
		if found {
			a.Actions = append(a.Actions, x)
		}
	}
	type setKey struct {
		N uint64
		H common.Hash
		C common.Address
	}
	keys := make([]setKey, len(sets))
	for i, s := range sets {
		keys[i] = setKey{s.SetNonce, s.SetHash, s.SetCarrier}
	}
	if k, found, _ := pick(keys); found { // different nonces only mean one node is behind
		for _, s := range sets {
			if (setKey{s.SetNonce, s.SetHash, s.SetCarrier}) == k {
				a.Set = s
			}
		}
	}
	return a, true
}

func until[T any](list []T, ok func(T) bool) []T {
	for i, x := range list {
		if !ok(x) {
			return list[:i]
		}
	}
	return list
}

// majority keeps the leading entries at least two lists agree on. It reports
// false if two lists have the same position but no two agree on it.
func majority[T any](lists [][]T) ([]T, bool) {
	var out []T
	for i := 0; ; i++ {
		var at []T
		for _, l := range lists {
			if i < len(l) {
				at = append(at, l[i])
			}
		}
		x, found, clash := pick(at)
		if clash {
			return nil, false
		}
		if !found {
			return out, true
		}
		out = append(out, x)
	}
}

// pick returns a value at least two entries share; clash means there were at
// least two entries and none matched.
func pick[T any](list []T) (v T, found, clash bool) {
	seen := map[string]int{}
	for _, x := range list {
		b, err := json.Marshal(x)
		if err != nil {
			return v, false, true
		}
		if seen[string(b)]++; seen[string(b)] == 2 {
			return x, true, false
		}
	}
	return v, false, len(list) >= 2
}

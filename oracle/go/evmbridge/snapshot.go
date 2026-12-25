package evmbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

const pageSize = 50

var errDisagree = errors.New("RPC providers disagree")

// carriedAction is what the BNB contract remembers of an action it accepted.
type carriedAction struct {
	Nonce     uint64
	Messenger common.Address
	Block     uint64
	Hash      common.Hash
}

// remoteState is one provider's view of the BNB contract.
type remoteState struct {
	Finalized  uint64
	SetNonce   uint64
	SetBlock   uint64
	SetHash    common.Hash
	SetCarrier common.Address
	Next       nextSet
	Paused     bool
	LastPause  uint64
	Upgrade    nextUpgrade
	Assets     []assetState
	Returns    []Return
	Deliveries []Delivery
	Actions    []carriedAction

	Recent []Delivery // only used to compare two readings
}

// nextSet is a validator set BNB accepted that waits to take effect.
type nextSet struct {
	Hash    [32]byte
	Nonce   uint64
	ReadyAt uint64 // 0 = nothing waits
	Carrier common.Address
	Level   uint8 // how much weight signed it
}

// nextUpgrade is new code BNB accepted that waits to take effect.
type nextUpgrade struct {
	Nonce   uint64
	Target  common.Address
	Code    common.Address
	ReadyAt uint64 // 0 = nothing waits
}

// asset is what BNB reported about one token; nil if it doesn't list it.
func (s *remoteState) asset(id uint32) *assetState {
	for i := range s.Assets {
		if s.Assets[i].Asset == id {
			return &s.Assets[i]
		}
	}
	return nil
}

type cursors struct {
	Return   uint64 // next return number to read (from 1)
	Delivery uint64 // next delivery position to read (from 0)
}

// minterSnapshot is BridgeMinter.Snapshot.
type minterSnapshot struct {
	SetNonce    uint64
	SetBlock    uint64
	SetCarrier  common.Address
	SetHash     [32]byte
	NextSet     nextSet
	Paused      bool
	PausedAt    uint64
	LastPause   *big.Int
	NextUpgrade minterUpgrade
	Assets      []assetState
	Returned    []Return
	Deliveries  []Delivery
	Actions     []struct {
		Nonce       *big.Int
		Messenger   common.Address
		BlockNumber uint64
		ActionHash  [32]byte
	}
}

// minterUpgrade is BridgeMinter.NextUpgrade.
type minterUpgrade struct {
	Nonce   *big.Int
	Target  common.Address
	ReadyAt uint64
	Code    common.Address
}

// readRemote reads stored records with two plain calls: most free BNB RPCs
// refuse log queries and limit how often they may be asked. The finalized height is read FIRST, so a record at or below it
// was written in a block that can't be undone.
func readRemote(ctx context.Context, c *ethclient.Client, minter common.Address, cur cursors, actions []uint64) (*remoteState, error) {
	var s remoteState
	err := fresh(ctx, c)
	if err != nil {
		return nil, err
	}
	if s.Finalized, err = finalized(ctx, c); err != nil {
		return nil, err
	}
	nonces := make([]*big.Int, len(actions))
	for i, n := range actions {
		nonces[i] = bigU(n)
	}
	v, err := read1[minterSnapshot](ctx, c, &minterABI, minter, nil, "snapshot",
		bigU(cur.Return), bigU(cur.Delivery), big.NewInt(pageSize), nonces)
	if err != nil {
		return nil, err
	}
	s.SetNonce, s.SetBlock, s.SetHash, s.SetCarrier = v.SetNonce, v.SetBlock, v.SetHash, v.SetCarrier
	s.Next, s.Paused, s.LastPause = v.NextSet, v.Paused, v.LastPause.Uint64()
	u := v.NextUpgrade
	s.Upgrade = nextUpgrade{u.Nonce.Uint64(), u.Target, u.Code, u.ReadyAt}
	s.Assets = v.Assets
	s.Returns, s.Deliveries = v.Returned, v.Deliveries
	for _, x := range v.Actions {
		if x.Messenger != (common.Address{}) && x.Nonce.IsUint64() && slices.Contains(actions, x.Nonce.Uint64()) {
			s.Actions = append(s.Actions, carriedAction{x.Nonce.Uint64(), x.Messenger, x.BlockNumber, x.ActionHash})
		}
	}
	return &s, nil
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

// snapshot reads two providers and keeps what both say. If they differ in anything,
// it asks the others too and keeps what two of them say: one that's behind or lies must
// not be able to hide what the rest shows.
func (r *Remote) snapshot(ctx context.Context, minter common.Address, cur cursors, actions []uint64) (*agreed, []string, error) {
	states, names, err := ask(ctx, r, 2, 2, settled, func(ctx context.Context, c *ethclient.Client) (*remoteState, error) {
		return readRemote(ctx, c, minter, cur, actions)
	})
	if err != nil {
		return nil, names, err
	}
	if a, ok := combine(states); ok {
		return a, names, nil
	}
	return nil, names, errDisagree
}

// settled reports whether two readings are enough: they say the same. With three it's
// enough that two of them agree on the contract's state and on every record.
func settled(states []*remoteState) bool {
	if len(states) == 2 {
		_, found, _ := pick([]remoteState{states[0].comparable(), states[1].comparable()})
		return found
	}
	a, ok := combine(states)
	return ok && a.view() != nil
}

// comparable is the state without the height, which differs all the time, but with
// what counts as final at that height.
func (s *remoteState) comparable() remoteState {
	x := *s
	x.Finalized = 0
	x.Returns, x.Deliveries = s.finalReturns(), s.finalDeliveries()
	x.Actions = slices.DeleteFunc(slices.Clone(s.Actions), func(a carriedAction) bool { return a.Block > s.Finalized })
	slices.SortFunc(x.Actions, func(a, b carriedAction) int { return cmp.Compare(a.Nonce, b.Nonce) })
	x.Recent = s.Deliveries
	if s.SetBlock > s.Finalized {
		x.SetBlock = 0
	}
	return x
}

func (s *remoteState) finalReturns() []Return {
	return until(s.Returns, func(r Return) bool { return r.BlockNumber <= s.Finalized })
}

func (s *remoteState) finalDeliveries() []Delivery {
	return until(s.Deliveries, func(d Delivery) bool { return d.BlockNumber <= s.Finalized })
}

func combine(states []*remoteState) (*agreed, bool) {
	a := &agreed{States: states}
	var rets [][]Return
	var dels, recent [][]Delivery
	var sets []*remoteState
	acts := map[uint64][]carriedAction{}
	for _, s := range states {
		rets = append(rets, s.finalReturns())
		dels = append(dels, s.finalDeliveries())
		recent = append(recent, s.Deliveries)
		if s.SetBlock <= s.Finalized {
			sets = append(sets, s)
		}
		said := map[uint64]bool{} // one opinion per provider, however often it repeats itself
		for _, x := range s.Actions {
			if x.Block <= s.Finalized && !said[x.Nonce] {
				said[x.Nonce] = true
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

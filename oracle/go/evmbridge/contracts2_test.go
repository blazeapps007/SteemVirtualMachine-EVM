package evmbridge

import (
	"bytes"
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// How the oracle follows the contracts as they are since the second internal audit.

func plainLoop(r *Runner) *messengerLoop {
	return &messengerLoop{Runner: r, ctx: context.Background(), v: r.view, items: map[string]*messengerItem{}, wait: map[string]backoff{},
		messengers: map[common.Address]MessengerInfo{}, queue: map[string]queueEntry{}}
}

// H-7: a pending set nobody signs is replaced after an hour, not after a day, by anyone but
// the operator who started it.
func TestUnsignedSetIsReplaced(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	f.estimate = 200_000
	created := ago(2 * time.Hour)
	r.view.Pending = SetData{Nonce: 2, CreatedAt: created, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	sig, err := SignDigest(r.hub.key, Digest(r.view.Domain, HashSet(r.view.Pending.set())))
	require.NoError(t, err)
	signed, starter, barred := false, addr(77), new(big.Int)
	f.view(hubABI, "signaturesOf", func([]any) []any {
		if signed {
			return []any{[]common.Address{r.hub.Self}, []Sig{sig}, uint64(0)}
		}
		return []any{[]common.Address{}, []Sig{}, uint64(0)}
	})
	f.view(setsABI, "starter", func([]any) []any { return []any{starter} })
	f.view(setsABI, "barredUntil", func([]any) []any { return []any{barred} })
	f.constant(setsABI, "updateNeeded", true)
	f.constant(setsABI, "lastChange", new(big.Int).SetUint64(created))
	f.constant(hubABI, "setInterval", big.NewInt(86_400))
	try := func() int {
		f.sent = nil
		l := plainLoop(r)
		l.setSince = time.Now().Add(-3 * time.Hour)
		l.cfg.Turn = 1000 * time.Hour // this validator's, alone in the set
		require.NoError(t, l.startSetUpdate(messengerView{}))
		return len(f.sent)
	}
	require.Equal(t, 1, try())
	signed = true
	all := r.view.Active
	for weight, enough := range map[uint16]bool{SlowSet - 1: false, SlowSet: true} {
		r.view.Active.Signers, r.view.Active.Weights = []common.Address{r.hub.Self, addr(5)}, []uint16{weight, TotalWeight - weight}
		from, err := plainLoop(r).unsignedSet()
		require.NoError(t, err)
		require.Equal(t, enough, from.IsZero(), "two thirds signed: it's on its way")
	}
	r.view.Active = all
	signed, starter = false, r.operator
	require.Zero(t, try(), "its starter waits a day")
	starter, barred = addr(77), new(big.Int).SetUint64(ago(-time.Hour))
	require.Zero(t, try(), "it started one like that before")
	barred = new(big.Int)
	r.view.Pending.CreatedAt = ago(30 * time.Minute)
	f.constant(setsABI, "lastChange", new(big.Int).SetUint64(r.view.Pending.CreatedAt))
	require.Zero(t, try(), "the others get an hour to sign")
	r.view.Pending = SetData{}
	require.Zero(t, try(), "nothing is pending")
}

// H-7: a validator whose first key was registered in the block of the update is listed
// under its own address there.
func TestSetWithAKeyFromItsOwnBlock(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	op, key, foreign := addr(20), addr(21), addr(22)
	f.constant(setsABI, "stakesNow", []common.Address{op}, []*big.Int{big.NewInt(1)})
	f.constant(setsABI, "keyOf", key)
	f.view(setsABI, "operatorOfKey", func(in []any) []any {
		if in[0].(common.Address) == key {
			return []any{op}
		}
		return []any{common.Address{}}
	})
	for listed, want := range map[common.Address]common.Address{key: key, op: op, placeholder(op): placeholder(op), foreign: key} {
		s := SetData{Signers: []common.Address{listed}, Weights: []uint16{TotalWeight}, Operators: []common.Address{op}}
		got, err := r.hub.StakesAt(context.Background(), nil, s)
		require.NoError(t, err)
		require.Equal(t, want, got[0].Signer)
	}
}

// L-19: the hub's fee at most doubles per hour, so an oracle reports again until it's there.
func TestFeeClimbs(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	fee, was, since := big.NewInt(200), big.NewInt(100), ago(2*time.Hour)
	f.view(feesABI, "messengerFee", func([]any) []any { return []any{fee} })
	f.view(feesABI, "hourFee", func([]any) []any { return []any{was} })
	f.view(feesABI, "hourStart", func([]any) []any { return []any{since} })
	held := func() bool {
		h, err := (&feeLoop{Runner: r, ctx: context.Background()}).heldDown()
		require.NoError(t, err)
		return h
	}
	require.True(t, held())
	since = ago(time.Minute)
	require.False(t, held(), "not in the same hour")
	since, fee = ago(2*time.Hour), big.NewInt(199)
	require.False(t, held(), "it's where the reports are")
	fee, was = new(big.Int), new(big.Int)
	require.False(t, held(), "there was no fee")
}

// L-18, L-46: a vote that passed and that BNB will never take can be proposed again.
func TestStuckVoteIsReplaced(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	a := Action{Kind: KindUpgradeRemote, Target: addr(9), CreatedAt: ago(30 * time.Hour), PassedAt: ago(23 * time.Hour), Value: big.NewInt(5)}
	f.view(votesABI, "action", func([]any) []any { return []any{a} })
	f.constant(votesABI, "isOpen", true)
	open := func() uint64 {
		n, _, err := openVote(context.Background(), r.hub, 1, a.Kind, a.Target, a.Value)
		require.NoError(t, err)
		return n
	}
	require.EqualValues(t, 1, open())
	a.PassedAt = ago(25 * time.Hour)
	require.Zero(t, open())
	a.Kind = KindSetCap
	require.EqualValues(t, 1, open(), "others take effect on SteemVM")
}

// The first unpause names no pause. It opens SteemVM's side and has nothing to do on BNB.
func TestOpeningVote(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	a := Action{Kind: KindUnpause, CreatedAt: ago(time.Hour), PassedAt: ago(time.Minute), Value: new(big.Int)}
	require.False(t, finished(a))
	l := plainLoop(r)
	l.cfg.Messenger = true
	jobs, err := l.jobs(MessengerInfo{Status: messengerListed}, messengerView{actions: map[uint64]Action{1: a}}, false)
	require.NoError(t, err)
	require.Empty(t, jobs)
	a.Applied = true
	require.True(t, finished(a))
	a.Value = big.NewInt(1)
	require.False(t, finished(a), "one that lifts a pause has to get to BNB")
}

// M-16: BNB takes the upgrade of one contract after the other.
func TestOneRemoteUpgradeAtATime(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	vault := addr(30)
	require.NotEqual(t, actionGroup(KindUpgradeRemote, addr(9)), actionGroup(KindUpgradeRemote, vault))
	s := messengerView{actions: map[uint64]Action{1: {Kind: KindUpgradeRemote, Target: vault, CreatedAt: ago(time.Hour), PassedAt: ago(time.Minute), Value: big.NewInt(5)}}}
	count := func() int {
		l := plainLoop(r)
		l.cfg.Messenger = true
		jobs, err := l.jobs(MessengerInfo{Status: messengerListed}, s, false)
		require.NoError(t, err)
		return len(jobs)
	}
	require.Equal(t, 1, count())
	later := ago(-time.Hour)
	s.bnbOf, s.bnb = r.view.Minter, &bnbView{SetHash: r.view.ActiveHash, Upgrade: nextUpgrade{Target: r.view.Minter, ReadyAt: later}}
	require.Zero(t, count())
	s.bnb.Upgrade.Target = vault
	require.Equal(t, 1, count(), "a newer one for the same contract takes its place")
}

// L-23: an unpause is also carried while BNB runs, if a pause it lifts could still get there.
func TestUnpauseOvertakesItsPause(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	pause := func(d time.Duration) *big.Int { return bigU(Action{CreatedAt: ago(d)}.nonce(1)) }
	paused, lifted, last := false, new(big.Int), new(big.Int)
	f.constant(minterABI, "carried", common.Address{}, uint64(0), [32]byte{})
	f.constant(minterABI, "lastNonce", new(big.Int))
	f.view(minterABI, "paused", func([]any) []any { return []any{paused} })
	f.view(minterABI, "lifted", func([]any) []any { return []any{lifted} })
	f.view(minterABI, "lastPause", func([]any) []any { return []any{last} })
	needed := func(value *big.Int) bool {
		j := plainLoop(r).actionJob(2, Action{Kind: KindUnpause, CreatedAt: ago(time.Minute), PassedAt: ago(time.Second), Value: value}, false)
		ok, _, err := j.needed(context.Background(), r.hub.c)
		require.NoError(t, err)
		return ok
	}
	fresh, old := pause(time.Hour), pause(49*time.Hour)
	require.True(t, needed(fresh))
	require.False(t, needed(old), "BNB refuses that pause by now")
	lifted = fresh
	require.False(t, needed(fresh))
	paused, lifted, last = true, new(big.Int), old
	require.True(t, needed(old), "BNB is paused")
	last = fresh
	require.False(t, needed(old), "a newer pause")
}

// M-21: with an empty bridge key, the operator address proposes the pause too.
func TestEmptiedBridgeKeyStillProposes(t *testing.T) {
	h, url := newHooked(t)
	r := testRunner(t, url)
	svmSide(t, r, h.fakeNode)
	h.estimate, h.balance = 200_000, new(big.Int).Sub(voteBalance, big.NewInt(1))
	proposed := false
	h.view(votesABI, "count", func([]any) []any {
		proposed = true
		return []any{big.NewInt(1)}
	})
	h.view(votesABI, "action", func([]any) []any {
		return []any{Action{Kind: KindPause, CreatedAt: ago(0), Value: new(big.Int)}}
	})
	h.constant(votesABI, "isOpen", true)
	require.NoError(t, r.votePause(context.Background()))
	require.True(t, proposed)
	require.Len(t, h.sent, 2)
	for i, m := range [][]byte{votesABI.Methods["propose"].ID, hubABI.Methods["signAction"].ID} {
		require.True(t, bytes.HasPrefix(h.sent[i].Data(), m))
		from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), h.sent[i])
		require.NoError(t, err)
		require.Equal(t, crypto.PubkeyToAddress(r.cfg.OperatorKey.PublicKey), from)
	}
}

package evmbridge

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// H-5, M-15, L-24 and L-47 of the audit of 24 December 2026: two thirds may replace the
// validators on BNB after 28 days, and a set signed by 90% survives a pause.

func TestSetLevels(t *testing.T) {
	for weight, want := range map[int]uint8{0: 0, 6666: 0, 6667: setSlow, 7499: setSlow, 7500: setNormal, 8999: setNormal, 9000: setStrong, 10000: setStrong} {
		require.Equal(t, want, setLevel(weight), weight)
	}
	for _, interval := range []time.Duration{12 * time.Hour, 24 * time.Hour} { // the least on a main chain, and what's planned
		require.Equal(t, unix(500), carrySetFrom(setStrong, 100, 500, interval))
		require.Equal(t, unix(500).Add(10*time.Minute), carrySetFrom(setNormal, 100, 500, interval), "the others get a little time to sign too")
		require.Equal(t, unix(100).Add(time.Hour), carrySetFrom(setSlow, 100, 0, interval))
	}
	// A test chain: before a messenger may start the next set, or none ever gets to BNB.
	const short = 10 * time.Minute
	require.Equal(t, unix(100).Add(short/2), carrySetFrom(setSlow, 100, 0, short))
	require.Equal(t, unix(100).Add(short/4), carrySetFrom(setNormal, 100, 100, short))
	now := time.Now()
	made := func(ago time.Duration) uint64 { return uint64(now.Add(-ago).Unix())<<32 | 7 } //nolint:gosec // test
	require.False(t, tooOldSet(made(13*24*time.Hour), now))
	require.True(t, tooOldSet(made(14*24*time.Hour), now))
}

func TestReplacesSet(t *testing.T) {
	a, b := common.Hash{1}, common.Hash{2}
	waits := func(h common.Hash, nonce uint64, level uint8) nextSet {
		return nextSet{Hash: h, Nonce: nonce, ReadyAt: 1, Level: level}
	}
	for _, c := range []struct {
		name         string
		q            nextSet
		level        uint8
		keep, paused bool
		want         bool
	}{
		{"nothing waits", nextSet{}, setSlow, false, false, true},
		{"the same with a shorter wait", waits(b, 5, setSlow), setNormal, true, false, true},
		{"the same again", waits(b, 5, setSlow), setSlow, true, false, false},
		{"the same, and nobody pauses", waits(b, 5, setNormal), setStrong, true, false, false},
		{"the same during a pause", waits(b, 5, setNormal), setStrong, true, true, true},
		{"the same, already the strongest", waits(b, 5, setStrong), setStrong, true, true, false},
		{"a slow one", waits(a, 4, setSlow), setNormal, true, false, true},
		{"slow for slow", waits(a, 4, setSlow), setSlow, false, true, false},
		{"one that's fine", waits(a, 4, setNormal), setStrong, true, false, false},
		{"a thief's", waits(a, 4, setNormal), setStrong, false, false, true},
		{"a thief's, without 90%", waits(a, 4, setNormal), setNormal, false, true, false},
		{"a thief's with 90%", waits(a, 4, setStrong), setStrong, false, true, true},
		{"a newer one with 90%", waits(a, 6, setStrong), setStrong, false, true, false},
	} {
		require.Equal(t, c.want, replacesSet(c.q, b, 5, c.level, c.keep, c.paused), c.name)
	}
}

func TestKeepsSet(t *testing.T) {
	set := func(nonce uint64, a, b common.Address, x uint16) SetData {
		return SetData{Nonce: nonce, Signers: []common.Address{a, b}, Weights: []uint16{x, TotalWeight - x}}
	}
	old, moved := set(1, addr(1), addr(2), 5000), set(2, addr(1), addr(2), 5000+WeightTolerance)
	require.False(t, keepsSet(SetData{}, moved, false), "SteemVM never made it")
	require.True(t, keepsSet(old, set(2, addr(1), addr(3), 5000), false), "not paused: it goes first")
	require.True(t, keepsSet(old, moved, true), "nearly the same: no reason to start its wait again")
	require.False(t, keepsSet(old, set(2, addr(1), addr(2), 5001+WeightTolerance), true))
	require.False(t, keepsSet(old, set(2, addr(1), addr(3), 5000), true), "a key was replaced")
	require.False(t, keepsSet(old, SetData{Nonce: 2, Signers: []common.Address{addr(1)}, Weights: []uint16{TotalWeight}}, true))
}

func TestSetOnItsWay(t *testing.T) {
	known := func(h common.Hash) (bool, error) { return h == common.Hash{1} || h == common.Hash{2}, nil }
	v := &View{ActiveHash: common.Hash{1}}
	is := func(active, next byte, level uint8) bool {
		b := &bnbView{SetHash: common.Hash{active}}
		if next != 0 {
			b.Next = nextSet{Hash: common.Hash{next}, ReadyAt: 1, Level: level}
		}
		on, err := setOnItsWay(v, b, known)
		require.NoError(t, err)
		return on
	}
	require.False(t, is(1, 0, 0))
	require.True(t, is(2, 0, 0), "in effect, not confirmed yet")
	require.True(t, is(1, 2, setNormal))
	require.True(t, is(1, 2, setStrong))
	require.False(t, is(1, 2, setSlow), "28 days are too long to wait for")
	require.False(t, is(1, 9, setNormal), "a thief's doesn't hold ours up")
	v.Paused = true
	require.False(t, is(1, 2, setNormal), "its keys may be stolen")
}

// The messenger carries what the weight on BNB allows, with every signature that counts.
func TestSetJob(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	other, err := crypto.GenerateKey()
	require.NoError(t, err)
	who := []common.Address{r.hub.Self, crypto.PubkeyToAddress(other.PublicKey)}
	var weight uint16
	pend := func(age time.Duration) {
		at := ago(age)
		l.v.Pending = SetData{Nonce: at<<32 | 2, CreatedAt: at, Signers: []common.Address{addr(3)}, Weights: []uint16{TotalWeight}}
		l.v.PendingHash = SetHash(l.v.Pending.set())
	}
	l.v.Active = SetData{Nonce: ago(time.Hour*99)<<32 | 1}
	f.constant(hubABI, "setInterval", big.NewInt(86_400))
	reached := uint64(0)
	f.view(hubABI, "signaturesOf", func([]any) []any {
		d := Digest(l.v.Domain, HashSet(l.v.Pending.set()))
		a, err := SignDigest(r.hub.key, d)
		require.NoError(t, err)
		return []any{who[:1], []Sig{a}, reached}
	})
	last := func(set SetData) SetData { return set } // what this messenger last saw on BNB
	jobFor := func(w uint16) *job {
		weight = w
		set := SetData{Nonce: ago(time.Hour*99)<<32 | 1, Signers: who, Weights: []uint16{weight, TotalWeight - weight}}
		if who[0].Cmp(who[1]) > 0 {
			set.Signers, set.Weights = []common.Address{who[1], who[0]}, []uint16{TotalWeight - weight, weight}
		}
		l.v.Active, l.set = set, last(set)
		j, err := l.nextSetJob(messengerView{})
		require.NoError(t, err)
		return j
	}
	pend(2 * time.Hour)
	require.Nil(t, jobFor(SlowSet-1))
	require.NotNil(t, jobFor(SlowSet))
	// It looks at BNB only when it sends. Until then it knows nothing after a restart, and old weights later on.
	last = func(SetData) SetData { return SetData{} }
	require.NotNil(t, jobFor(SlowSet), "just started, and nothing else to carry")
	last = func(set SetData) SetData {
		return SetData{Nonce: 1, Signers: set.Signers, Weights: []uint16{TotalWeight / 2, TotalWeight / 2}}
	}
	old := jobFor(SlowSet)
	require.NotNil(t, old)
	require.Contains(t, old.what, "signed by 66%")
	_, err = old.pack()
	require.ErrorIs(t, err, errNoSigs, "BNB really holds a set in which this is too little")
	// A validator left or joined: BNB wants each signature at its signer's place.
	l.set = SetData{Nonce: 1, Signers: []common.Address{{1}, {2}, r.hub.Self}, Weights: []uint16{1, 1, TotalWeight - 2}}
	raw, err := old.pack()
	require.NoError(t, err)
	args, err := minterABI.Methods["updateValidatorSet"].Inputs.Unpack(raw[4:])
	require.NoError(t, err)
	sent := reflect.ValueOf(args[2])
	require.Equal(t, 1, sent.Len())
	require.Equal(t, uint64(2), sent.Index(0).FieldByName("Index").Uint())
	last = func(set SetData) SetData { return set }
	reached = ago(5 * time.Minute)
	require.Nil(t, jobFor(Threshold), "somebody may still sign")
	require.NotNil(t, jobFor(StrongSet))
	reached = ago(11 * time.Minute)
	require.NotNil(t, jobFor(Threshold))
	pend(30 * time.Minute)
	require.Nil(t, jobFor(SlowSet), "the others get an hour")
	// On BNB testnet a messenger may start the next set after 10 minutes. This one has to go before that.
	f.constant(hubABI, "setInterval", big.NewInt(600))
	pend(4 * time.Minute)
	require.Nil(t, jobFor(SlowSet))
	pend(6 * time.Minute)
	require.NotNil(t, jobFor(SlowSet))
	f.constant(hubABI, "setInterval", big.NewInt(86_400))
	pend(14 * 24 * time.Hour)
	require.Nil(t, jobFor(TotalWeight), "BNB would refuse it")
	pend(2 * time.Hour)

	// What waits on BNB decides whether it's needed.
	c, err := ethclient.Dial(url)
	require.NoError(t, err)
	f.constant(setsABI, "getSet", SetData{})
	f.constant(minterABI, "setNonce", uint64(1))
	f.constant(minterABI, "paused", false)
	needed := func(j *job, next nextSet) bool {
		f.constant(minterABI, "nextSet", next.Hash, next.Nonce, next.ReadyAt, next.Carrier, next.Level)
		n, _, err := j.needed(context.Background(), c)
		require.NoError(t, err)
		return n
	}
	thief := nextSet{Hash: [32]byte{0xee}, Nonce: l.v.Pending.Nonce, ReadyAt: 5, Level: setNormal}
	require.True(t, needed(jobFor(Threshold), nextSet{}))
	require.False(t, needed(jobFor(Threshold), thief))
	require.True(t, needed(jobFor(StrongSet), thief))
	data, err := jobFor(StrongSet).pack()
	require.NoError(t, err)
	require.Equal(t, minterABI.Methods["updateValidatorSet"].ID, data[:4])
	f.constant(minterABI, "setNonce", ago(0)<<32|2)
	f.constant(minterABI, "setCarrier", addr(8))
	require.False(t, needed(jobFor(StrongSet), nextSet{}), "BNB has one with this number")
	// One that waits and is ready goes first; a thief's never does.
	bnb := &bnbView{Next: thief}
	j, err := l.nextSetJob(messengerView{bnb: bnb, bnbOf: l.v.Minter})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(j.key, "set "))
	r.hub.sets[common.Hash{0xee}] = SetData{Nonce: 2}
	j, err = l.nextSetJob(messengerView{bnb: bnb, bnbOf: l.v.Minter})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(j.key, "apply set "))
}

// A pause doesn't stop a set that 90% signed, so an alarmed oracle doesn't pause again and
// again because of it.
func TestNoEndlessPausesForAStrongSet(t *testing.T) {
	for level, votes := range map[uint8]int{setSlow: 1, setNormal: 1, setStrong: 0} {
		f, url := newFake(t)
		r := testRunner(t, url)
		f.estimate = 100_000
		f.constant(setsABI, "getSet", SetData{})
		f.constant(votesABI, "count", big.NewInt(1))
		r.view.Active = SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{2500}}
		r.view.Paused, r.view.PauseNonce = true, 7
		known := common.Hash{8}
		r.hub.sets[known] = SetData{Nonce: 1}
		r.openActions[5] = Action{Kind: KindPause, CreatedAt: ago(time.Minute), Value: new(big.Int)}
		r.shareBNB(r.view.Minter, &bnbView{SetHash: known, Paused: true, LastPause: 7, Next: nextSet{Hash: [32]byte{0xee}, ReadyAt: 9, Level: level}})
		require.NoError(t, r.votePause(context.Background()))
		require.Len(t, f.sent, votes, level)
	}
}

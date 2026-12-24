package evmbridge

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func ret(n int64, block uint64) Return {
	return Return{Asset: 0, Sender: addr(n), To: addr(n), BlockNumber: block, Amount: big.NewInt(n)}
}

func state(final uint64, r ...Return) *remoteState { return &remoteState{Finalized: final, Returns: r} }

func TestCombine(t *testing.T) {
	// Only what both providers have in a finalized block counts.
	a, ok := combine([]*remoteState{state(10, ret(1, 9), ret(2, 11)), state(9, ret(1, 9))})
	require.True(t, ok)
	require.Equal(t, []Return{ret(1, 9)}, a.Returns)

	// A provider that's behind doesn't block and isn't a contradiction.
	a, ok = combine([]*remoteState{state(10, ret(1, 9)), state(5)})
	require.True(t, ok)
	require.Empty(t, a.Returns)

	// One provider lies: nothing is accepted from two, the majority of three is.
	lie := ret(1, 9)
	lie.Amount = big.NewInt(1e18)
	_, ok = combine([]*remoteState{state(10, ret(1, 9)), state(10, lie)})
	require.False(t, ok)
	a, ok = combine([]*remoteState{state(10, ret(1, 9)), state(10, lie), state(10, ret(1, 9))})
	require.True(t, ok)
	require.Equal(t, []Return{ret(1, 9)}, a.Returns)
	_, ok = combine([]*remoteState{state(10, ret(1, 9)), state(10, lie), state(10, ret(3, 9))})
	require.False(t, ok)

	// A set counts once two providers have it in a finalized block.
	s := func(final, nonce uint64) *remoteState {
		return &remoteState{Finalized: final, SetNonce: nonce, SetBlock: 8, SetHash: common.Hash{byte(nonce)}}
	}
	a, _ = combine([]*remoteState{s(9, 2), s(7, 2)})
	require.Nil(t, a.Set)
	a, _ = combine([]*remoteState{s(9, 2), s(8, 2)})
	require.Equal(t, uint64(2), a.Set.SetNonce)
	a, ok = combine([]*remoteState{s(9, 2), s(9, 1)})
	require.True(t, ok)
	require.Nil(t, a.Set)
}

func TestTurns(t *testing.T) {
	list := []common.Address{addr(1), addr(2), addr(3)}
	order := rank(list, "x")
	require.ElementsMatch(t, list, order)
	require.Equal(t, order, rank([]common.Address{addr(3), addr(1), addr(2)}, "x"), "same order for everyone")
	start := time.Unix(1000, 0)
	for s, want := range map[int]int{0: 0, 19: 0, 20: 1, 45: 2, 60: 0, 6021: 1} {
		who, left := turn(order, start, start.Add(time.Duration(s)*time.Second), 20*time.Second)
		require.Equal(t, order[want], who, s)
		require.LessOrEqual(t, left, 20*time.Second)
	}
	who, _ := turn(order, start, start.Add(-time.Second), 20*time.Second)
	require.Equal(t, common.Address{}, who)
	require.Equal(t, order[2], rankFirst(list, "x", order[2])[0])
	require.Equal(t, order, rankFirst(list, "x", common.Address{}))
}

func TestUnits(t *testing.T) {
	for s, want := range map[string]string{"1": "1", "0.1": "0.1", "25000.000000000000000001": "25000.000000000000000001", "3.50": "3.5"} {
		v, err := ParseUnits(s)
		require.NoError(t, err)
		require.Equal(t, want, Units(v))
	}
	for _, s := range []string{"", ".5", "-1", "-", "-0", "+1", "1.-", "0x1", "1.0000000000000000001", "x", "1,5"} {
		_, err := ParseUnits(s)
		require.Error(t, err, s)
	}
}

func TestUnitsOf(t *testing.T) {
	v, err := ParseUnitsOf("1234.05", 6)
	require.NoError(t, err)
	require.Equal(t, int64(1234050000), v.Int64())
	require.Equal(t, "1234.05", UnitsOf(v, 6))
	v, err = ParseUnitsOf("7", 0)
	require.NoError(t, err)
	require.Equal(t, "7", UnitsOf(v, 0))
	_, err = ParseUnitsOf("1.0000001", 6)
	require.Error(t, err)
}

func TestTokenNames(t *testing.T) {
	require.Equal(t, uint32(70000), targetAsset(assetTarget(70000)))
	chain, a, ok := parseTokenID("56:0x55d398326f99059fF775485246999027B3197955")
	require.True(t, ok)
	require.Equal(t, uint64(56), chain)
	require.Equal(t, common.HexToAddress("0x55d398326f99059fF775485246999027B3197955"), a)
	for _, s := range []string{"sherpa", "56", "56:sherpa", "x:0x55d398326f99059fF775485246999027B3197955"} {
		_, _, ok := parseTokenID(s)
		require.False(t, ok, s)
	}
}

func TestStore(t *testing.T) {
	dir, hub := t.TempDir(), addr(5)
	st, err := openStore(dir, hub)
	require.NoError(t, err)
	require.NoError(t, st.update(func(s *savedState) { s.Alarm = "why"; s.Withdrawal = 4 }))
	require.NoError(t, st.spend(forTransfers, big.NewInt(60)))
	require.NoError(t, st.spend(forTransfers, big.NewInt(30)))
	require.NoError(t, st.spend(forOthers, big.NewInt(70)))
	st, err = openStore(dir, hub) // a restart keeps the alarm and today's spending
	require.NoError(t, err)
	require.Equal(t, "why", st.alarm())
	require.True(t, st.allowed(forTransfers, big.NewInt(10), big.NewInt(100)))
	require.False(t, st.allowed(forTransfers, big.NewInt(11), big.NewInt(100)))
	require.True(t, st.allowed(forOthers, big.NewInt(30), big.NewInt(100)), "validator sets and votes have their own")
	require.False(t, st.allowed(forOthers, big.NewInt(31), big.NewInt(100)))
	require.True(t, st.allowed(noLimit, big.NewInt(1000), big.NewInt(100)))
	was, err := ClearAlarm(dir, hub)
	require.NoError(t, err)
	require.Equal(t, []string{"why"}, was)
	require.Empty(t, st.alarmNow(), "the running oracle notices, without a restart")
	require.NoError(t, st.update(func(s *savedState) { s.Action = 9 }))
	_, err = ClearAlarm(dir, hub)
	require.ErrorContains(t, err, "no alarm", "and doesn't bring it back")
	st, err = openStore(dir, addr(6)) // another hub starts over
	require.NoError(t, err)
	require.Zero(t, st.s.Withdrawal)

	k1, made, err := BridgeKey("", dir)
	require.NoError(t, err)
	require.True(t, made)
	k2, made, err := BridgeKey("", dir)
	require.NoError(t, err)
	require.False(t, made)
	require.True(t, k1.Equal(k2))
	_, _, err = BridgeKey("0xsecretish", dir)
	require.NotContains(t, err.Error(), "secretish")
}

func TestParseRPCs(t *testing.T) {
	l, err := ParseRPCs("mine=http://10.0.0.2:8545, https://a.publicnode.com,https://b.publicnode.com")
	require.NoError(t, err)
	require.Equal(t, "mine", l[0].Provider)
	require.Equal(t, "publicnode.com", l[1].Provider)
	require.Equal(t, l[1].Provider, l[2].Provider, "one company is one provider")
	_, ok := companyOf("publicnode\u200b")
	require.False(t, ok, "a name that looks like another one")
	x, _ := companyOf("BNB Chain")
	y, _ := companyOf("bnb-chain")
	require.Equal(t, x, y)
	_, err = ParseRPCs("nonsense")
	require.Error(t, err)
	require.Error(t, NewRemote(56, addr(1)).Load(l[1:]), "one provider isn't enough")
}

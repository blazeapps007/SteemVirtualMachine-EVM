package main

import (
	"errors"
	"testing"

	"cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

type fakePrices struct {
	usd map[string]string
	err error
}

func (f fakePrices) FetchUSDPrices([]string) (map[string]math.LegacyDec, error) {
	out := map[string]math.LegacyDec{}
	for k, v := range f.usd {
		out[k] = math.LegacyMustNewDecFromStr(v)
	}
	return out, f.err
}

func TestCoinPrice(t *testing.T) {
	t.Setenv("ORACLE_BRIDGE_COIN_PRICE", "")
	p, err := coinPrice(nil)
	require.NoError(t, err)
	require.Nil(t, p)

	p, err = coinPrice(fakePrices{usd: map[string]string{"BNB": "800", "STEEM": "0.04"}})
	require.NoError(t, err)
	v, err := p()
	require.NoError(t, err)
	require.InDelta(t, 20_000, v, 0.001)

	for _, f := range []fakePrices{{err: errors.New("down")}, {}, {usd: map[string]string{"BNB": "800", "STEEM": "0"}}, {usd: map[string]string{"STEEM": "1"}}} {
		p, err = coinPrice(f)
		require.NoError(t, err)
		_, err = p()
		require.Error(t, err)
	}

	t.Setenv("ORACLE_BRIDGE_COIN_PRICE", "1000")
	p, err = coinPrice(fakePrices{err: errors.New("not asked")})
	require.NoError(t, err)
	v, err = p()
	require.NoError(t, err)
	require.InDelta(t, 1000, v, 0)
	for _, s := range []string{"0", "-1", "x", "NaN", "Inf"} {
		t.Setenv("ORACLE_BRIDGE_COIN_PRICE", s)
		_, err = coinPrice(nil)
		require.Error(t, err, s)
	}
}

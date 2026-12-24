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
	require.Nil(t, coinPrice(nil))
	v, err := coinPrice(fakePrices{usd: map[string]string{"BNB": "800", "STEEM": "0.04"}})()
	require.NoError(t, err)
	require.InDelta(t, 20_000, v, 0.001)
	for _, f := range []fakePrices{{err: errors.New("down")}, {}, {usd: map[string]string{"BNB": "800", "STEEM": "0"}}, {usd: map[string]string{"STEEM": "1"}}} {
		_, err = coinPrice(f)()
		require.Error(t, err)
	}
}

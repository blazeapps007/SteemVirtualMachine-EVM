package evmbridge

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// The BNB price needs no website: Chainlink's on BNB Chain over SteemVM's own.
func TestCoinPriceOnChain(t *testing.T) {
	f, l := testFees(t)
	l.cfg.FixedCoinPrice = 0
	l.remote.chainID = 56
	asked := 0
	l.cfg.CoinPrice = func() (float64, error) { asked++; return 7, nil }
	bnb, steem := big.NewInt(452_00000000), big.NewInt(4e16) // $452 and $0.04
	set := func(bnbAge, steemAge time.Duration) {
		at := func(age time.Duration) *big.Int { return big.NewInt(time.Now().Add(-age).Unix()) }
		f.constant(feedABI, "decimals", uint8(8))
		f.constant(feedABI, "latestRoundData", big.NewInt(1), bnb, new(big.Int), at(bnbAge), big.NewInt(1))
		f.view(priceABI, "getPrice", func(in []any) []any {
			require.Equal(t, "STEEM/USD_External", in[0])
			return []any{steem, new(big.Int), at(steemAge)}
		})
	}
	set(time.Minute, time.Hour)
	p, from, err := l.coinPrice()
	require.NoError(t, err)
	require.InDelta(t, 11_300, p, 0.001)
	require.Equal(t, "on chain", from)
	require.Zero(t, asked, "the website isn't asked")

	for name, bad := range map[string]func(){
		"old BNB price":   func() { set(4*time.Hour, time.Hour) },
		"old STEEM price": func() { set(time.Minute, 25*time.Hour) },
		"no STEEM price":  func() { steem = new(big.Int); set(time.Minute, time.Hour) },
		"no BNB price":    func() { steem, bnb = big.NewInt(4e16), big.NewInt(-1); set(time.Minute, time.Hour) },
		"unknown chain":   func() { bnb = big.NewInt(452_00000000); set(time.Minute, time.Hour); l.remote.chainID = 5 },
	} {
		bad()
		asked = 0
		p, from, err = l.coinPrice()
		require.NoError(t, err, name)
		require.InDelta(t, 7, p, 0, name)
		require.Equal(t, "price source", from, name)
		require.Equal(t, 1, asked, name)
		steem, bnb, l.remote.chainID = big.NewInt(4e16), big.NewInt(452_00000000), 56
	}

	set(4*time.Hour, time.Hour)
	l.cfg.CoinPrice = func() (float64, error) { return 0, errors.New("site is down") }
	_, _, err = l.coinPrice()
	require.ErrorContains(t, err, "4h0m0s old")
	require.ErrorContains(t, err, "site is down")
}

// Providers disagree about the gas price. The fee and the messenger must follow the
// same one, or the messenger pays more than it collects.
func TestOneGasPrice(t *testing.T) {
	_, l := testFees(t)
	var list []RPC
	var nodes []*fakeNode
	for i, price := range []int64{1_000_000_000, 50_000_000, 72_000_000, 100_000_000, 72_000_000} {
		f, url := newFake(t)
		f.gasPrice, f.estimate = price, 200_000
		nodes = append(nodes, f)
		list = append(list, RPC{Provider: string(rune('a' + i)), Url: url, Active: true})
	}
	list = append(list, RPC{Provider: "down", Url: "http://127.0.0.1:1", Active: true})
	require.NoError(t, l.remote.Load(list))
	price, err := l.remote.GasPrice(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(72_000_000), price.Int64())

	m := &messengerLoop{Runner: l.Runner, ctx: context.Background(), last: map[common.Address]lastTx{}}
	sent := func(p purse) *big.Int {
		for _, f := range nodes {
			f.sent = nil
			f.constant(minterABI, "paused", false)
		}
		data, err := minterABI.Pack("paused")
		require.NoError(t, err)
		_, err = m.sendRemote(remoteTx{key: l.cfg.OperatorKey, to: addr(9), data: data, value: new(big.Int), purse: p}, 5*time.Second)
		require.NoError(t, err)
		for _, f := range nodes {
			if len(f.sent) > 0 {
				return f.sent[0].GasPrice()
			}
		}
		t.Fatal("nothing was sent")
		return nil
	}
	require.Equal(t, percent(price, sendPrice), sent(forTransfers))
	fee, err := l.estimate(l.view.Active.Weights)
	require.NoError(t, err)
	paid := new(big.Int).Mul(sent(forTransfers), big.NewInt(gasOfDelivery(l.view.Active.Weights)))
	require.Positive(t, fee.Cmp(paid.Mul(paid, big.NewInt(1000))), "1000 STEEM per coin: the fee covers the gas")
	require.GreaterOrEqual(t, sent(noLimit).Cmp(percent(price, sendPrice)), 0, "a pause never pays less")

	require.NoError(t, l.remote.Load(list[1:3]))
	price, err = l.remote.GasPrice(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(72_000_000), price.Int64(), "the higher of two: too low a price is not mined in time")

	require.NoError(t, l.remote.Load([]RPC{list[0], list[5]}))
	_, err = l.remote.GasPrice(context.Background())
	require.ErrorContains(t, err, "1 of 2")
}

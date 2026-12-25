package evmbridge

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// M-16: only the transaction that created a proxy shows what its deployer made it run.
func TestCheckCreation(t *testing.T) {
	proxy := bytes.Repeat([]byte{0x5b}, 100)
	was, code := proxyCode, publishedCode["votes"]
	t.Cleanup(func() { proxyCode, publishedCode["votes"] = was, code })
	proxyCode.Size, proxyCode.Sha256 = len(proxy), sha256.Sum256(proxy)
	released := common.Hash{7}
	publishedCode["votes"] = released

	h := &Hub{Addr: addr(1), Votes: addr(2), Custody: addr(3), Sets: addr(4), Rpcs: addr(5), Tokens: addr(6), chainID: big.NewInt(81630), RemoteChainID: 56}
	votes := part{"votes", h.Votes, false}
	type args struct {
		at, code, upgrader, gov, custody common.Address
		sum                              common.Hash
		proxy, extra, init               []byte
	}
	check := func(change func(a *args)) (settings, error) {
		a := args{at: h.Votes, code: addr(20), upgrader: h.Addr, gov: govAddress, custody: h.Custody, sum: released, proxy: proxy}
		change(&a)
		if a.init == nil {
			var err error
			a.init, err = votesABI.Pack("init", h.Addr, a.custody, h.Sets, h.Rpcs, h.Tokens, big.NewInt(172_800), big.NewInt(172_800))
			require.NoError(t, err)
		}
		in, err := proxyABI.Pack("", a.code, a.upgrader, a.gov, a.init)
		require.NoError(t, err)
		data := append(append(bytes.Clone(a.proxy), in...), a.extra...)
		return h.checkCreation(votes, addr(8), addr(9), creation{a.at, string(data)}, func(x common.Address) (common.Hash, error) {
			require.Equal(t, a.code, x)
			return a.sum, nil
		})
	}
	s, err := check(func(*args) {})
	require.NoError(t, err)
	require.Equal(t, "172800", readable(s["raiseDelay"]))
	for want, change := range map[string]func(a *args){
		"that transaction created":              func(a *args) { a.at = addr(99) },
		"isn't this release's":                  func(a *args) { a.sum = common.Hash{8} },
		"others than the validators":            func(a *args) { a.upgrader = addr(99) },
		"others than the validators can":        func(a *args) { a.gov = addr(99) },
		"set up with custody":                   func(a *args) { a.custody = addr(99) },
		"wasn't created with this release's":    func(a *args) { a.proxy = append(bytes.Clone(proxy[1:]), 0x5a) },
		"holds more than the arguments":         func(a *args) { a.extra = []byte{1} },
		"calls something else than init":        func(a *args) { a.init = votesABI.Methods["count"].ID },
		"it wasn't created with this release's": func(a *args) { a.proxy = nil },
	} {
		_, err := check(change)
		require.ErrorContains(t, err, want)
	}

	// The minter and the hub can replace their own code, and nobody else on BNB.
	for _, p := range []part{{"minter", addr(8), true}, {"hub", h.Addr, false}} {
		in, err := proxyABI.Pack("", addr(20), addr(66), common.Address{}, []byte{})
		require.NoError(t, err)
		_, err = h.checkCreation(p, addr(8), addr(9), creation{p.addr, string(append(bytes.Clone(proxy), in...))}, nil)
		require.ErrorContains(t, err, "others than the validators")
	}
}

func TestReadableSettings(t *testing.T) {
	var feed [32]byte
	copy(feed[:], "STEEM/USD_External")
	rules := []struct {
		Feed [32]byte
		Rate *big.Int
	}{{feed, maxAmount}}
	got := readable(jsonOf(rules))
	require.Equal(t, `[{"Feed":"STEEM/USD_External","Rate":"none"}]`, got)
	require.Equal(t, "nothing", readable(nil))
	require.True(t, strings.HasPrefix(readable(jsonOf(addr(1))), "0x"))

	// Every contract's init can be read, the hub's struct included.
	for name := range publishedCode {
		m, ok := abiOf(name).Methods["init"]
		require.True(t, ok, name)
		require.NotEmpty(t, m.Inputs)
	}
	c := struct {
		Custody, Sets, Rpcs, Tokens, FeeBook, Votes, Gov common.Address
		RemoteChainId                                    uint64 //nolint:revive,staticcheck // ABI name
		Minter                                           common.Address
		UnpauseDelay, SetInterval, MessengerMinBalance   *big.Int
	}{addr(3), addr(4), addr(5), addr(6), addr(7), addr(2), govAddress, 56, addr(8), big.NewInt(1), big.NewInt(2), big.NewInt(3)}
	in, err := hubABI.Pack("init", c)
	require.NoError(t, err)
	s, err := readInit("hub", in)
	require.NoError(t, err)
	h := &Hub{Addr: addr(1), Votes: addr(2), Custody: addr(3), Sets: addr(4), Rpcs: addr(5), Tokens: addr(6), Fees: addr(7), chainID: big.NewInt(81630), RemoteChainID: 56}
	for k, want := range h.links("hub", addr(8), addr(9)) {
		require.Equal(t, string(jsonOf(want)), string(s[k]), k)
	}
}

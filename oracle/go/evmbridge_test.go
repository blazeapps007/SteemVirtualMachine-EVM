package main

import (
	"errors"
	"strings"
	"testing"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	bridgetypes "steemvm/x/oracle/bridge/types"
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
	for _, f := range []fakePrices{{err: errors.New("down")}, {}, {usd: map[string]string{"BNB": "800", "STEEM": "0"}}, {usd: map[string]string{"STEEM": "1"}},
		{usd: map[string]string{"BNB": "1" + strings.Repeat("0", 70), "STEEM": "0.000000000000000001"}}} { // overflows: an error, no panic
		_, err = coinPrice(f)()
		require.Error(t, err)
	}
}

// A payout to a system account fails after it used up gas, every time.
func TestUnpayable(t *testing.T) {
	never := unpayable()
	for _, name := range []string{authtypes.FeeCollectorName, govtypes.ModuleName, bridgetypes.BlackHoleModuleName} {
		require.True(t, never(common.BytesToAddress(authtypes.NewModuleAddress(name))), name)
	}
	require.False(t, never(common.HexToAddress("0x3d99EEeC9AdffE404d99369507F760291Ff4Aa7B")))
}

// A wrong bridge setting is reported and doesn't stop the price votes.
func TestWrongBridgeSettingDoesntStopTheOracle(t *testing.T) {
	t.Setenv("ORACLE_BRIDGE_ENABLED", "true")
	t.Setenv("ORACLE_BRIDGE_HUB", "nonsense")
	out := make(chan string, 1)
	startBridge(t.Context(), log.NewLogger(line(out)), t.TempDir(), nil)
	require.Contains(t, <-out, "ORACLE_BRIDGE_HUB")
}

type line chan string

func (l line) Write(b []byte) (int, error) {
	select {
	case l <- string(b):
	default:
	}
	return len(b), nil
}

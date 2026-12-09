package app

import (
	"testing"

	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	bridgetypes "steemvm/x/oracle/bridge/types"
)

// The public burn address is 0x…dEaD, and it must stay payable: not blocked in
// x/bank (Cosmos sends) and not a module account (cosmos/evm refuses to credit
// those from the EVM).
func TestBurnAddressIsPayable(t *testing.T) {
	a := realTestApp()
	ctx, _ := a.NewContextLegacy(true, cmtproto.Header{Height: 1}).CacheContext()

	require.Equal(t, common.HexToAddress("0x000000000000000000000000000000000000dEaD").Bytes(), bridgetypes.BurnAddress.Bytes())
	require.Equal(t, "steem1qqqqqqqqqqqqqqqqqqqqqqqqqqqqph4drjc8dh", bridgetypes.BurnAddress.String())
	require.False(t, a.BankKeeper.BlockedAddr(bridgetypes.BurnAddress), "burn address must not be blocked in x/bank")
	require.False(t, BlockedAddresses()[bridgetypes.BurnAddress.String()], "burn address must not be in BlockedAddresses()")
	for name := range GetMaccPerms() {
		require.NotEqual(t, authtypes.NewModuleAddress(name).String(), bridgetypes.BurnAddress.String(), "burn address collides with module %q", name)
	}
	if acct := a.AuthKeeper.GetAccount(ctx, bridgetypes.BurnAddress); acct != nil {
		_, isModule := acct.(sdk.ModuleAccountI)
		require.False(t, isModule)
	}
}

// Whatever lands at 0x…dEaD is burned by the next EndBlock sweep, in every denom,
// together with the black hole's own balance.
func TestSweepBlackHoleBurnsBurnAddress(t *testing.T) {
	a := realTestApp()
	ctx, _ := a.NewContextLegacy(true, cmtproto.Header{Height: 1}).CacheContext()
	ctx = ctx.WithEventManager(sdk.NewEventManager())

	steem := math.NewIntWithDecimal(5, 18)
	sbd := math.NewIntWithDecimal(2, 18)
	toDead := sdk.NewCoins(sdk.NewCoin("asteem", steem), sdk.NewCoin("asbd", sbd))
	inHole := sdk.NewCoins(sdk.NewCoin("asteem", math.NewInt(7)))

	require.NoError(t, a.BankKeeper.MintCoins(ctx, bridgetypes.BlackHoleModuleName, toDead.Add(inHole...)))
	require.NoError(t, a.BankKeeper.SendCoinsFromModuleToAccount(ctx, bridgetypes.BlackHoleModuleName, bridgetypes.BurnAddress, toDead))

	supplySteem := a.BankKeeper.GetSupply(ctx, "asteem").Amount
	supplySbd := a.BankKeeper.GetSupply(ctx, "asbd").Amount

	require.NoError(t, a.SteembridgeKeeper.SweepBlackHole(ctx))

	require.True(t, a.BankKeeper.GetAllBalances(ctx, bridgetypes.BurnAddress).IsZero(), "burn address emptied")
	require.True(t, a.BankKeeper.GetAllBalances(ctx, authtypes.NewModuleAddress(bridgetypes.BlackHoleModuleName)).IsZero(), "black hole emptied")
	require.Equal(t, supplySteem.Sub(steem).Sub(math.NewInt(7)).String(), a.BankKeeper.GetSupply(ctx, "asteem").Amount.String())
	require.Equal(t, supplySbd.Sub(sbd).String(), a.BankKeeper.GetSupply(ctx, "asbd").Amount.String())

	var swept []string
	for _, ev := range ctx.EventManager().Events() {
		if ev.Type != bridgetypes.EventTypeBurnAddressSwept {
			continue
		}
		for _, attr := range ev.Attributes {
			if attr.Key == bridgetypes.AttributeKeyAmount {
				swept = append(swept, attr.Value)
			}
		}
	}
	require.Equal(t, []string{toDead.String()}, swept, "one burn_address_swept event with the amount")

	// Nothing at the burn address: no event, no error.
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	require.NoError(t, a.SteembridgeKeeper.SweepBlackHole(ctx))
	for _, ev := range ctx.EventManager().Events() {
		require.NotEqual(t, bridgetypes.EventTypeBurnAddressSwept, ev.Type)
	}
}

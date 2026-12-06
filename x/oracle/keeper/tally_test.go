package keeper_test

import (
	"context"
	"testing"

	"cosmossdk.io/core/address"
	"cosmossdk.io/math"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"steemvm/x/oracle/keeper"
	"steemvm/x/oracle/types"
)

// fakeStaking serves a fixed bonded set; only the tally methods are used here.
type fakeStaking struct {
	types.StakingKeeper
	bonded []stakingtypes.Validator
}

func (f *fakeStaking) ValidatorAddressCodec() address.Codec {
	return addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix())
}

func (f *fakeStaking) GetBondedValidatorsByPower(context.Context) ([]stakingtypes.Validator, error) {
	return f.bonded, nil
}

func setup(t *testing.T) (keeper.Keeper, sdk.Context, *fakeStaking) {
	t.Helper()
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("t")).Ctx
	staking := &fakeStaking{}
	k := keeper.NewKeeper(
		runtime.NewKVStoreService(key),
		moduletestutil.MakeTestEncodingConfig().Codec,
		addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		make([]byte, 20), staking,
	)
	require.NoError(t, k.Params.Set(ctx, types.DefaultParams()))
	return k, ctx, staking
}

func val(b byte) ([]byte, stakingtypes.Validator) {
	addr := make([]byte, 20)
	addr[0] = b
	return addr, stakingtypes.Validator{OperatorAddress: sdk.ValAddress(addr).String()}
}

// Only validators both eligible and still bonded are charged; price duty keeps
// charging the whole bonded set.
func TestRecordBridgeEvent_ChargesEligibleBondedOnly(t *testing.T) {
	k, ctx, staking := setup(t)
	hitAddr, hit := val(1)
	missAddr, miss := val(2)
	newAddr, newcomer := val(3)
	goneAddr, _ := val(4)
	staking.bonded = []stakingtypes.Validator{hit, miss, newcomer}

	require.NoError(t, k.RecordBridgeEvent(ctx, [][]byte{hitAddr, missAddr, goneAddr}, [][]byte{hitAddr, newAddr}))
	require.NoError(t, k.RecordPriceParticipation(ctx, nil))

	for _, c := range []struct {
		addr       []byte
		opps, hits uint64
	}{{hitAddr, 1, 1}, {missAddr, 1, 0}, {newAddr, 0, 0}} {
		tally, err := k.Tally.Get(ctx, c.addr)
		require.NoError(t, err)
		require.Equal(t, c.opps, tally.BridgeOpportunities)
		require.Equal(t, c.hits, tally.BridgeHits)
		require.Equal(t, uint64(1), tally.PriceOpportunities)
	}
	has, err := k.Tally.Has(ctx, goneAddr)
	require.NoError(t, err)
	require.False(t, has, "a validator that left the bonded set is not charged")
}

func TestRestoreSlashing(t *testing.T) {
	seed := func(window uint64, fraction string) (keeper.Keeper, sdk.Context, []byte) {
		k, ctx, _ := setup(t)
		p := types.DefaultParams()
		p.SlashWindow, p.SlashFraction = window, math.LegacyMustNewDecFromStr(fraction)
		require.NoError(t, k.Params.Set(ctx, p))
		addr, _ := val(1)
		require.NoError(t, k.Tally.Set(ctx, addr, types.ValidatorTally{BridgeOpportunities: 3}))
		return k, ctx, addr
	}

	restoreEvent := func(ctx sdk.Context) map[string]string {
		var found []map[string]string
		for _, e := range ctx.EventManager().Events() {
			if e.Type == types.EventTypeSlashingRestore {
				attrs := map[string]string{}
				for _, a := range e.Attributes {
					attrs[a.Key] = a.Value
				}
				found = append(found, attrs)
			}
		}
		require.Len(t, found, 1, "exactly one %s event", types.EventTypeSlashingRestore)
		return found[0]
	}

	// The values of proposal 1: restored, and the window restarts clean.
	k, ctx, addr := seed(100800, "0.001")
	require.NoError(t, k.RestoreSlashing(ctx))
	p, err := k.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, types.DefaultParams(), p)
	has, err := k.Tally.Has(ctx, addr)
	require.NoError(t, err)
	require.False(t, has)
	require.Equal(t, map[string]string{
		types.AttributeKeyRestored:              "true",
		types.AttributeKeySlashWindow:           "14400",
		types.AttributeKeySlashFraction:         "0.010000000000000000",
		types.AttributeKeyPreviousSlashWindow:   "100800",
		types.AttributeKeyPreviousSlashFraction: "0.001000000000000000",
		types.AttributeKeyTalliesCleared:        "1",
	}, restoreEvent(ctx))

	// Governance changed a value since: hands off, and the event says so.
	k, ctx, addr = seed(50400, "0.001")
	require.NoError(t, k.RestoreSlashing(ctx))
	p, err = k.Params.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(50400), p.SlashWindow)
	has, err = k.Tally.Has(ctx, addr)
	require.NoError(t, err)
	require.True(t, has)
	ev := restoreEvent(ctx)
	require.Equal(t, "false", ev[types.AttributeKeyRestored])
	require.Equal(t, "50400", ev[types.AttributeKeySlashWindow])
	require.Equal(t, "0", ev[types.AttributeKeyTalliesCleared])
}

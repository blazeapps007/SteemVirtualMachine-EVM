package keeper

import (
	"context"
	"strconv"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"steemvm/x/oracle/types"
)

// Governance proposal 1's temporary slashing relief.
const proposal1SlashWindow uint64 = 100800

var proposal1SlashFraction = math.LegacyMustNewDecFromStr("0.001")

// RestoreSlashing undoes governance proposal 1, which promised its relief would
// end with the v0.0.9 upgrade: slash_window and slash_fraction return to their
// defaults. If governance has changed either value since, both are left alone.
//
// The current tallies are cleared too: they were accrued without the grace
// period, so they must not be judged under the restored, stricter values.
//
// Either way it emits one oracle_slashing_restore event, so the upgrade block
// shows what happened.
func (k Keeper) RestoreSlashing(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	prevWindow, prevFraction := params.SlashWindow, params.SlashFraction
	restored := params.SlashWindow == proposal1SlashWindow && params.SlashFraction.Equal(proposal1SlashFraction)
	cleared := 0
	if restored {
		params.SlashWindow = types.DefaultSlashWindow
		params.SlashFraction = types.DefaultSlashFraction
		if err := k.Params.Set(ctx, params); err != nil {
			return err
		}
		if err := k.Tally.Walk(ctx, nil, func([]byte, types.ValidatorTally) (bool, error) {
			cleared++
			return false, nil
		}); err != nil {
			return err
		}
		if err := k.Tally.Clear(ctx, nil); err != nil {
			return err
		}
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		types.EventTypeSlashingRestore,
		sdk.NewAttribute(types.AttributeKeyRestored, strconv.FormatBool(restored)),
		sdk.NewAttribute(types.AttributeKeySlashWindow, strconv.FormatUint(params.SlashWindow, 10)),
		sdk.NewAttribute(types.AttributeKeySlashFraction, params.SlashFraction.String()),
		sdk.NewAttribute(types.AttributeKeyPreviousSlashWindow, strconv.FormatUint(prevWindow, 10)),
		sdk.NewAttribute(types.AttributeKeyPreviousSlashFraction, prevFraction.String()),
		sdk.NewAttribute(types.AttributeKeyTalliesCleared, strconv.Itoa(cleared)),
	))
	return nil
}

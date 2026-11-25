package keeper

import (
	"context"

	"cosmossdk.io/math"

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
func (k Keeper) RestoreSlashing(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if params.SlashWindow != proposal1SlashWindow || !params.SlashFraction.Equal(proposal1SlashFraction) {
		return nil
	}
	params.SlashWindow = types.DefaultSlashWindow
	params.SlashFraction = types.DefaultSlashFraction
	if err := k.Params.Set(ctx, params); err != nil {
		return err
	}
	return k.Tally.Clear(ctx, nil)
}

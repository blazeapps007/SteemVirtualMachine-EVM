package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"steemvm/x/oracle/bridge/types"
)

// SweepBlackHole burns the entire balance of the STEEMBLACKHOLE module account,
// after first moving into it whatever the public burn address (types.BurnAddress,
// 0x…dEaD) holds. It is SteemVM's own burn point: bridge-out net amounts, the
// fee-split 25% burn (§4b) and coins anyone sends to 0x…dEaD end up here and are
// destroyed every EndBlock. The black hole's own address can't be paid by users:
// it is a module account, blocked in x/bank and refused by cosmos/evm. Deposits
// mint into and send out of the black hole atomically within their own tx, so
// this sweep only ever catches coins meant to die. Called from the module's
// EndBlock.
func (k Keeper) SweepBlackHole(ctx context.Context) error {
	k.collectBurnAddress(ctx)

	addr := authtypes.NewModuleAddress(types.BlackHoleModuleName)
	balance := k.bankKeeper.GetAllBalances(ctx, addr)
	if balance.IsZero() {
		return nil
	}
	return k.bankKeeper.BurnCoins(ctx, types.BlackHoleModuleName, balance)
}

// collectBurnAddress moves every spendable coin at types.BurnAddress into
// STEEMBLACKHOLE and emits burn_address_swept. It never fails the block: the move
// runs in a cache context and is dropped (and logged) on error, so the coins
// simply wait at the burn address for a later block.
func (k Keeper) collectBurnAddress(ctx context.Context) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	coins := k.bankKeeper.SpendableCoins(ctx, types.BurnAddress)
	if coins.IsZero() {
		return
	}

	cacheCtx, write := sdkCtx.CacheContext()
	if err := k.bankKeeper.SendCoinsFromAccountToModule(cacheCtx, types.BurnAddress, types.BlackHoleModuleName, coins); err != nil {
		sdkCtx.Logger().With("module", "x/"+types.ModuleName).Error(
			"could not move the burn address balance into the black hole; it stays for a later block",
			"amount", coins.String(), "err", err)
		return
	}
	write() // also re-emits the bank transfer events on sdkCtx
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		types.EventTypeBurnAddressSwept,
		sdk.NewAttribute(types.AttributeKeyAmount, coins.String()),
	))
}

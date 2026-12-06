package app

import (
	"fmt"
	"math/big"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/evm/contracts"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/ethereum/go-ethereum/common"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

// A controlled test of EVM transaction reversal by validator consensus.
// Between blocks 123703 and 268015 the address reversalTo sent test transfers,
// on purpose, to the addresses below. The v0.0.9 upgrade reverses them: it
// moves what is still at those addresses back to reversalTo, with no signature
// from the holders, while the chain keeps running. It rehearses how validators
// could reverse EVM transactions after a real incident without halting the chain.
const (
	reversalChainID = "SteemVM-Manaslu-81630"
	eventReversal   = "evm_tx_reversed"
)

var (
	// reversalTo sent the test transfers and receives them back.
	reversalTo = common.HexToAddress("0xde3c86e588cc0760b91f33a14d712e494f150795")

	sherpaToken = common.HexToAddress("0x6103286f7e807a9E582EDB35c503D0ee7851DE58")
	// sherpaHolder received 50,415,000 SHERPA at block 123721.
	sherpaHolder = common.HexToAddress("0x958AF6FF5e986257dAAA520beC5C4691Fb176B54")
	sherpaSent   = new(big.Int).Mul(big.NewInt(50_415_000), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))

	// reversedSteem caps the asteem moved back per address: exactly what it received
	// from reversalTo, less what it sent back and paid in gas.
	reversedSteem = []struct {
		from   common.Address
		asteem string
	}{
		{sherpaHolder, "11584903743852118714"},
		{common.HexToAddress("0xDf9e98D33b47eC70378c0964752b58beBdF85D96"), "44664271394829528805"},
		{common.HexToAddress("0x310DadD6D1342514FaEBA133D7Ed23840b91cA56"), "32191085555643893571"},
		{common.HexToAddress("0xfe0091fee3EA1d957f781980A0D7197fEef0c81a"), "19842516374500000000"},
		{common.HexToAddress("0xC8d8c0d8A030419dCfb5b0c6c5F9AE5bBF8E4d61"), "49999140136250000000"},
	}
)

// reverseTestTransfers moves the funds listed above back to reversalTo. It never
// moves more than was sent, never follows funds to another address, and never
// fails: a transfer that is not possible is logged and skipped, so it cannot
// stop the upgrade.
func (app *App) reverseTestTransfers(ctx sdk.Context) {
	if ctx.ChainID() != reversalChainID {
		return
	}
	// The EVM's process-wide settings are normally loaded by its own PreBlocker,
	// which runs after this one.
	app.vmModule.HydrateGlobals(ctx)

	// SHERPA first, so that nothing below can affect the EVM call.
	app.tryReverse(ctx, "SHERPA", sherpaHolder, func(ctx sdk.Context) (string, error) {
		return app.reverseSherpa(ctx)
	})
	for _, s := range reversedSteem {
		app.tryReverse(ctx, sdk.DefaultBondDenom, s.from, func(ctx sdk.Context) (string, error) {
			limit, ok := math.NewIntFromString(s.asteem)
			if !ok {
				return "", fmt.Errorf("bad amount %q", s.asteem)
			}
			held := app.BankKeeper.SpendableCoin(ctx, s.from.Bytes(), sdk.DefaultBondDenom).Amount
			amount := math.MinInt(limit, held)
			if !amount.IsPositive() {
				return "0", nil
			}
			coins := sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, amount))
			return amount.String(), app.BankKeeper.SendCoins(ctx, s.from.Bytes(), reversalTo.Bytes(), coins)
		})
	}
}

// tryReverse runs one transfer on a branch of the state that is written only if
// it succeeds.
func (app *App) tryReverse(ctx sdk.Context, asset string, from common.Address, transfer func(sdk.Context) (string, error)) {
	amount, err := func() (amount string, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		branch, write := ctx.CacheContext()
		amount, err = transfer(branch.WithGasMeter(storetypes.NewInfiniteGasMeter()))
		if err == nil {
			write()
		}
		return amount, err
	}()
	if err != nil {
		ctx.Logger().Error("EVM transfer not reversed", "asset", asset, "from", from.Hex(), "err", err)
		return
	}
	ctx.Logger().Info("EVM transfer reversed", "asset", asset, "from", from.Hex(), "amount", amount)
	ctx.EventManager().EmitEvent(sdk.NewEvent(eventReversal,
		sdk.NewAttribute("asset", asset),
		sdk.NewAttribute("from", from.Hex()),
		sdk.NewAttribute("to", reversalTo.Hex()),
		sdk.NewAttribute("amount", amount),
	))
}

// reverseSherpa calls SHERPA's own transfer as the holder, so the contract's
// rules and bookkeeping apply.
func (app *App) reverseSherpa(ctx sdk.Context) (string, error) {
	held, err := app.sherpaBalance(ctx, sherpaHolder)
	if err != nil {
		return "", err
	}
	amount := sherpaSent
	if held.Cmp(amount) < 0 {
		amount = held
	}
	if amount.Sign() == 0 {
		return "0", nil
	}
	before, err := app.sherpaBalance(ctx, reversalTo)
	if err != nil {
		return "", err
	}
	if _, err := app.callSherpa(ctx, sherpaHolder, true, "transfer", reversalTo, amount); err != nil {
		return "", err
	}
	after, err := app.sherpaBalance(ctx, reversalTo)
	if err != nil {
		return "", err
	}
	if got := new(big.Int).Sub(after, before); got.Cmp(amount) != 0 {
		return "", fmt.Errorf("received %s, expected %s", got, amount)
	}
	return amount.String(), nil
}

func (app *App) sherpaBalance(ctx sdk.Context, owner common.Address) (*big.Int, error) {
	out, err := app.callSherpa(ctx, owner, false, "balanceOf", owner)
	if err != nil {
		return nil, err
	}
	res, err := contracts.ERC20MinterBurnerDecimalsContract.ABI.Unpack("balanceOf", out)
	if err != nil {
		return nil, err
	}
	balance, ok := res[0].(*big.Int)
	if !ok {
		return nil, fmt.Errorf("unexpected balanceOf result %T", res[0])
	}
	return balance, nil
}

func (app *App) callSherpa(ctx sdk.Context, from common.Address, commit bool, method string, args ...interface{}) ([]byte, error) {
	stateDB := statedb.New(ctx, app.EVMKeeper, statedb.NewEmptyTxConfig())
	res, err := app.EVMKeeper.CallEVM(ctx, stateDB, contracts.ERC20MinterBurnerDecimalsContract.ABI,
		from, sherpaToken, commit, false, nil, method, args...)
	if err != nil {
		return nil, err
	}
	return res.Ret, nil
}

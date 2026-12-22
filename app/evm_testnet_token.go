//go:build bridgetestnet

package app

import (
	"fmt"
	"math/big"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/evm/contracts"
	"github.com/cosmos/evm/x/vm/statedb"
	"github.com/ethereum/go-ethereum/common"
)

// TestnetTransferERC20 moves a token without its holder's signature. It exists only
// in the bridge testnet's binary, to give test accounts tokens on a copy of mainnet.
func (app *App) TestnetTransferERC20(ctx sdk.Context, token, from, to common.Address, amount *big.Int) error {
	app.vmModule.HydrateGlobals(ctx)
	stateDB := statedb.New(ctx, app.EVMKeeper, statedb.NewEmptyTxConfig())
	res, err := app.EVMKeeper.CallEVM(ctx, stateDB, contracts.ERC20MinterBurnerDecimalsContract.ABI,
		from, token, true, false, nil, "transfer", to, amount)
	if err != nil {
		return err
	}
	if res.Failed() {
		return fmt.Errorf("transfer refused: %s", res.VmError)
	}
	return nil
}

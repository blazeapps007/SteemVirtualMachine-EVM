package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"time"

	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/ethereum/go-ethereum/common"

	"steemvm/app"
	bridgetypes "steemvm/x/oracle/bridge/types"
)

const flagTestnetPlan = "testnet-plan"

// testnetPlan is the input of the bridge testnet: several validators with real,
// uneven delegations, on a copy of mainnet state.
type testnetPlan struct {
	Validators []struct {
		Moniker string `json:"moniker"`
		Address string `json:"address"` // steem1…
		PubKey  []byte `json:"pubkey"`  // consensus key, base64
		Stake   string `json:"stake"`   // asteem
	} `json:"validators"`
	Accounts []struct {
		Address string `json:"address"`
		Coins   string `json:"coins"` // e.g. 1asteem,2asbd
	} `json:"accounts"`
	Tokens []struct { // ERC-20s taken from a holder on the copy
		Token  common.Address `json:"token"`
		From   common.Address `json:"from"`
		To     common.Address `json:"to"`
		Amount string         `json:"amount"`
	} `json:"tokens"`
}

// initBridgeTestnet replaces mainnet's validators with the plan's. The first
// one's consensus key must be this home's: it signs the first blocks alone. The
// others bond at the end of the first block through the ordinary staking code.
func initBridgeTestnet(a *app.App, args valArgs, file string) error {
	if app.EVMChainID == 81630 {
		return errors.New("this binary has mainnet's EVM chain ID: build it with -tags bridgetestnet")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var plan testnetPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return err
	}
	if len(plan.Validators) == 0 || string(plan.Validators[0].PubKey) != string(args.newValPubKey.Bytes()) {
		return errors.New("the plan's first validator must have this home's consensus key")
	}
	ctx := a.NewUncachedContext(true, cmtproto.Header{Height: a.LastBlockHeight(), Time: time.Now().UTC()})

	// Mainnet's validators go. Their delegators' records stay behind, unused.
	store := ctx.KVStore(a.GetKey(stakingtypes.StoreKey))
	for _, prefix := range [][]byte{
		stakingtypes.ValidatorsByPowerIndexKey, stakingtypes.LastValidatorPowerKey, stakingtypes.ValidatorsKey,
		stakingtypes.ValidatorsByConsAddrKey, stakingtypes.ValidatorQueueKey,
	} {
		it := store.Iterator(prefix, storetypes.PrefixEndBytes(prefix))
		var keys [][]byte
		for ; it.Valid(); it.Next() {
			keys = append(keys, append([]byte{}, it.Key()...))
		}
		if err := it.Close(); err != nil {
			return err
		}
		for _, k := range keys {
			store.Delete(k)
		}
	}
	if err := a.StakingKeeper.SetLastTotalPower(ctx, math.ZeroInt()); err != nil {
		return err
	}

	fund := func(address string, coins sdk.Coins) error {
		to, err := sdk.AccAddressFromBech32(address)
		if err != nil {
			return err
		}
		if err := a.BankKeeper.MintCoins(ctx, minttypes.ModuleName, coins); err != nil {
			return err
		}
		return a.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, to, coins)
	}
	for _, x := range plan.Accounts {
		coins, err := sdk.ParseCoinsNormalized(x.Coins)
		if err != nil {
			return err
		}
		if err := fund(x.Address, coins); err != nil {
			return fmt.Errorf("funding %s: %w", x.Address, err)
		}
	}

	if len(plan.Tokens) > 0 {
		mover, ok := any(a).(interface {
			TestnetTransferERC20(ctx sdk.Context, token, from, to common.Address, amount *big.Int) error
		})
		if !ok {
			return errors.New("only a binary built with -tags bridgetestnet can hand out tokens")
		}
		for _, x := range plan.Tokens {
			amount, ok := new(big.Int).SetString(x.Amount, 10)
			if !ok {
				return fmt.Errorf("bad amount %q of token %s", x.Amount, x.Token)
			}
			if err := mover.TestnetTransferERC20(ctx, x.Token, x.From, x.To, amount); err != nil {
				return fmt.Errorf("token %s: %w", x.Token, err)
			}
		}
	}

	staking := stakingkeeper.NewMsgServerImpl(a.StakingKeeper)
	for i, v := range plan.Validators {
		addr, err := sdk.AccAddressFromBech32(v.Address)
		if err != nil {
			return err
		}
		stake, ok := math.NewIntFromString(v.Stake)
		if !ok {
			return fmt.Errorf("%s: bad stake %q", v.Moniker, v.Stake)
		}
		coin := sdk.NewCoin(sdk.DefaultBondDenom, stake)
		if err := fund(v.Address, sdk.NewCoins(coin)); err != nil {
			return err
		}
		if err := a.SteembridgeKeeper.ActiveName.Set(ctx, v.Moniker, bridgetypes.NameRecord{
			SteemAccount: v.Moniker, Address: v.Address, LinkedAt: uint64(ctx.BlockHeight()), //nolint:gosec // positive
		}); err != nil {
			return err
		}
		pub := &ed25519.PubKey{Key: v.PubKey}
		pubAny, err := codectypes.NewAnyWithValue(pub)
		if err != nil {
			return err
		}
		if _, err := staking.CreateValidator(ctx, &stakingtypes.MsgCreateValidator{
			Description: stakingtypes.Description{Moniker: v.Moniker},
			Commission: stakingtypes.NewCommissionRates(math.LegacyMustNewDecFromStr("0.05"),
				math.LegacyMustNewDecFromStr("0.20"), math.LegacyMustNewDecFromStr("0.05")),
			MinSelfDelegation: math.OneInt(), ValidatorAddress: sdk.ValAddress(addr).String(), Pubkey: pubAny, Value: coin,
		}); err != nil {
			return fmt.Errorf("creating validator %s: %w", v.Moniker, err)
		}
		if i == 0 { // CometBFT counts its votes from the first block on
			cons := sdk.ConsAddress(pub.Address())
			if err := a.SlashingKeeper.SetValidatorSigningInfo(ctx, cons, slashingtypes.ValidatorSigningInfo{
				Address: cons.String(), StartHeight: ctx.BlockHeight(),
			}); err != nil {
				return err
			}
		}
	}

	// No Steem oracle runs here: no duty slashing, no Steem bridge.
	op, err := a.OracleKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	op.SlashWindow = 1_000_000_000_000
	if err := a.OracleKeeper.Params.Set(ctx, op); err != nil {
		return err
	}
	bp, err := a.SteembridgeKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	bp.BridgeEnabled, bp.BridgeOutEnabled, bp.NameServiceEnabled = false, false, false
	return a.SteembridgeKeeper.Params.Set(ctx, bp)
}

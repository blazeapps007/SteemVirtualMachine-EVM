package app

import (
	"math/big"
	"os"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	oracletypes "steemvm/x/oracle/types"
)

func asteemOf(a *App, ctx sdk.Context, addr common.Address) math.Int {
	return a.BankKeeper.GetBalance(ctx, addr.Bytes(), "asteem").Amount
}

func fund(t *testing.T, a *App, ctx sdk.Context, addr common.Address, amount math.Int) {
	t.Helper()
	coins := sdk.NewCoins(sdk.NewCoin("asteem", amount))
	require.NoError(t, a.BankKeeper.MintCoins(ctx, "steembridge", coins))
	require.NoError(t, a.BankKeeper.SendCoinsFromModuleToAccount(ctx, "steembridge", addr.Bytes(), coins))
}

func reversalTestCtx(a *App, chainID string) sdk.Context {
	ctx, _ := a.NewContextLegacy(true, cmtproto.Header{Height: 1, ChainID: chainID}).CacheContext()
	return ctx
}

// Moves at most the amount sent, moves only what is left, skips an empty
// address, and an impossible SHERPA transfer stops nothing.
func TestReverseTestTransfersCapsAndSkips(t *testing.T) {
	a := realTestApp()
	ctx := reversalTestCtx(a, reversalChainID)
	first, _ := math.NewIntFromString(reversedSteem[0].asteem)
	extra := math.NewInt(777)
	fund(t, a, ctx, reversedSteem[0].from, first.Add(extra)) // more than was sent
	fund(t, a, ctx, reversedSteem[1].from, math.NewInt(5))   // mostly spent already

	require.NotPanics(t, func() { a.reverseTestTransfers(ctx) })

	require.Equal(t, extra, asteemOf(a, ctx, reversedSteem[0].from))
	require.True(t, asteemOf(a, ctx, reversedSteem[1].from).IsZero())
	require.Equal(t, first.AddRaw(5), asteemOf(a, ctx, reversalTo))

	// A second run takes nothing from addresses already emptied.
	a.reverseTestTransfers(ctx.WithEventManager(sdk.NewEventManager()))
	require.Equal(t, first.AddRaw(5).Add(extra), asteemOf(a, ctx, reversalTo).Add(asteemOf(a, ctx, reversedSteem[0].from)))
}

func TestReverseTestTransfersOnlyOnMainnet(t *testing.T) {
	a := realTestApp()
	ctx := reversalTestCtx(a, "another-chain-1")
	fund(t, a, ctx, reversedSteem[0].from, math.NewInt(5))
	a.reverseTestTransfers(ctx)
	require.Equal(t, math.NewInt(5), asteemOf(a, ctx, reversedSteem[0].from))
	require.True(t, asteemOf(a, ctx, reversalTo).IsZero())
}

// Runs the whole v0.0.9 upgrade on a COPY of mainnet's application.db:
//
//	STEEMVM_STATE_DIR=<dir holding application.db> go test ./app -run Mainnet -v
func TestV009UpgradeOnMainnetState(t *testing.T) {
	dir := os.Getenv("STEEMVM_STATE_DIR")
	if dir == "" {
		t.Skip("STEEMVM_STATE_DIR not set")
	}
	db, err := dbm.NewGoLevelDB("application", dir, nil)
	require.NoError(t, err)
	defer db.Close()
	opts := make(simtestutil.AppOptionsMap, 0)
	opts[flags.FlagHome] = t.TempDir()
	a := New(log.NewNopLogger(), db, true, opts, baseapp.SetChainID(reversalChainID))

	height := a.LastBlockHeight() + 1
	committed := a.NewUncachedContext(false, cmtproto.Header{Height: height - 1, ChainID: reversalChainID})
	require.NoError(t, a.UpgradeKeeper.ScheduleUpgrade(committed.WithBlockHeight(height-1), upgradetypes.Plan{Name: UpgradeNameV009, Height: height}))

	vals, err := a.StakingKeeper.GetBondedValidatorsByPower(committed)
	require.NoError(t, err)
	proposer, err := vals[0].GetConsAddr()
	require.NoError(t, err)

	sherpa := func(ctx sdk.Context, who common.Address) *big.Int {
		b, err := a.sherpaBalance(ctx, who)
		require.NoError(t, err)
		return b
	}
	at := func() sdk.Context {
		return a.NewUncachedContext(false, cmtproto.Header{Height: a.LastBlockHeight() + 1, ChainID: reversalChainID, ProposerAddress: proposer})
	}
	want := math.ZeroInt()
	for _, s := range reversedSteem {
		held := asteemOf(a, at(), s.from)
		limit, _ := math.NewIntFromString(s.asteem)
		want = want.Add(math.MinInt(held, limit))
	}
	steemBefore, sherpaBefore := asteemOf(a, at(), reversalTo), sherpa(at(), reversalTo)
	taken := sherpa(at(), sherpaHolder)
	supplyBefore := a.BankKeeper.GetSupply(at(), "asteem").Amount
	t.Logf("height %d: reversalTo %s asteem, %s SHERPA units; recoverable %s asteem, %s SHERPA units", height, steemBefore, sherpaBefore, want, taken)

	// x/oracle before the upgrade: proposal 1's relief, and the tallies accrued under it.
	oracleBefore, err := a.OracleKeeper.Params.Get(at())
	require.NoError(t, err)
	require.Equal(t, uint64(100800), oracleBefore.SlashWindow, "mainnet still runs proposal 1's slash_window")
	require.Equal(t, "0.001000000000000000", oracleBefore.SlashFraction.String(), "mainnet still runs proposal 1's slash_fraction")
	talliesBefore := map[string]oracletypes.ValidatorTally{}
	require.NoError(t, a.OracleKeeper.Tally.Walk(at(), nil, func(k []byte, v oracletypes.ValidatorTally) (bool, error) {
		talliesBefore[string(k)] = v
		return false, nil
	}))
	require.NotEmpty(t, talliesBefore)
	t.Logf("x/oracle before: slash_window %d, slash_fraction %s, %d tallies (window started at %d)",
		oracleBefore.SlashWindow, oracleBefore.SlashFraction, len(talliesBefore), (uint64(height)/oracleBefore.SlashWindow)*oracleBefore.SlashWindow)

	// Must be after the copy's last block; fix it to compare app hashes between runs.
	blockTime := time.Now().UTC()
	if at := os.Getenv("STEEMVM_STATE_TIME"); at != "" {
		blockTime, err = time.Parse(time.RFC3339, at)
		require.NoError(t, err)
	}
	commit := abci.CommitInfo{}
	res, err := a.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height, Time: blockTime, ProposerAddress: proposer, DecidedLastCommit: commit,
		NextValidatorsHash: make([]byte, 32), Hash: make([]byte, 32),
	})
	require.NoError(t, err)
	_, err = a.Commit()
	require.NoError(t, err)

	returned := 0
	for _, e := range res.Events {
		if e.Type == eventReversal {
			returned++
			t.Log(e.Attributes)
		}
	}
	require.Equal(t, 1+len(reversedSteem), returned)

	// x/oracle after: proposal 1's relief has ended, the old tallies are gone,
	// and exactly one oracle_slashing_restore event says so.
	var restoreEvents []map[string]string
	for _, e := range res.Events {
		if e.Type == oracletypes.EventTypeSlashingRestore {
			attrs := map[string]string{}
			for _, attr := range e.Attributes {
				attrs[attr.Key] = attr.Value
			}
			restoreEvents = append(restoreEvents, attrs)
		}
	}
	require.Len(t, restoreEvents, 1)
	t.Logf("oracle_slashing_restore: %v", restoreEvents[0])
	require.Equal(t, "true", restoreEvents[0][oracletypes.AttributeKeyRestored])
	require.Equal(t, strconv.Itoa(len(talliesBefore)), restoreEvents[0][oracletypes.AttributeKeyTalliesCleared])
	oracleAfter, err := a.OracleKeeper.Params.Get(at())
	require.NoError(t, err)
	wantOracle := oracleBefore
	wantOracle.SlashWindow, wantOracle.SlashFraction = oracletypes.DefaultSlashWindow, oracletypes.DefaultSlashFraction
	require.Equal(t, wantOracle, oracleAfter, "only slash_window and slash_fraction change")
	// The upgrade block's own duties may already have started new tallies, but
	// none of the window accrued under proposal 1 survives.
	require.NoError(t, a.OracleKeeper.Tally.Walk(at(), nil, func(k []byte, v oracletypes.ValidatorTally) (bool, error) {
		old := talliesBefore[string(k)]
		require.LessOrEqual(t, v.PriceOpportunities+v.BridgeOpportunities, uint64(2), "tally restarted at the upgrade (had %d+%d before)", old.PriceOpportunities, old.BridgeOpportunities)
		return false, nil
	}))
	firstEval := (uint64(height)/oracleAfter.SlashWindow + 1) * oracleAfter.SlashWindow
	t.Logf("x/oracle after: slash_window %d, slash_fraction %s; first evaluation at %d, a window of %d blocks",
		oracleAfter.SlashWindow, oracleAfter.SlashFraction, firstEval, firstEval-uint64(height))
	done, err := a.UpgradeKeeper.GetDoneHeight(at(), UpgradeNameV009)
	require.NoError(t, err)
	require.Equal(t, height, done)

	for _, s := range reversedSteem {
		require.True(t, asteemOf(a, at(), s.from).IsZero(), s.from.Hex())
	}
	require.Zero(t, sherpa(at(), sherpaHolder).Sign())
	require.Equal(t, new(big.Int).Add(sherpaBefore, taken), sherpa(at(), reversalTo))
	require.Equal(t, steemBefore.Add(want).String(), asteemOf(a, at(), reversalTo).String())
	t.Logf("supply %s -> %s", supplyBefore, a.BankKeeper.GetSupply(at(), "asteem").Amount)

	// The chain keeps going: the upgraded app survives a block of its own.
	_, err = a.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height + 1, Time: blockTime.Add(6 * time.Second), ProposerAddress: proposer, DecidedLastCommit: commit,
		NextValidatorsHash: make([]byte, 32), Hash: make([]byte, 32),
	})
	require.NoError(t, err)
	_, err = a.Commit()
	require.NoError(t, err)
	t.Logf("app hash after upgrade+1: %X", a.LastCommitID().Hash)
}

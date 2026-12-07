package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"steemvm/x/oracle/bridge/keeper"
	"steemvm/x/oracle/bridge/types"
)

// Real blaze.apps Steem public keys (public data).
const (
	vOwnerKey   = "STM59ytBUdJ1DaSeFoz4GP5nBFiVBF2dpEDN4cHcR4wYFxWvE2ctR"
	vActiveKey  = "STM5fvPvqwkwDTKXW1wsr7wPdeVXjetjvg1Wer8Zs7P24KFHht2Be"
	vPostingKey = "STM5nr8yJLekbns9BNtx8FUxZTvphtfuNKVkTqCXswAjM6GTrQtdX"
)

// keysDetails is the Description.details blob (three keys only; the username is
// the moniker).
func keysDetails() string {
	return "owner=" + vOwnerKey + ";active=" + vActiveKey + ";posting=" + vPostingKey
}

func seedActiveName(t *testing.T, f *fixtureWithFakes, username, addr string) {
	t.Helper()
	require.NoError(t, f.keeper.ActiveName.Set(f.ctx, username, types.NameRecord{
		SteemAccount: username,
		Address:      addr,
	}))
}

func TestValidateValidatorCreationEligibility(t *testing.T) {
	f := initFixtureWithFakes(t)
	enableNameService(t, f)

	val := newTestValidator(t, 9)
	seedActiveName(t, f, "blaze.apps", val.AccAddr)

	// Happy path: moniker is a username registered, active, owned by this operator.
	require.NoError(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "blaze.apps"))
	// Surrounding whitespace in the moniker is ignored.
	require.NoError(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "  blaze.apps "))

	// Moniker/username with no active registration.
	require.Error(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "unregistered"))

	// Username registered, but to a DIFFERENT account than this operator.
	other := newTestValidator(t, 10)
	seedActiveName(t, f, "someoneelse", other.AccAddr)
	require.Error(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "someoneelse"))

	// Empty moniker.
	require.Error(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), ""))
	require.Error(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "   "))
}

func TestValidateValidatorEdit(t *testing.T) {
	f := initFixtureWithFakes(t)
	enableNameService(t, f)

	val := newTestValidator(t, 15)
	seedActiveName(t, f, "blaze.apps", val.AccAddr)
	f.stakingKeeper.setValidatorWithDetails(val.ValAddr, "blaze.apps", keysDetails())

	dnm := stakingtypes.DoNotModifyDesc

	// Moniker unchanged: allowed, whatever happens to details (free text since v0.0.9).
	require.NoError(t, f.keeper.ValidateValidatorEdit(f.ctx, val.ValAddr.Bytes(), dnm))

	// Re-setting the moniker to the operator's own active name: allowed.
	require.NoError(t, f.keeper.ValidateValidatorEdit(f.ctx, val.ValAddr.Bytes(), "blaze.apps"))

	// Edit moniker to an unregistered username -> rejected.
	require.Error(t, f.keeper.ValidateValidatorEdit(f.ctx, val.ValAddr.Bytes(), "unregistered"))

	// Edit moniker to someone else's active name -> rejected.
	other := newTestValidator(t, 16)
	seedActiveName(t, f, "someoneelse", other.AccAddr)
	require.Error(t, f.keeper.ValidateValidatorEdit(f.ctx, val.ValAddr.Bytes(), "someoneelse"))

	// Blanking the moniker -> rejected.
	require.Error(t, f.keeper.ValidateValidatorEdit(f.ctx, val.ValAddr.Bytes(), ""))
}

func TestValidateValidatorCreationEligibility_NameServiceDisabled(t *testing.T) {
	f := initFixtureWithFakes(t)
	// Name service left disabled (default): the gate is a no-op, even with junk input.
	val := newTestValidator(t, 11)
	require.NoError(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), ""))
	require.NoError(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "x"))
}

func TestValidateValidatorCreationEligibility_ParamsNotSet(t *testing.T) {
	f := initFixtureWithFakes(t)
	// Simulate the genesis-gentx path: the gate runs through the ante during
	// InitChain before steembridge InitGenesis has set Params. With Params
	// absent the gate must skip (trust the seeded genesis validator), not panic.
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	val := newTestValidator(t, 14)
	require.NoError(t, f.keeper.ValidateValidatorCreationEligibility(f.ctx, val.ValAddr.Bytes(), "x"))
}

func TestValidatorIdentityQuery_ByValoper(t *testing.T) {
	f := initFixtureWithFakes(t)
	qs := keeper.NewQueryServerImpl(f.keeper)

	val := newTestValidator(t, 12)
	// Register the validator (moniker = username, keys in details) in the fake staking keeper.
	f.stakingKeeper.setValidatorWithDetails(val.ValAddr, "blaze.apps", keysDetails())

	// Query accepts the operator (steemvaloper...) form via parseAddressArg.
	resp, err := qs.ValidatorIdentity(f.ctx, &types.QueryValidatorIdentityRequest{ValidatorAddress: val.ValAddr.String()})
	require.NoError(t, err)
	require.Equal(t, "blaze.apps", resp.SteemUsername)
	require.Equal(t, vOwnerKey, resp.OwnerPubkey)
	require.Equal(t, vActiveKey, resp.ActivePubkey)
	require.Equal(t, vPostingKey, resp.PostingPubkey)

	// Also accepts the account (steem1...) form — same bytes.
	resp2, err := qs.ValidatorIdentity(f.ctx, &types.QueryValidatorIdentityRequest{ValidatorAddress: sdk.AccAddress(val.ValAddr).String()})
	require.NoError(t, err)
	require.Equal(t, resp, resp2)

	// Unknown validator -> NotFound (parses address, but no such validator).
	unknown := newTestValidator(t, 13)
	_, err = qs.ValidatorIdentity(f.ctx, &types.QueryValidatorIdentityRequest{ValidatorAddress: unknown.ValAddr.String()})
	require.Error(t, err)
}

// A validator created since v0.0.9 may leave details empty or free text: the
// query still returns its username, with empty keys.
func TestValidatorIdentityQuery_WithoutKeys(t *testing.T) {
	f := initFixtureWithFakes(t)
	qs := keeper.NewQueryServerImpl(f.keeper)

	val := newTestValidator(t, 17)
	f.stakingKeeper.setValidatorWithDetails(val.ValAddr, "blaze.apps", "Runs SteemVM since genesis")

	resp, err := qs.ValidatorIdentity(f.ctx, &types.QueryValidatorIdentityRequest{ValidatorAddress: val.ValAddr.String()})
	require.NoError(t, err)
	require.Equal(t, "blaze.apps", resp.SteemUsername)
	require.Empty(t, resp.OwnerPubkey)
	require.Empty(t, resp.ActivePubkey)
	require.Empty(t, resp.PostingPubkey)
}

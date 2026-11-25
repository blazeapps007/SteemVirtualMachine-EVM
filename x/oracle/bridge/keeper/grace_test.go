package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"steemvm/x/oracle/bridge/keeper"
	"steemvm/x/oracle/bridge/types"
)

// TestBridgeDutyGrace_LateDepositAttestationCounts: an attestation recorded
// after finalization but within the grace period is credited, one after it is
// not, and the event is reported exactly once, at the end of the grace period.
func TestBridgeDutyGrace_LateDepositAttestationCounts(t *testing.T) {
	f := initFixtureWithFakes(t)
	enableBridge(t, f)
	ms := keeper.NewMsgServerImpl(f.keeper)

	v1, late, tooLate := newTestValidator(t, 1), newTestValidator(t, 2), newTestValidator(t, 3)
	f.stakingKeeper.setValidator(v1.ValAddr, 250, true)
	f.stakingKeeper.setValidator(late.ValAddr, 25, true)
	f.stakingKeeper.setValidator(tooLate.ValAddr, 25, true)
	f.oracleKeeper.grace = 100
	f.oracleKeeper.bonded = [][]byte{v1.ValAddr.Bytes(), late.ValAddr.Bytes(), tooLate.ValAddr.Bytes()}

	dest := sdk.AccAddress([]byte("destination_20_bytes")[:20])
	attest := func(v testValidator, height int64) {
		msg := baseDepositMsg(v, strings.Repeat("e", 40), 0)
		msg.Memo = dest.String()
		_, err := ms.AttestDeposit(sdkContextAt(t, f, height), msg)
		require.NoError(t, err)
	}

	attest(v1, 10) // crosses 2/3: finalized at block 10
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 10)))
	minted := f.bankKeeper.balances[dest.String()]

	// A validator bonding during the grace period does not owe this event.
	f.oracleKeeper.bonded = append(f.oracleKeeper.bonded, newTestValidator(t, 4).ValAddr.Bytes())

	attest(late, 109)
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 109)))
	require.Empty(t, f.oracleKeeper.reported, "nothing is reported before the grace period ends")

	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 110)))
	attest(tooLate, 111)
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 111)))
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 500)))

	require.Len(t, f.oracleKeeper.reported, 1, "reported exactly once")
	require.ElementsMatch(t, [][]byte{v1.ValAddr.Bytes(), late.ValAddr.Bytes()}, f.oracleKeeper.reported[0])
	require.ElementsMatch(t, [][]byte{v1.ValAddr.Bytes(), late.ValAddr.Bytes(), tooLate.ValAddr.Bytes()}, f.oracleKeeper.eligible[0])
	require.Equal(t, minted, f.bankKeeper.balances[dest.String()], "late attestations never mint again")

	// Nothing is left behind.
	it, err := f.keeper.BridgeDutyEligible.Iterate(f.ctx, nil)
	require.NoError(t, err)
	defer it.Close()
	require.False(t, it.Valid())
}

// TestBridgeDutyGrace_LatePayoutAttestationCounts: the confirmed payout is
// recorded when attested late; a different one is not, and neither changes the
// processed withdrawal.
func TestBridgeDutyGrace_LatePayoutAttestationCounts(t *testing.T) {
	f := initFixtureWithFakes(t)
	enableBridgeOut(t, f)
	ms := keeper.NewMsgServerImpl(f.keeper)

	v1, late, wrong := newTestValidator(t, 1), newTestValidator(t, 2), newTestValidator(t, 3)
	f.stakingKeeper.setValidator(v1.ValAddr, 90, true)
	f.stakingKeeper.setValidator(late.ValAddr, 5, true)
	f.stakingKeeper.setValidator(wrong.ValAddr, 5, true)
	f.oracleKeeper.grace = 100
	f.oracleKeeper.bonded = [][]byte{v1.ValAddr.Bytes(), late.ValAddr.Bytes(), wrong.ValAddr.Bytes()}

	user := sdk.AccAddress(make([]byte, 20))
	fundSender(t, f, user, types.MillisteemToAsteem(1000))
	_, err := ms.BridgeOut(f.ctx, &types.MsgBridgeOut{
		Sender: user.String(), DestinationSteemAccount: "alice", AmountAsteem: types.MillisteemToAsteem(1000),
	})
	require.NoError(t, err)

	attest := func(v testValidator, txid string, height int64) {
		_, err := ms.AttestWithdrawalPayout(sdkContextAt(t, f, height), &types.MsgAttestWithdrawalPayout{
			Validator: v.AccAddr, WithdrawalId: 0, SteemTxid: txid, DestinationSteemAccount: "alice",
			AmountMillisteem: 1000, SteemBlock: 1, SteemTimestamp: "2026-01-01T00:00:00",
		})
		require.NoError(t, err)
	}
	paid, other := strings.Repeat("b", 40), strings.Repeat("a", 40)

	attest(v1, paid, 10)
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 10)))
	attest(late, paid, 20)
	attest(late, paid, 21) // a repeat is not a second confirmation
	attest(wrong, other, 22)
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 110)))

	require.Len(t, f.oracleKeeper.reported, 1)
	require.ElementsMatch(t, [][]byte{v1.ValAddr.Bytes(), late.ValAddr.Bytes()}, f.oracleKeeper.reported[0])

	w, err := f.keeper.Withdrawal.Get(f.ctx, 0)
	require.NoError(t, err)
	require.Equal(t, types.WithdrawalStatus_WITHDRAWAL_STATUS_PROCESSED, w.Status)
	require.Equal(t, uint64(10), w.ProcessedAt)
	require.Equal(t, paid, w.SteemPayoutTxid)
	require.Len(t, w.ValidatorConfirmations, 2)
}

// TestBridgeDutyGrace_MissingRecordDoesNotHaltTheChain: EndBlock must survive a
// pending event whose record is gone.
func TestBridgeDutyGrace_MissingRecordDoesNotHaltTheChain(t *testing.T) {
	f := initFixtureWithFakes(t)
	require.NoError(t, f.keeper.BridgeDutyQueue.Set(f.ctx, collections.Join(int32(0), uint64(999))))
	require.NoError(t, f.keeper.FlushBridgeDuty(sdkContextAt(t, f, 5)))
	require.Empty(t, f.oracleKeeper.reported)
}

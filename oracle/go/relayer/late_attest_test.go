package relayer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"steemvm/x/oracle/bridge/types"
)

func TestDepositWantsAttestation(t *testing.T) {
	const me = "steemvaloper1me"
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const recent, old = "2026-11-25T11:59:00", "2026-11-24T11:59:59"
	mine := []*types.Confirmation{{ValidatorAddress: me}}
	others := []*types.Confirmation{{ValidatorAddress: "steemvaloper1other"}}

	for _, tc := range []struct {
		name   string
		status types.DepositStatus
		conf   []*types.Confirmation
		ts     string
		want   bool
	}{
		{"pending", types.DepositStatus_DEPOSIT_STATUS_PENDING, others, recent, true},
		{"pending, old", types.DepositStatus_DEPOSIT_STATUS_PENDING, others, old, true},
		{"pending, mine", types.DepositStatus_DEPOSIT_STATUS_PENDING, mine, recent, false},
		{"minted", types.DepositStatus_DEPOSIT_STATUS_MINTED, others, recent, true},
		{"minted, mine", types.DepositStatus_DEPOSIT_STATUS_MINTED, mine, recent, false},
		{"minted, old", types.DepositStatus_DEPOSIT_STATUS_MINTED, others, old, false},
		{"minted, bad time", types.DepositStatus_DEPOSIT_STATUS_MINTED, others, "t", false},
		{"unclaimable", types.DepositStatus_DEPOSIT_STATUS_UNCLAIMABLE, others, recent, true},
		{"expired", types.DepositStatus_DEPOSIT_STATUS_EXPIRED, others, recent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := types.Deposit{Status: tc.status, ValidatorConfirmations: tc.conf}
			require.Equal(t, tc.want, depositWantsAttestation(d, tc.ts, me, now))
		})
	}
}

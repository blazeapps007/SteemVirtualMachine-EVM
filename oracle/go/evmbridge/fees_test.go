package evmbridge

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestDeliveryFee(t *testing.T) {
	// 0.05 gwei, 5 validators, 20,000 STEEM per BNB
	five := []uint16{2400, 2300, 2100, 1800, 1400} // four of them reach 7500
	require.EqualValues(t, 294_800, gasOfDelivery(five))
	require.EqualValues(t, 265_000+1_000+6_200, gasOfDelivery([]uint16{10_000}))
	fee, err := deliveryFee(big.NewInt(50_000_000), 20_000, five)
	require.NoError(t, err)
	require.Equal(t, "0.373", Units(fee))
	many := make([]uint16, 50)
	for i := range many {
		many[i] = 200
	}
	more, err := deliveryFee(big.NewInt(50_000_000), 20_000, many)
	require.NoError(t, err)
	require.Positive(t, more.Cmp(fee), "more validators, more signatures")
	for _, coin := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		_, err := deliveryFee(big.NewInt(1), coin, five)
		require.Error(t, err)
	}
	_, err = deliveryFee(new(big.Int), 1, five)
	require.Error(t, err)
}

func TestReportWanted(t *testing.T) {
	now := time.Now()
	at := uint64(now.Add(-time.Hour).Unix())       //nolint:gosec // test
	old := uint64(now.Add(-13 * time.Hour).Unix()) //nolint:gosec // test
	for _, c := range []struct {
		last feeReport
		fee  int64
		want bool
	}{
		{feeReport{new(big.Int), 0}, 100, true}, // never reported
		{feeReport{big.NewInt(100), at}, 100, false},
		{feeReport{big.NewInt(100), at}, 110, false},
		{feeReport{big.NewInt(100), at}, 111, true},
		{feeReport{big.NewInt(100), at}, 89, true},
		{feeReport{big.NewInt(100), old}, 100, true},
	} {
		require.Equal(t, c.want, reportWanted(c.last, big.NewInt(c.fee), now), "%v", c)
	}
}

func testFees(t *testing.T) (*fakeNode, *feeLoop) {
	f, url := newFake(t)
	r := testRunner(t, url)
	r.hub.Fees = addr(5)
	r.view.Active = SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	r.remote = testLoop(t, r, url, url).remote
	r.shareView(r.view, map[uint32]TokenRow{0: {Info: Token{Decimals: 18}}, 1: {Info: Token{Decimals: 18}}})
	f.constant(feesABI, "payeeOf", r.operator)
	f.constant(feesABI, "treasury", addr(6))
	f.constant(feesABI, "claimable", []*big.Int{new(big.Int), new(big.Int)})
	f.constant(feesABI, "reports", new(big.Int), uint64(0))
	f.constant(feesABI, "messengerFee", big.NewInt(1))
	f.constant(feesABI, "hourFee", big.NewInt(1))
	f.constant(feesABI, "hourStart", uint64(0))
	r.cfg.FixedCoinPrice = 1000
	return f, &feeLoop{Runner: r, ctx: context.Background(), claimed: map[string]time.Time{}}
}

func sender(t *testing.T, tx *types.Transaction) common.Address {
	who, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), tx)
	require.NoError(t, err)
	return who
}

func TestFeeReport(t *testing.T) {
	f, l := testFees(t)
	require.NoError(t, l.pass())
	require.Len(t, f.sent, 1)
	require.Equal(t, l.hub.Self, sender(t, f.sent[0]), "the bridge key reports")
	in, err := feesABI.Methods["reportFee"].Inputs.Unpack(f.sent[0].Data()[4:])
	require.NoError(t, err)
	require.Equal(t, "0.345", Units(in[0].(*big.Int))) // 272,200 gas at 1 gwei

	require.NoError(t, l.pass())
	require.Len(t, f.sent, 1, "not again within ten minutes")
	l.reportedAt = time.Time{}
	f.constant(feesABI, "reports", in[0], uint64(time.Now().Unix())) //nolint:gosec // test
	require.NoError(t, l.pass())
	require.Len(t, f.sent, 1, "nothing changed")
	f.constant(feesABI, "messengerFee", big.NewInt(2))
	require.NoError(t, l.pass())
	require.Len(t, f.sent, 2, "the hub's fee is still on its way up")
	f.sent = f.sent[:1]
	l.reportedAt = time.Time{}

	// Without a price nothing is reported, and the old fee stays.
	f.constant(feesABI, "reports", new(big.Int), uint64(0))
	l.coin, l.cfg.FixedCoinPrice = 0, 0
	l.cfg.CoinPrice = func() (float64, error) { return 0, errors.New("site is down") }
	require.ErrorContains(t, l.pass(), "site is down")
	l.cfg.CoinPrice = nil
	require.ErrorContains(t, l.pass(), "ORACLE_PRICE_SOURCE")
	require.Len(t, f.sent, 1)
}

func TestClaims(t *testing.T) {
	f, l := testFees(t)
	l.reportedAt = time.Now()
	tenth := new(big.Int).Set(claimMin)
	f.view(feesABI, "claimable", func(in []any) []any {
		if in[0].(common.Address) == l.operator {
			return []any{[]*big.Int{tenth, big.NewInt(5)}}
		}
		return []any{[]*big.Int{big.NewInt(5), big.NewInt(7)}} // too little STEEM
	})
	require.NoError(t, l.pass())
	type claim struct {
		who   common.Address
		asset uint32
	}
	var got []claim
	for _, tx := range f.sent {
		in, err := hubABI.Methods["claimFees"].Inputs.Unpack(tx.Data()[4:])
		require.NoError(t, err)
		got = append(got, claim{in[0].(common.Address), in[1].(uint32)})
	}
	require.Equal(t, []claim{{l.operator, 0}, {l.operator, 1}, {addr(6), 1}}, got)

	require.NoError(t, l.pass())
	require.Len(t, f.sent, 3, "once an hour, or once a day")
	l.claimed = map[string]time.Time{}
	l.view.Paused = true
	require.NoError(t, l.pass())
	require.Len(t, f.sent, 3, "nothing is paid while paused")
}

// Only the operator key can say where the fees go.
func TestPayee(t *testing.T) {
	f, l := testFees(t)
	l.reportedAt = time.Now()
	require.NoError(t, l.pass())
	require.Empty(t, f.sent)
	l.cfg.Payee, l.payeeAt = addr(40), time.Time{}
	require.NoError(t, l.pass())
	require.Len(t, f.sent, 1)
	require.Equal(t, l.operator, sender(t, f.sent[0]))
	require.Equal(t, l.hub.Fees, *f.sent[0].To())
}

func TestAlarmStopsFees(t *testing.T) {
	f, l := testFees(t)
	require.NoError(t, l.store.update(func(s *savedState) { s.Alarm = "x" }))
	require.NoError(t, l.pass())
	require.Empty(t, f.sent)
}

func TestParsePercent(t *testing.T) {
	for in, want := range map[string]int64{"0.10": 10, "0.1%": 10, "1": 100, "0": 0} {
		v, err := parsePercent(in)
		require.NoError(t, err)
		require.Equal(t, want, v.Int64())
	}
	for _, in := range []string{"1.01", "0.001", "x", "-1", ""} {
		_, err := parsePercent(in)
		require.Error(t, err, in)
	}
}

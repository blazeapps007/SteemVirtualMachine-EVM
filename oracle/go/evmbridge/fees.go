package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

const (
	feeInterval = time.Minute
	// A report counts for a day on the hub, so it's renewed well before that.
	reportLife = 12 * time.Hour
	// A changed fee is reported at most this often, and only if it moved by more
	// than 10%.
	reportGap = 10 * time.Minute
	// The price of the gas coin is fetched at most this often.
	priceLife = 10 * time.Minute

	claimInterval = time.Hour
	shareInterval = 24 * time.Hour // tokens other than STEEM, and the treasury
	claimTurn     = 5 * time.Minute

	// What a delivery to a new address costs on BNB, measured for the dearest kind: a token released from the vault
	// (contracts/evm-bridge/test/DeliveryGas.t.sol and FirstFromBnb.t.sol).
	deliverGas       = 300_000
	deliverGasPerKey = 1_000 // validators in the set
	deliverGasPerSig = 6_200 // signatures it takes to reach 7500
	// sendPrice is what a messenger pays, in percent of Remote.GasPrice, and
	// messengerMargin is what it earns on top of that.
	sendPrice       = 115
	messengerMargin = 110
)

// claimMin is the least STEEM that's collected at once (0.1), so claiming never
// costs more than it brings.
var claimMin = big.NewInt(100_000_000_000_000_000)

// feeRound is what the messenger fee is rounded up to (0.001 STEEM).
var feeRound = big.NewInt(1_000_000_000_000_000)

type feeReport struct {
	Fee *big.Int
	At  uint64
}

func feesRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &feesABI, h.Fees, nil, method, args...)
}

// Claimable is what an account could collect now, by asset.
func (h *Hub) Claimable(ctx context.Context, account common.Address, assets []uint32) (map[uint32]*big.Int, error) {
	list, err := feesRead[[]*big.Int](ctx, h, "claimable", account, assets)
	if err != nil {
		return nil, err
	}
	m := make(map[uint32]*big.Int, len(list))
	for i, a := range assets {
		m[a] = list[i]
	}
	return m, nil
}

// feeLoop looks after the money: every validator reports what a delivery costs,
// and collects what it and the treasury earned. It runs beside the loops that sign
// and carry, because price sites can be slow.
type feeLoop struct {
	*Runner
	ctx context.Context

	coin       float64 // STEEM per gas coin of the other chain
	coinFrom   string
	coinAt     time.Time
	reportedAt time.Time
	claimed    map[string]time.Time
	payeeAt    time.Time
}

func (r *Runner) runFees(ctx context.Context) {
	l := &feeLoop{Runner: r, ctx: ctx, claimed: map[string]time.Time{}}
	for sleep(ctx, l.pause()) {
		if err := guarded(l.pass); err != nil && ctx.Err() == nil {
			r.logEvery("fees", 10*time.Minute, "bridge fees", err)
		}
	}
}

// pause is short until the first view of the bridge is there.
func (l *feeLoop) pause() time.Duration {
	l.messengerMu.Lock()
	defer l.messengerMu.Unlock()
	if l.shared.view == nil {
		return time.Second
	}
	return min(feeInterval, 5*l.cfg.Turn)
}

func (l *feeLoop) pass() error {
	l.messengerMu.Lock()
	v, tokens := l.shared.view, l.shared.tokens
	l.messengerMu.Unlock()
	if v == nil || !v.started() || v.Retired || l.self(v) == (common.Address{}) || l.store.alarm() != "" {
		return nil
	}
	return errors.Join(l.report(v), l.setPayee(), l.claim(v, tokens))
}

// ----------------------------------------------------------- the messenger fee

// report tells the hub what a delivery costs now, if its own last report is old or
// far off.
func (l *feeLoop) report(v *View) error {
	if time.Since(l.reportedAt) < reportGap || len(l.remote.Names()) == 0 {
		return nil
	}
	fee, err := l.estimate(v.Active.Weights)
	if err != nil {
		return fmt.Errorf("can't estimate what a delivery costs, so this validator doesn't report it: %w", err)
	}
	out, err := read(l.ctx, l.hub.c, &feesABI, l.hub.Fees, nil, "reports", l.self(v))
	if err != nil {
		return err
	}
	last := feeReport{out[0].(*big.Int), out[1].(uint64)}
	if !reportWanted(last, fee, time.Now()) {
		if held, err := l.heldDown(); err != nil || !held {
			return err
		}
	}
	if err := l.hub.Send(l.ctx, &feesABI, l.hub.Fees, "reportFee", fee); err != nil {
		return err
	}
	l.reportedAt = time.Now()
	l.log.Info("bridge: reported what a delivery costs", "steem", Units(fee), "steem_per_coin", fmt.Sprintf("%.0f", l.coin), "price_from", l.coinFrom)
	return nil
}

// heldDown reports whether the hub's fee still climbs to what was reported: it at most
// doubles per hour, and only a report moves it.
func (l *feeLoop) heldDown() (bool, error) {
	var fee, was *big.Int
	for _, f := range []struct {
		name string
		to   **big.Int
	}{{"messengerFee", &fee}, {"hourFee", &was}} {
		var err error
		if *f.to, err = feesRead[*big.Int](l.ctx, l.hub, f.name); err != nil {
			return false, err
		}
	}
	since, err := feesRead[uint64](l.ctx, l.hub, "hourStart")
	if err != nil {
		return false, err
	}
	return was.Sign() > 0 && fee.Cmp(new(big.Int).Lsh(was, 1)) == 0 && time.Since(unix(since)) > time.Hour+5*time.Second, nil
}

func reportWanted(last feeReport, fee *big.Int, now time.Time) bool {
	if last.At == 0 || now.Sub(unix(last.At)) > reportLife {
		return true
	}
	diff := new(big.Int).Sub(fee, last.Fee)
	return diff.Abs(diff).Mul(diff, big.NewInt(10)).Cmp(last.Fee) > 0
}

// estimate is a delivery's gas on the other chain in STEEM, plus 10%.
func (l *feeLoop) estimate(weights []uint16) (*big.Int, error) {
	if l.coin == 0 || time.Since(l.coinAt) > priceLife {
		p, from, err := l.coinPrice()
		if err != nil {
			return nil, err
		}
		l.coin, l.coinFrom, l.coinAt = p, from, time.Now()
		l.messengerMu.Lock()
		l.shared.coin = p // the messenger works out with it what a transfer's fee pays for
		l.messengerMu.Unlock()
	}
	price, err := l.remote.GasPrice(l.ctx)
	if err != nil {
		return nil, err
	}
	return deliveryFee(price, l.coin, weights)
}

// gasOfDelivery follows collectSigs: a messenger takes the heaviest signatures.
func gasOfDelivery(weights []uint16) int64 {
	w := slices.Clone(weights)
	slices.Sort(w)
	sigs, total := 0, 0
	for i := len(w) - 1; i >= 0 && total < Threshold; i-- {
		total += int(w[i])
		sigs++
	}
	return int64(deliverGas + deliverGasPerKey*len(w) + deliverGasPerSig*sigs)
}

// deliveryFee turns a gas price in wei into the messenger fee in STEEM.
func deliveryFee(gasPrice *big.Int, coin float64, weights []uint16) (*big.Int, error) {
	if !(coin > 0) || math.IsInf(coin, 0) || gasPrice.Sign() <= 0 {
		return nil, fmt.Errorf("a gas price of %s at %v STEEM per coin makes no sense", gasPrice, coin)
	}
	wei := percent(percent(new(big.Int).Mul(gasPrice, big.NewInt(gasOfDelivery(weights))), sendPrice), messengerMargin)
	f := new(big.Float).Mul(new(big.Float).SetInt(wei), big.NewFloat(coin))
	fee, _ := f.Int(nil)
	fee.Add(fee, feeRound).Sub(fee, big.NewInt(1)).Div(fee, feeRound).Mul(fee, feeRound)
	return fee, nil
}

// ------------------------------------------------------------------ collecting

// setPayee is the one chore that needs the operator key: a stolen bridge key must
// not be able to redirect the fees.
func (l *feeLoop) setPayee() error {
	want := l.cfg.Payee
	if want == (common.Address{}) {
		want = l.operator
	}
	if time.Since(l.payeeAt) < 5*time.Minute {
		return nil
	}
	l.payeeAt = time.Now()
	now, err := feesRead[common.Address](l.ctx, l.hub, "payeeOf", l.operator)
	if err != nil || now == want {
		return err
	}
	if err := l.hub.send(l.ctx, l.cfg.OperatorKey, 50_000, maxTxGas, &feesABI, l.hub.Fees, "setPayee", want); err != nil {
		return err
	}
	l.log.Info("bridge: this validator's fees go to another address now", "payee", want)
	return nil
}

// claim collects this validator's fees, and takes turns collecting the treasury's.
func (l *feeLoop) claim(v *View, tokens map[uint32]TokenRow) error {
	if v.Paused || len(tokens) == 0 {
		return nil
	}
	treasury, err := feesRead[common.Address](l.ctx, l.hub, "treasury")
	if err != nil {
		return err
	}
	ids := tokenIDs(tokens)
	errs := []error{l.claimFor(l.operator, "this validator's", ids)}
	now := time.Now()
	order := rank(v.Active.Signers, "treasury "+now.UTC().Format(time.DateOnly))
	if who, _ := turn(order, now.UTC().Truncate(24*time.Hour), now, claimTurn); who == l.self(v) && treasury != l.operator {
		errs = append(errs, l.claimFor(treasury, "the treasury's", ids))
	}
	return errors.Join(errs...)
}

func (l *feeLoop) claimFor(account common.Address, whose string, ids []uint32) error {
	amounts, err := l.hub.Claimable(l.ctx, account, ids)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		key := fmt.Sprintf("%s %d", account, id)
		every, least := shareInterval, big.NewInt(1)
		if id == AssetSTEEM {
			least = claimMin
			if account == l.operator {
				every = claimInterval
			}
		}
		if amounts[id].Cmp(least) < 0 || time.Since(l.claimed[key]) < every {
			continue
		}
		l.claimed[key] = time.Now()
		if err := l.hub.Send(l.ctx, &hubABI, l.hub.Addr, "claimFees", account, id); err != nil {
			l.claimed[key] = time.Now().Add(10*time.Minute - every) // again in ten minutes
			errs = append(errs, err)
			continue
		}
		l.log.Info("bridge: collected "+whose+" fees", "amount", l.hub.Amount(l.ctx, id, amounts[id]))
	}
	return errors.Join(errs...)
}

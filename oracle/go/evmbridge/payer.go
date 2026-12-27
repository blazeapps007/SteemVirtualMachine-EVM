package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

const (
	// maxTries is how often this validator tries one payout before it tries only once a
	// day: some returns can never be paid, and anyone can make them.
	maxTries = 3
	onceADay = 24 * time.Hour
	// payTries is how many payouts are tried before the bridge is looked at again.
	payTries = 5
	// maxUnpaid is how many unpaid returns are remembered over a restart.
	maxUnpaid = 20_000
)

// payLoop sends finalized returns to their recipients. It runs beside the loop that
// watches BNB: a payout takes a block, and one that SteemVM refuses even longer.
type payLoop struct {
	*Runner
	ctx   context.Context
	retry map[string]backoff
	tries map[string]int         // payouts that were refused or lost
	bad   map[common.Address]int // the same by recipient
	page  int                    // where to go on, if there are more returns than fit into one look
}

func newPayLoop(ctx context.Context, r *Runner) *payLoop {
	return &payLoop{Runner: r, ctx: ctx, retry: map[string]backoff{}, tries: map[string]int{}, bad: map[common.Address]int{}}
}

func (r *Runner) runPayouts(ctx context.Context) {
	l := newPayLoop(ctx, r)
	for sleep(ctx, l.cfg.Interval) {
		if err := guarded(l.pass); err != nil && ctx.Err() == nil {
			r.logEvery("payouts", 30*time.Second, "bridge: paying returns failed", err)
		}
	}
}

// ---------------------------------------------- what both loops know about returns

// unpaid are the returns of one BNB contract that this oracle hasn't seen paid. True
// means final on SteemVM, so there's nothing left to confirm.
type unpaid map[uint64]bool

func (r *Runner) expectPayouts(minter common.Address, numbers ...uint64) {
	r.messengerMu.Lock()
	defer r.messengerMu.Unlock()
	u := r.unpaid[minter]
	if u == nil {
		u = unpaid{}
		r.unpaid[minter] = u
	}
	for _, n := range numbers {
		if _, ok := u[n]; !ok {
			u[n] = false
		}
	}
}

// settledReturn reports whether a return needs no more confirmations.
func (r *Runner) settledReturn(minter common.Address, n uint64) bool {
	r.messengerMu.Lock()
	defer r.messengerMu.Unlock()
	final, open := r.unpaid[minter][n]
	return final || !open
}

func (r *Runner) noteReturn(minter common.Address, n uint64, paid bool) {
	r.messengerMu.Lock()
	defer r.messengerMu.Unlock()
	if paid {
		delete(r.unpaid[minter], n)
	} else if _, ok := r.unpaid[minter][n]; ok {
		r.unpaid[minter][n] = true
	}
}

// unpaidNumbers lists them all, oldest first.
func (r *Runner) unpaidNumbers() map[string][]uint64 {
	r.messengerMu.Lock()
	defer r.messengerMu.Unlock()
	m := map[string][]uint64{}
	for minter, u := range r.unpaid {
		if ns := sortedKeys(u); len(ns) > 0 {
			m[minter.Hex()] = ns[max(0, len(ns)-maxUnpaid):]
		}
	}
	return m
}

// ----------------------------------------------------------------------- paying

func (l *payLoop) pass() error {
	l.messengerMu.Lock()
	v := l.shared.view
	l.messengerMu.Unlock()
	if v == nil || !v.started() || v.Retired || l.store.alarm() != "" {
		return nil
	}
	var errs []error
	tried := 0
	for minter, ns := range l.unpaidNumbers() {
		errs = append(errs, l.pay(v, common.HexToAddress(minter), ns, &tried))
	}
	return errors.Join(errs...)
}

// pay looks at the returns of one contract and pays those that are due.
func (l *payLoop) pay(v *View, minter common.Address, ns []uint64, tried *int) error {
	key := func(n uint64) string { return fmt.Sprintf("pay %s %d", minter, n) }
	// The hopeless ones wait for tomorrow, so they can't fill the page.
	ns = slices.DeleteFunc(ns, func(n uint64) bool { return time.Now().Before(l.retry[key(n)].until) })
	if len(ns) > manyOpen {
		if l.page >= len(ns) {
			l.page = 0
		}
		ns = ns[l.page:min(len(ns), l.page+manyOpen)]
		l.page += manyOpen
	}
	list, err := l.hub.ReturnStates(l.ctx, minter, ns)
	if err != nil {
		return err
	}
	var errs []error
	for i, st := range list {
		n, key := ns[i], key(ns[i])
		if st.Paid {
			l.done(minter, n, key)
			continue
		}
		if st.FinalizedAt == 0 {
			continue
		}
		l.noteReturn(minter, n, false)
		me := l.self(v)
		if v.Paused || me == (common.Address{}) {
			continue
		}
		if l.cfg.Unpayable != nil && l.cfg.Unpayable(st.To) {
			l.tomorrow(key)
			l.logEvery(key, onceADay, "bridge: a return can't be paid, its tokens stay locked",
				fmt.Errorf("return %d goes to %s, a system account of SteemVM that takes nothing", n, st.To))
			continue
		}
		if l.bad[st.To] >= maxTries { // others to the same recipient were lost
			l.tomorrow(key)
			continue
		}
		order := rankFirst(v.Active.Signers, key, st.FinalizedBy)
		if time.Since(unix(st.FinalizedAt)) < l.cfg.Turn*time.Duration(indexOf(order, me)) {
			continue
		}
		if *tried++; *tried > payTries || l.ctx.Err() != nil {
			return errors.Join(errs...)
		}
		err := l.hub.PayOut(l.ctx, minter, n)
		var onChain *OnChainError
		switch {
		case err == nil:
			l.log.Info("bridge: paid a return", "number", n, "to", st.To, "amount", l.hub.Amount(l.ctx, st.Asset, st.Amount))
			delete(l.bad, st.To)
			l.done(minter, n, key)
			continue
		case isRevert(err, "AlreadyDone"):
			l.done(minter, n, key)
			continue
		case errors.Is(err, errReserve):
			l.logEvery("reserve", 10*time.Minute, "bridge: no payouts from this validator", err)
			return errors.Join(errs...)
		case isRevert(err, "IsPaused", "NotValidator"): // the view is a moment old
			return errors.Join(errs...)
		case isRevert(err, "DailyLimitExceeded"):
			l.fail(key, time.Minute)
			l.logEvery(key, time.Hour, "bridge: a payout waits for the daily limit", err)
			continue
		case errors.As(err, &onChain), errors.Is(err, errNoResult), errors.Is(err, errNotMined): // it cost gas
			l.bad[st.To]++
			l.refused(key, 5*time.Minute)
		case isRevert(err): // e.g. a token that refuses the recipient
			l.refused(key, 30*time.Second)
		default: // the own node, most likely
			l.fail(key, 30*time.Second)
		}
		errs = append(errs, fmt.Errorf("return %d to %s: %w", n, st.To, err))
	}
	return errors.Join(errs...)
}

func (l *payLoop) done(minter common.Address, n uint64, key string) {
	l.noteReturn(minter, n, true)
	delete(l.retry, key)
	delete(l.tries, key)
}

func (l *payLoop) refused(key string, first time.Duration) {
	if l.tries[key]++; l.tries[key] >= maxTries {
		l.tomorrow(key)
	} else {
		l.fail(key, first)
	}
}

func (l *payLoop) tomorrow(key string) { l.retry[key] = backoff{until: time.Now().Add(onceADay)} }

func (l *payLoop) fail(key string, first time.Duration) { l.retry[key] = l.retry[key].longer(first) }

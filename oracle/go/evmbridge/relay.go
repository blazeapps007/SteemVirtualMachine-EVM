package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	relayInterval = 2 * time.Second
	// selfCarryAfter is how long a new relayer waits for a listed one to carry its
	// approval before it does so itself.
	selfCarryAfter = 10 * time.Minute
	// dropAfter gives a jailed validator time to come back before its relayer
	// entry is removed.
	dropAfter     = time.Hour
	claimInterval = time.Hour
)

// claimMin is the least a relayer collects at once (0.1 STEEM), so claiming
// never costs more than it brings.
var claimMin = big.NewInt(100_000_000_000_000_000)

// relayView is what the validator loop shares with the relay loop.
type relayView struct {
	view        *View
	tokens      map[uint32]TokenRow
	withdrawals map[uint64]Withdrawal
	actions     map[uint64]Action
}

func (r *Runner) shareView(v *View, tokens map[uint32]TokenRow) {
	r.relayMu.Lock()
	r.relay.view, r.relay.tokens = v, tokens
	r.relayMu.Unlock()
}

func (r *Runner) shareWithdrawals() {
	m := make(map[uint64]Withdrawal, len(r.openWithdraw))
	for k, v := range r.openWithdraw {
		m[k] = v
	}
	r.relayMu.Lock()
	r.relay.withdrawals = m
	r.relayMu.Unlock()
}

func (r *Runner) shareActions() {
	m := make(map[uint64]Action, len(r.openActions))
	for k, v := range r.openActions {
		m[k] = v
	}
	r.relayMu.Lock()
	r.relay.actions = m
	r.relayMu.Unlock()
}

// relayLoop carries signed messages to BNB and looks after this validator's
// relayer entry. It never signs for the bridge and never blocks the loop that
// does.
type relayLoop struct {
	*Runner
	ctx context.Context

	v         *View
	relayers  map[common.Address]RelayerInfo
	remoteSet common.Hash
	set       SetData

	balances  map[common.Address]*big.Int
	balanceAt time.Time

	items     map[string]*relayItem
	wait      map[string]backoff
	unbonded  map[common.Address]time.Time
	queue     map[string]queueEntry
	setSince  time.Time // when a set update was first needed
	claimedAt time.Time

	lastNonce uint64
	lastPrice *big.Int
}

// relayItem is what this relayer remembers about one message.
type relayItem struct {
	start  time.Time      // when turns began
	first  common.Address // goes first, after a dropped block
	seen   common.Address // who delivered it, as far as BNB's latest block says
	missed int
}

func (r *Runner) runRelayer(ctx context.Context) {
	l := &relayLoop{
		Runner: r, ctx: ctx, items: map[string]*relayItem{}, wait: map[string]backoff{},
		unbonded: map[common.Address]time.Time{}, queue: map[string]queueEntry{},
	}
	for sleep(ctx, relayInterval) {
		if err := l.pass(); err != nil && ctx.Err() == nil {
			r.logEvery("relay", 30*time.Second, "bridge relayer pass failed", err)
		}
	}
}

func (l *relayLoop) pass() error {
	l.relayMu.Lock()
	s := l.relay
	l.relayMu.Unlock()
	if l.v = s.view; l.v == nil || !l.v.started() || l.v.Retired || len(l.remote.Names()) == 0 {
		return nil
	}
	alarmed := l.store.alarm() != ""
	var err error
	if l.relayers, err = l.hub.Relayers(l.ctx); err != nil {
		return err
	}
	var errs []error
	if l.v.member(l.hub.Self) && !alarmed {
		errs = append(errs, l.membership(s.actions), l.dropUnbonded(), l.startSetUpdate(), l.applyVotes(s), l.claim())
	}
	me := l.relayers[l.operator]
	if !l.cfg.Relayer || (me.Status != relayerListed && me.Status != relayerPending) {
		return errors.Join(errs...)
	}
	return errors.Join(append(errs, l.carry(me, s, alarmed))...)
}

// ------------------------------------------------------------- its own listing

// membership keeps the relayer entry in line with oracle/.env.
func (l *relayLoop) membership(actions map[uint64]Action) error {
	me := l.relayers[l.operator]
	stale := func() bool { // its request ran out of time
		if me.OpenNonce == nil || me.OpenNonce.Sign() == 0 {
			return true
		}
		n := me.OpenNonce.Uint64()
		a, ok := actions[n]
		if !ok { // newer than the shared list, or finished long ago
			var err error
			if a, err = l.hub.Action(l.ctx, n); err != nil {
				return false
			}
		}
		return finished(a)
	}
	if !l.cfg.Relayer {
		if me.Status == relayerNone || (me.Status == relayerLeaving && !stale()) || !l.due("leave") {
			return nil
		}
		return l.hubTx("leave", "leaveRelayer", "bridge: leaving the relayer list")
	}
	payee := l.cfg.RelayerPayee
	if payee == (common.Address{}) {
		payee = l.operator
	}
	switch me.Status {
	case relayerLeaving:
		return nil
	case relayerListed, relayerPending:
		if me.MinFee.Cmp(l.cfg.RelayerMinFee) == 0 && me.Payee == payee && (me.Status == relayerListed || !stale()) {
			return nil
		}
	}
	if !l.due("register") {
		return nil
	}
	if me.Status != relayerListed {
		need, err := hubRead[*big.Int](l.ctx, l.hub, "relayerMinBalance")
		if err != nil {
			return err
		}
		have, err := l.remote.Balance(l.ctx, l.operator)
		if err != nil {
			return err
		}
		if have.Cmp(need) < 0 {
			l.postpone("register", time.Minute)
			l.logEvery("low", 10*time.Minute, "bridge relayer: send the gas coin of the other chain to this address",
				fmt.Errorf("%s holds %s, needs %s", l.operator, Units(have), Units(need)))
			return nil
		}
	}
	return l.hubTx("register", "registerRelayer", "bridge: asked to be a relayer", l.cfg.RelayerMinFee, payee)
}

// hubTx sends a chore to the hub and retries it later if it fails.
func (l *relayLoop) hubTx(key, method, msg string, args ...any) error {
	err := l.hub.Send(l.ctx, &hubABI, l.hub.Addr, method, args...)
	if err != nil {
		l.postpone(key, 30*time.Second)
		return err
	}
	delete(l.wait, key)
	l.log.Info(msg)
	return nil
}

func (l *relayLoop) due(key string) bool { return time.Now().After(l.wait[key].until) }

func (l *relayLoop) postpone(key string, first time.Duration) {
	b := l.wait[key]
	b.wait = min(max(first, 2*b.wait), time.Hour)
	b.until = time.Now().Add(b.wait)
	l.wait[key] = b
}

// myTurn is for jobs on SteemVM any member may do: one after the other, so they
// don't all pay for the same thing.
func (l *relayLoop) myTurn(key string, since time.Time) bool {
	who, left := turn(rank(l.v.Active.Signers, key), since, time.Now(), l.cfg.Turn)
	return who == l.hub.Self && left > l.cfg.Turn/3
}

func (l *relayLoop) dropUnbonded() error {
	var errs []error
	for a, info := range l.relayers {
		if info.Status != relayerListed && info.Status != relayerPending {
			delete(l.unbonded, a)
			continue
		}
		bonded, err := setsRead[bool](l.ctx, l.hub, "bonded", a)
		if err != nil {
			return err
		}
		if bonded {
			delete(l.unbonded, a)
			continue
		}
		since, ok := l.unbonded[a]
		if !ok {
			since = time.Now()
			l.unbonded[a] = since
		}
		key := "drop " + a.Hex()
		if l.due(key) && l.myTurn(key, since.Add(dropAfter)) {
			errs = append(errs, l.hubTx(key, "dropRelayer", "bridge: removing a relayer whose validator left", a))
		}
	}
	return errors.Join(errs...)
}

// startSetUpdate asks the hub to compute new weights once stake has moved.
func (l *relayLoop) startSetUpdate() error {
	if l.v.Paused || !l.due("start set") {
		return nil
	}
	needed, err := setsRead[bool](l.ctx, l.hub, "updateNeeded")
	if err != nil {
		return err
	}
	if !needed {
		l.setSince = time.Time{}
		return nil
	}
	if l.setSince.IsZero() {
		l.setSince = time.Now()
	}
	last, err := setsRead[*big.Int](l.ctx, l.hub, "lastChange")
	if err != nil {
		return err
	}
	gap, err := hubRead[*big.Int](l.ctx, l.hub, "setInterval")
	if err != nil {
		return err
	}
	wait := time.Duration(gap.Int64()) * time.Second
	if l.relayers[l.operator].Status != relayerListed {
		wait *= 2 // the safety net, if no relayer does it
	}
	from := unix(last.Uint64()).Add(wait + 5*time.Second)
	if l.setSince.After(from) {
		from = l.setSince
	}
	if !l.myTurn(fmt.Sprintf("start set %d", l.v.Active.Nonce+1), from) {
		return nil
	}
	err = l.hubTx("start set", "startSetUpdate", "bridge: stake changed, started a validator-set update")
	if isRevert(err, "TooEarly", "NoChange") {
		return nil // somebody else just did it
	}
	return err
}

// applyVotes puts passed votes into effect on SteemVM.
func (l *relayLoop) applyVotes(s relayView) error {
	pausedAt, err := hubRead[uint64](l.ctx, l.hub, "pausedAt")
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		key := fmt.Sprintf("apply %d", n)
		switch a.Kind {
		case KindPause, KindAddRelayer, KindRemoveRelayer, KindMigrate, KindAddToken:
			continue // nothing to apply here
		}
		if a.PassedAt == 0 || a.Applied || !l.due(key) || !l.myTurn(key, unix(a.PassedAt)) {
			continue
		}
		if a.Kind == KindSetCap || a.Kind == KindSetDailyLimit {
			raise, err := l.raises(a)
			if err != nil {
				return err
			}
			if raise && ((!a.Carried && !l.fromRemote(s, a)) || pausedAt >= a.PassedAt) {
				// The chain that pays out goes first, so nothing is locked for a transfer it
				// would refuse: BNB for tokens from SteemVM. A pause cancels the raises before it.
				continue
			}
		}
		err := l.hubTx(key, "applyVote", fmt.Sprintf("bridge: applied vote %d (%s) on SteemVM", n, KindName(a.Kind)), bigU(n))
		switch {
		case isRevert(err, "AlreadyDone", "Expired", "NotPaused"):
			l.wait[key] = backoff{until: time.Now().Add(24 * time.Hour)}
		case isRevert(err, "TooEarly", "IsPaused"):
			l.wait[key] = backoff{until: time.Now().Add(time.Minute)}
		case err != nil:
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// fromRemote reports whether an action is about a token whose home is BNB.
func (l *relayLoop) fromRemote(s relayView, a Action) bool {
	return s.tokens[targetAsset(a.Target)].Info.ChainId == l.hub.RemoteChainID
}

func (l *relayLoop) raises(a Action) (bool, error) {
	method := "capOf"
	if a.Kind == KindSetDailyLimit {
		method = "dailyLimitOf"
	}
	cur, err := custodyRead[*big.Int](l.ctx, l.hub, method, targetAsset(a.Target))
	if err != nil {
		return false, err
	}
	return a.Value.Cmp(cur) > 0, nil
}

func (l *relayLoop) claim() error {
	me := l.relayers[l.operator]
	if l.v.Paused || me.Owed == nil || me.Owed.Cmp(claimMin) < 0 || time.Since(l.claimedAt) < claimInterval {
		return nil
	}
	l.claimedAt = time.Now()
	return l.hubTx("claim", "claimFees", "bridge: collected "+Units(me.Owed)+" STEEM in relay fees", l.operator)
}

// --------------------------------------------------------------- carrying to BNB

// job is one transaction a relayer could send to BNB.
type job struct {
	key    string
	what   string
	since  time.Time
	fee    *big.Int // nil: open to every relayer
	self   bool     // carrying its own approval
	urgent bool     // a pause: every relayer sends it at once, a wasted fee is worth it
	waits  bool     // an unpause: BNB refuses less than 90% until its wait is over
	needed func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error)
	pack   func() ([]byte, error)
}

var (
	errNoSigs = errors.New("not enough signatures for BNB's current set yet")
	errBudget = errors.New("today's gas budget is used up (ORACLE_RELAYER_MAX_BNB_PER_DAY)")
)

func (l *relayLoop) carry(me RelayerInfo, s relayView, alarmed bool) error {
	jobs, err := l.jobs(me, s, alarmed)
	if err != nil {
		return err
	}
	l.forget(jobs)
	if len(jobs) == 0 {
		return nil
	}
	if err := l.refreshBalances(); err != nil {
		return err
	}
	var errs []error
	for _, j := range jobs {
		if l.ctx.Err() != nil {
			return nil
		}
		if err := l.tryJob(me, j); err != nil {
			if errors.Is(err, errNoSigs) {
				l.postpone(j.key, 5*time.Second)
				continue
			}
			if errors.Is(err, errBudget) {
				l.logEvery("budget", time.Hour, "bridge relayer stopped for today", err)
				return nil
			}
			if j.urgent {
				l.wait[j.key] = backoff{until: time.Now().Add(3 * time.Second)}
			} else {
				l.postpone(j.key, 15*time.Second)
			}
			errs = append(errs, fmt.Errorf("%s: %w", j.what, err))
		}
	}
	return errors.Join(errs...)
}

// jobs lists everything that's ready for BNB, most urgent first.
func (l *relayLoop) jobs(me RelayerInfo, s relayView, alarmed bool) ([]job, error) {
	var pauses, sets, others, transfers []job
	listed := me.Status == relayerListed
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		if a.PassedAt == 0 || a.Carried || !remoteKind(a.Kind) {
			continue
		}
		if (a.Kind == KindSetCap || a.Kind == KindSetDailyLimit) && !a.Applied && l.fromRemote(s, a) {
			continue // SteemVM pays these out, so it goes first
		}
		if a.Kind == KindAddToken && l.v.Paused {
			continue // BNB lists nothing while paused
		}
		own := a.Kind == KindAddRelayer && a.Target == l.operator
		if !listed && !own {
			continue
		}
		if a.Kind == KindPause {
			pauses = append(pauses, l.actionJob(n, a, false))
		} else if !alarmed {
			others = append(others, l.actionJob(n, a, !listed))
		}
	}
	if !listed || alarmed {
		return append(pauses, others...), nil
	}
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		if a.PassedAt == 0 || (a.Kind != KindSetCap && a.Kind != KindSetDailyLimit && a.Kind != KindMigrate) {
			continue
		}
		ready, err := l.readyAt(n)
		if err != nil {
			return nil, err
		}
		if !ready.IsZero() && time.Now().After(ready) {
			others = append(others, l.applyJob(n, a, ready))
		}
	}
	if l.v.Pending.Nonce == l.v.Active.Nonce+1 && !l.v.Paused {
		j, err := l.setJob()
		if err != nil {
			return nil, err
		}
		if j != nil {
			sets = append(sets, *j)
		}
	}
	if !l.v.Paused {
		for _, id := range sortedKeys(s.withdrawals) {
			w := s.withdrawals[id]
			if w.Fee.Cmp(me.MinFee) < 0 {
				continue
			}
			j, err := l.deliverJob(id, w)
			if err != nil {
				return nil, err
			}
			if j != nil {
				transfers = append(transfers, *j)
			}
		}
	}
	return append(append(append(pauses, sets...), others...), transfers...), nil
}

// signed collects the signatures for a message, in the form BNB wants.
func (l *relayLoop) signed(structHash common.Hash, need int) ([]Sig, error) {
	digest := Digest(l.v.Domain, structHash)
	who, sigs, _, err := l.hub.Signatures(l.ctx, digest)
	if err != nil {
		return nil, err
	}
	out, weight := collectSigs(l.set, digest, who, sigs, need)
	if weight < min(need, Threshold) {
		return nil, errNoSigs
	}
	return out, nil
}

func (l *relayLoop) deliverJob(id uint64, w Withdrawal) (*job, error) {
	h := HashDeliver(bigU(id), w.Asset, w.To, w.Amount)
	key := fmt.Sprintf("deliver %s %d", l.v.Minter, id)
	since := time.Time{}
	if it := l.items[key]; it != nil {
		since = it.start
	} else {
		_, _, at, err := l.hub.Signatures(l.ctx, Digest(l.v.Domain, h))
		if err != nil || at == 0 {
			return nil, err
		}
		since = unix(at)
	}
	return &job{
		key: key, since: since, fee: w.Fee,
		what: fmt.Sprintf("transfer %d (%s)", id, l.hub.Amount(l.ctx, w.Asset, w.Amount)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			d, err := read1[bool](ctx, c, &minterABI, l.v.Minter, nil, "delivered", bigU(id))
			if err != nil || !d {
				return !d, common.Address{}, err
			}
			who, err := deliveredBy(ctx, c, l.v.Minter, id)
			return false, who, err
		},
		pack: func() ([]byte, error) {
			sigs, err := l.signed(h, Threshold)
			if err != nil {
				return nil, err
			}
			return minterABI.Pack("deliver", bigU(id), w.Asset, w.To, w.Amount, l.set.set(), sigs)
		},
	}, nil
}

// deliveredBy finds who carried a recent delivery; zero if it's an old one.
func deliveredBy(ctx context.Context, c *ethclient.Client, minter common.Address, id uint64) (common.Address, error) {
	n, err := read1[*big.Int](ctx, c, &minterABI, minter, nil, "deliveryCount")
	if err != nil {
		return common.Address{}, err
	}
	from := max(0, n.Int64()-pageSize)
	list, err := read1[[]Delivery](ctx, c, &minterABI, minter, nil, "deliveriesFrom", big.NewInt(from), big.NewInt(pageSize))
	for _, d := range list {
		if d.Id.Cmp(bigU(id)) == 0 {
			return d.Relayer, err
		}
	}
	return common.Address{}, err
}

func (l *relayLoop) setJob() (*job, error) {
	next := l.v.Pending.set()
	h := HashSet(next)
	_, _, at, err := l.hub.Signatures(l.ctx, Digest(l.v.Domain, h))
	if err != nil || at == 0 {
		return nil, err
	}
	return &job{
		key: "set " + l.v.PendingHash.Hex(), since: unix(at), what: fmt.Sprintf("validator set %d", next.Nonce),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			n, err := read1[uint64](ctx, c, &minterABI, l.v.Minter, nil, "setNonce")
			if err != nil || n < next.Nonce {
				return n < next.Nonce, common.Address{}, err
			}
			who, err := read1[common.Address](ctx, c, &minterABI, l.v.Minter, nil, "setCarrier")
			return false, who, err
		},
		pack: func() ([]byte, error) {
			sigs, err := l.signed(h, Threshold)
			if err != nil {
				return nil, err
			}
			return minterABI.Pack("updateValidatorSet", next, l.set.set(), sigs)
		},
	}, nil
}

func (l *relayLoop) actionJob(n uint64, a Action, self bool) job {
	since := unix(a.PassedAt)
	if self {
		since = since.Add(selfCarryAfter)
	}
	return job{
		key: fmt.Sprintf("action %s %d", l.v.Minter, n), since: since, self: self,
		urgent: a.Kind == KindPause, waits: a.Kind == KindUnpause,
		what: fmt.Sprintf("action %d (%s)", n, KindName(a.Kind)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "carried", bigU(n))
			if err != nil {
				return false, common.Address{}, err
			}
			if who := out[0].(common.Address); who != (common.Address{}) {
				return false, who, nil
			}
			// A newer action about the same thing makes this one obsolete.
			last, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lastNonce", [32]byte(actionGroup(a.Kind, a.Target)))
			if err != nil {
				return false, common.Address{}, err
			}
			return last.Cmp(bigU(n)) < 0, common.Address{}, nil
		},
		pack: func() ([]byte, error) {
			need := Threshold
			switch a.Kind {
			case KindPause:
				need = PauseThreshold
			case KindUnpause:
				need = TotalWeight // all there are: 9000 skips the wait
			}
			sigs, err := l.signed(HashAction(bigU(n), a.Kind, a.Target, a.Value), need)
			if err != nil {
				return nil, err
			}
			set := l.set.set()
			switch a.Kind {
			case KindPause:
				return minterABI.Pack("pause", bigU(n), set, sigs)
			case KindUnpause:
				return minterABI.Pack("unpause", bigU(n), set, sigs)
			case KindAddRelayer:
				return minterABI.Pack("addRelayer", bigU(n), a.Target, set, sigs)
			case KindRemoveRelayer:
				return minterABI.Pack("removeRelayer", bigU(n), a.Target, set, sigs)
			case KindMigrate:
				return minterABI.Pack("migrate", bigU(n), a.Target, set, sigs)
			case KindAddToken:
				t, err := l.hub.TokenInfo(l.ctx, targetAsset(a.Target))
				if err != nil {
					return nil, err
				}
				return minterABI.Pack("addToken", bigU(n), targetAsset(a.Target), t, set, sigs)
			}
			return minterABI.Pack("queueSetting", bigU(n), a.Kind, a.Target, a.Value, set, sigs)
		},
	}
}

// queueEntry is when a raise or migration waiting on BNB may be finished; zero if
// nothing waits.
type queueEntry struct {
	ready, readAt time.Time
}

// readyAt reads that from two providers. It hardly ever changes, so it's cached.
func (l *relayLoop) readyAt(n uint64) (time.Time, error) {
	key := fmt.Sprintf("%s %d", l.v.Minter, n)
	e, ok := l.queue[key]
	if ok && (time.Since(e.readAt) < time.Minute || (!e.ready.IsZero() && time.Now().Before(e.ready))) {
		return e.ready, nil
	}
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (uint64, error) {
		out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "queued", bigU(n))
		if err != nil {
			return 0, err
		}
		paused, err := read1[uint64](ctx, c, &minterABI, l.v.Minter, nil, "pausedAt")
		if err != nil {
			return 0, err
		}
		if out[0].(uint8) != KindMigrate && paused >= out[2].(uint64) {
			return 0, nil // a pause cancelled it
		}
		return out[3].(uint64), nil
	})
	if err != nil {
		return time.Time{}, err
	}
	e = queueEntry{readAt: time.Now()}
	if min(got[0], got[1]) != 0 {
		e.ready = unix(max(got[0], got[1])).Add(5 * time.Second)
	}
	l.queue[key] = e
	return e.ready, nil
}

// applyJob finishes a raise or migration once its wait on BNB is over.
func (l *relayLoop) applyJob(n uint64, a Action, ready time.Time) job {
	return job{
		key: fmt.Sprintf("apply %s %d", l.v.Minter, n), since: ready,
		what: fmt.Sprintf("action %d (%s) after its wait", n, KindName(a.Kind)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "queued", bigU(n))
			if err != nil {
				return false, common.Address{}, err
			}
			return out[3].(uint64) != 0, common.Address{}, nil
		},
		pack: func() ([]byte, error) { return minterABI.Pack("applySetting", bigU(n)) },
	}
}

// actionGroup mirrors BridgeMinter._group.
func actionGroup(kind uint8, target common.Address) common.Hash {
	switch kind {
	case KindUnpause:
		kind = KindPause
	case KindRemoveRelayer:
		kind = KindAddRelayer
	case KindMigrate:
		target = common.Address{}
	}
	return hashWords(uint64(kind), target)
}

func (l *relayLoop) forget(jobs []job) {
	open := map[string]bool{}
	for _, j := range jobs {
		open[j.key] = true
	}
	for k := range l.items {
		if !open[k] {
			delete(l.items, k)
			delete(l.wait, k)
		}
	}
}

// turn returns whose turn it is and how long it still lasts. Turns repeat in the
// same order, so at any moment only one relayer may send.
func turn(order []common.Address, start, now time.Time, length time.Duration) (common.Address, time.Duration) {
	if len(order) == 0 || now.Before(start) {
		return common.Address{}, 0
	}
	since := now.Sub(start)
	return order[int(since/length)%len(order)], length - since%length
}

func (l *relayLoop) tryJob(me RelayerInfo, j job) error {
	it := l.items[j.key]
	if it == nil {
		it = &relayItem{start: j.since}
		l.items[j.key] = it
	}
	if !l.due(j.key) {
		return nil
	}
	left := l.cfg.Turn
	if it.seen != (common.Address{}) {
		// Already on BNB: only watch that its block isn't dropped, until SteemVM knows.
	} else if j.urgent {
		// No turns.
	} else if !j.self {
		var who common.Address
		who, left = turn(rankFirst(l.eligible(j.fee), j.key, it.first), it.start, time.Now(), l.cfg.Turn)
		if who != l.operator || left < l.cfg.Turn/3 {
			return nil // somebody else's turn, or too late to finish in mine
		}
	} else if time.Now().Before(it.start) {
		n, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (*big.Int, error) {
			return read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "relayerCount")
		})
		if err != nil || n[0].Sign() != 0 || n[1].Sign() != 0 {
			return err // a listed relayer goes first
		}
	}

	// Two providers must both say it's still needed. A delivery in ANY block, final
	// or not, is enough to stand down.
	type answer struct {
		needed bool
		who    common.Address
	}
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (answer, error) {
		n, who, err := j.needed(ctx, c)
		return answer{n, who}, err
	})
	if err != nil {
		return err
	}
	if !got[0].needed || !got[1].needed {
		for _, g := range got {
			if g.who != (common.Address{}) {
				it.seen = g.who
			}
		}
		it.missed = 0
		l.wait[j.key] = backoff{until: time.Now().Add(l.cfg.Turn / 2)}
		return nil
	}
	if it.seen != (common.Address{}) { // it was there and is gone: a dropped block
		if it.missed++; it.missed < 2 {
			return nil // or a provider that's a little behind: look again
		}
		it.first, it.seen, it.missed, it.start = it.seen, common.Address{}, 0, time.Now()
		l.log.Info("bridge relayer: a block with "+j.what+" was dropped", "goes_first", it.first)
		return nil
	}
	if err := l.refreshSet(); err != nil {
		return err
	}
	data, err := j.pack()
	if err != nil {
		return err
	}
	mined, err := l.sendRemote(data, left-l.cfg.Turn/6)
	if mined {
		it.seen = l.operator
		delete(l.wait, j.key)
		l.log.Info("bridge relayer: carried "+j.what, "chain", l.hub.RemoteChainID)
	}
	if j.urgent && isRevert(err, "StaleNonce") {
		return nil // another relayer's pause was first
	}
	if j.waits && isRevert(err, "NotEnoughWeight") { // refused by the simulation, so it cost nothing
		l.wait[j.key] = backoff{until: time.Now().Add(time.Minute)}
		return nil
	}
	return err
}

// eligible lists the relayers that take turns: listed, accept the fee and can
// pay for gas.
func (l *relayLoop) eligible(fee *big.Int) []common.Address {
	var out []common.Address
	for a, info := range l.relayers {
		b := l.balances[a]
		if info.Status == relayerListed && b != nil && (fee == nil || fee.Cmp(info.MinFee) >= 0) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cmp(out[j]) < 0 })
	return out
}

// refreshBalances keeps only relayers with enough gas money.
func (l *relayLoop) refreshBalances() error {
	if time.Since(l.balanceAt) < time.Minute {
		return nil
	}
	need, err := hubRead[*big.Int](l.ctx, l.hub, "relayerMinBalance")
	if err != nil {
		return err
	}
	m := map[common.Address]*big.Int{}
	for a, info := range l.relayers {
		if info.Status != relayerListed {
			continue
		}
		b, err := l.remote.Balance(l.ctx, a)
		if err != nil {
			return err
		}
		if b.Cmp(need) >= 0 {
			m[a] = b
		} else if a == l.operator {
			l.logEvery("low", 10*time.Minute, "bridge relayer: skipped until this address is topped up",
				fmt.Errorf("%s holds %s, needs %s", a, Units(b), Units(need)))
		}
	}
	l.balances, l.balanceAt = m, time.Now()
	return nil
}

// refreshSet loads the validator set BNB holds right now.
func (l *relayLoop) refreshSet() error {
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (common.Hash, error) {
		h, err := read1[[32]byte](ctx, c, &minterABI, l.v.Minter, nil, "setHash")
		return h, err
	})
	if err != nil {
		return err
	}
	for _, h := range got {
		if h == l.remoteSet {
			continue
		}
		set, err := l.hub.Set(l.ctx, h)
		if err != nil {
			return err
		}
		if set.Nonce > l.set.Nonce { // the newer one, if a provider is behind
			l.set, l.remoteSet = set, h
		}
	}
	if l.set.Nonce == 0 {
		return errors.New("BNB holds a validator set SteemVM doesn't know")
	}
	return nil
}

// sendRemote simulates and sends one transaction with the operator key, raises
// its gas price if it isn't mined halfway, and waits until time runs out. Nonces
// are always the next unmined one, so a stuck transaction gets replaced.
func (l *relayLoop) sendRemote(data []byte, wait time.Duration) (bool, error) {
	to := l.v.Minter
	call := ethereum.CallMsg{From: l.operator, To: &to, Data: data}
	if _, err := l.remote.CallContract(l.ctx, call, nil); err != nil {
		return false, fmt.Errorf("simulation: %w", err)
	}
	type info struct {
		nonce, gas uint64
		price      *big.Int
	}
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (info, error) {
		var i info
		var err error
		if i.nonce, err = c.NonceAt(ctx, l.operator, nil); err != nil {
			return i, err
		}
		if i.price, err = c.SuggestGasPrice(ctx); err != nil {
			return i, err
		}
		i.gas, err = c.EstimateGas(ctx, call)
		if err != nil {
			return i, explain(err)
		}
		return i, nil
	})
	if err != nil {
		return false, err
	}
	nonce, gas, price := max(got[0].nonce, got[1].nonce), max(got[0].gas, got[1].gas), got[0].price
	if got[1].price.Cmp(price) > 0 {
		price = got[1].price
	}
	gas += gas / 4
	price = percent(price, 115)
	if l.lastPrice != nil && nonce == l.lastNonce { // replaces one that never got mined
		if bump := percent(l.lastPrice, 125); bump.Cmp(price) > 0 {
			price = bump
		}
	}
	start := time.Now()
	var hashes []common.Hash
	send := func() error {
		if !l.store.allowed(new(big.Int).Mul(price, bigU(gas)), l.cfg.RelayerMaxCost) {
			return errBudget
		}
		tx, err := types.SignNewTx(l.cfg.OperatorKey, types.LatestSignerForChainID(bigU(l.hub.RemoteChainID)),
			&types.LegacyTx{Nonce: nonce, GasPrice: price, Gas: gas, To: &to, Data: data})
		if err != nil {
			return err
		}
		if err := l.remote.Send(l.ctx, tx); err != nil {
			if strings.Contains(err.Error(), "underpriced") { // one from before a restart is stuck
				l.lastNonce, l.lastPrice = nonce, percent(price, 150)
			}
			return err
		}
		l.lastNonce, l.lastPrice = nonce, price
		hashes = append(hashes, tx.Hash())
		return nil
	}
	if err := send(); err != nil {
		return false, err
	}
	bumped := false
	for time.Since(start) < wait {
		if !sleep(l.ctx, time.Second) {
			return false, nil
		}
		for _, h := range hashes {
			r := l.receipt(h)
			if r == nil {
				continue
			}
			cost := new(big.Int).Mul(price, bigU(r.GasUsed))
			if r.EffectiveGasPrice != nil {
				cost.Mul(r.EffectiveGasPrice, bigU(r.GasUsed))
			}
			if err := l.store.spend(cost); err != nil {
				return true, err
			}
			l.lastPrice = nil
			if r.Status != types.ReceiptStatusSuccessful {
				return false, fmt.Errorf("transaction %s failed", h)
			}
			l.log.Info("bridge relayer: mined", "tx", h, "block", r.BlockNumber, "gas_cost", Units(cost))
			return true, nil
		}
		if !bumped && time.Since(start) > wait/2 {
			bumped = true
			price = percent(price, 125)
			if err := send(); err != nil {
				l.logEvery("bump", time.Minute, "bridge relayer: could not raise the gas price", err)
			}
		}
	}
	return false, fmt.Errorf("%s: %w", hashes[0], errNotMined)
}

// receipt asks all providers in turn; nil if none has it.
func (l *relayLoop) receipt(h common.Hash) *types.Receipt {
	providers, _ := l.remote.order()
	for i, p := range providers {
		if i == 2 {
			break
		}
		ctx, cancel := context.WithTimeout(l.ctx, remoteTimeout)
		r, err := l.remote.client(p).TransactionReceipt(ctx, h)
		cancel()
		if err == nil {
			return r
		}
	}
	return nil
}

func percent(v *big.Int, p int64) *big.Int {
	x := new(big.Int).Mul(v, big.NewInt(p))
	return x.Div(x, big.NewInt(100)).Add(x, big.NewInt(1))
}

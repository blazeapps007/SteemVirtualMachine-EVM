package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	messengerInterval = 2 * time.Second
	// selfCarryAfter is how long a new messenger waits for a listed one to carry its
	// approval before it does so itself.
	selfCarryAfter = 10 * time.Minute
	// dropAfter gives a jailed validator time to come back before its messenger
	// entry is removed.
	dropAfter = time.Hour
	// retrySetAfter is how long the validators get to sign a set before somebody else
	// may start another (SvmBridgeSets.RETRY_AFTER).
	retrySetAfter = time.Hour
	listCheck     = 5 * time.Minute
)

// messengerView is what the validator loop shares with the loops beside it.
type messengerView struct {
	view        *View
	tokens      map[uint32]TokenRow
	withdrawals map[uint64]Withdrawal
	actions     map[uint64]Action
	coin        float64 // STEEM per gas coin of the other chain; 0 = not known

	bnbOf common.Address // the BNB contract bnb is about
	bnb   *bnbView       // nil until two providers agreed
}

// shareBNB remembers BNB's state. While the providers differ, the last one they
// agreed on stays.
func (r *Runner) shareBNB(minter common.Address, b *bnbView) {
	r.messengerMu.Lock()
	defer r.messengerMu.Unlock()
	if b != nil || r.shared.bnbOf != minter {
		r.shared.bnbOf, r.shared.bnb = minter, b
	}
}

func (r *Runner) shareView(v *View, tokens map[uint32]TokenRow) {
	r.messengerMu.Lock()
	r.shared.view, r.shared.tokens = v, tokens
	r.messengerMu.Unlock()
}

func (r *Runner) shareWithdrawals() {
	m := make(map[uint64]Withdrawal, len(r.openWithdraw))
	for k, v := range r.openWithdraw {
		m[k] = v
	}
	r.messengerMu.Lock()
	r.shared.withdrawals = m
	r.messengerMu.Unlock()
}

func (r *Runner) shareActions() {
	m := make(map[uint64]Action, len(r.openActions))
	for k, v := range r.openActions {
		m[k] = v
	}
	r.messengerMu.Lock()
	r.shared.actions = m
	r.messengerMu.Unlock()
}

// messengerLoop carries signed messages to BNB and looks after this validator's
// messenger entry. It never signs for the bridge and never blocks the loop that
// does.
type messengerLoop struct {
	*Runner
	ctx context.Context

	v          *View
	coin       float64
	messengers map[common.Address]MessengerInfo
	remoteSet  common.Hash
	set        SetData

	balances   map[common.Address]*big.Int
	balanceAt  time.Time
	balanceFor []common.Address // who was listed then

	items    map[string]*messengerItem
	wait     map[string]backoff
	unbonded map[common.Address]time.Time
	listedAt time.Time // when BNB's list was last compared with SteemVM's
	unlisted bool      // BNB didn't list this messenger then
	queue    map[string]queueEntry
	setSince time.Time // when a set update was first needed

	last  map[common.Address]lastTx // per sending key
	debts []debt                    // transactions nobody saw being mined yet
}

// debt is a transaction that may still be mined and then has to go into the budget.
type debt struct {
	hashes []common.Hash // with different gas prices; only one can be mined
	purse  purse
	at     time.Time
}

// lastTx is the newest transaction of a key, in case it has to be replaced.
type lastTx struct {
	nonce uint64
	price *big.Int
}

// messengerItem is what this messenger remembers about one message.
type messengerItem struct {
	start  time.Time      // when turns began
	first  common.Address // goes first, after a dropped block
	seen   common.Address // who delivered it, as far as BNB's latest block says
	missed int
}

func (r *Runner) runMessenger(ctx context.Context) {
	l := &messengerLoop{
		Runner: r, ctx: ctx, items: map[string]*messengerItem{}, wait: map[string]backoff{},
		unbonded: map[common.Address]time.Time{}, queue: map[string]queueEntry{},
		last: map[common.Address]lastTx{},
	}
	for sleep(ctx, messengerInterval) {
		if err := guarded(l.pass); err != nil && ctx.Err() == nil {
			r.logEvery("messenger", 30*time.Second, "bridge messenger pass failed", err)
		}
	}
}

func (l *messengerLoop) pass() error {
	l.messengerMu.Lock()
	s := l.shared
	l.messengerMu.Unlock()
	if l.v = s.view; l.v == nil || !l.v.started() || l.v.Retired || len(l.remote.Names()) == 0 {
		return nil
	}
	l.coin = s.coin
	l.settleDebts()
	alarmed := l.store.alarm() != ""
	var err error
	if l.messengers, err = l.hub.Messengers(l.ctx); err != nil {
		return err
	}
	var errs []error
	if l.self(l.v) != (common.Address{}) && !alarmed {
		errs = append(errs, l.membership(s.actions), l.dropUnbonded(), l.applyVotes(s))
	}
	if !alarmed || l.v.Paused { // that's how stolen keys get replaced
		errs = append(errs, l.startSetUpdate(s))
	}
	return errors.Join(append(errs, l.carry(l.messengers[l.operator], s, alarmed))...)
}

// ------------------------------------------------------------- its own listing

// membership keeps the messenger entry in line with oracle/.env.
func (l *messengerLoop) membership(actions map[uint64]Action) error {
	me := l.messengers[l.operator]
	stale := func() bool { // its request ran out of time
		if me.OpenVote == nil || me.OpenVote.Sign() == 0 {
			return true
		}
		n := me.OpenVote.Uint64()
		a, ok := actions[n]
		if !ok { // newer than the shared list, or finished long ago
			var err error
			if a, err = l.hub.Action(l.ctx, n); err != nil {
				return false
			}
		}
		return finished(a)
	}
	if !l.cfg.Messenger {
		if me.Status == messengerNone || (me.Status == messengerLeaving && !stale()) || !l.due("leave") {
			return nil
		}
		return l.hubTx("leave", "leaveMessenger", "bridge: leaving the messenger list")
	}
	switch me.Status {
	case messengerLeaving: // it can only join again once it has left
		if !stale() || !l.due("leave") {
			return nil
		}
		return l.hubTx("leave", "leaveMessenger", "bridge: asked again to leave the messenger list")
	case messengerListed, messengerPending:
		if gone, err := l.gone(me); gone || err != nil {
			if err != nil || !l.due("leave") {
				return err
			}
			// It joins again as soon as SteemVM knows that it left.
			return l.hubTx("leave", "leaveMessenger", "bridge: BNB doesn't list this messenger any more, leaving to join again")
		}
		if me.Status == messengerListed || !stale() {
			return nil
		}
	}
	if !l.due("register") {
		return nil
	}
	need, err := hubRead[*big.Int](l.ctx, l.hub, "messengerMinBalance")
	if err != nil {
		return err
	}
	have, err := l.remote.Balance(l.ctx, l.operator)
	if err != nil {
		return err
	}
	if have.Cmp(need) < 0 {
		l.postpone("register", time.Minute)
		l.logEvery("low", 10*time.Minute, "bridge messenger: send the gas coin of the other chain to this address",
			fmt.Errorf("%s holds %s, needs %s", l.operator, Units(have), Units(need)))
		return nil
	}
	return l.hubTx("register", "registerMessenger", "bridge: asked to be a messenger")
}

// gone reports that BNB doesn't list a messenger SteemVM lists: after a key theft,
// thieves may have emptied the list. It has to look that way twice.
func (l *messengerLoop) gone(me MessengerInfo) (bool, error) {
	if me.Status != messengerListed || l.v.Paused || time.Since(l.listedAt) < listCheck {
		return false, nil
	}
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (bool, error) {
		return read1[bool](ctx, c, &minterABI, l.v.Minter, nil, "isMessenger", l.operator)
	})
	if err != nil {
		return false, err
	}
	was := l.unlisted
	l.unlisted, l.listedAt = !got[0] && !got[1], time.Now()
	return was && l.unlisted, nil
}

// hubTx sends a chore to the hub and retries it later if it fails.
func (l *messengerLoop) hubTx(key, method, msg string, args ...any) error {
	err := l.hub.Send(l.ctx, &hubABI, l.hub.Addr, method, args...)
	if err != nil {
		l.postpone(key, 30*time.Second)
		return err
	}
	delete(l.wait, key)
	l.log.Info(msg)
	return nil
}

func (l *messengerLoop) due(key string) bool { return time.Now().After(l.wait[key].until) }

func (l *messengerLoop) postpone(key string, first time.Duration) {
	b := l.wait[key]
	b.wait = min(max(first, 2*b.wait), time.Hour)
	b.until = time.Now().Add(b.wait)
	l.wait[key] = b
}

// myTurn is for jobs on SteemVM any member may do: one after the other, so they
// don't all pay for the same thing.
func (l *messengerLoop) myTurn(key string, since time.Time) bool {
	who, left := turn(rank(l.v.Active.Signers, key), since, time.Now(), l.cfg.Turn)
	return who == l.self(l.v) && left > l.cfg.Turn/3
}

func (l *messengerLoop) dropUnbonded() error {
	var errs []error
	for a, info := range l.messengers {
		if info.Status != messengerListed && info.Status != messengerPending {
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
			errs = append(errs, l.hubTx(key, "dropMessenger", "bridge: removing a messenger whose validator left", a))
		}
	}
	return errors.Join(errs...)
}

// startSetUpdate asks the hub to compute new weights once stake has moved, while
// paused too: that's how stolen bridge keys get replaced.
func (l *messengerLoop) startSetUpdate(s messengerView) error {
	h := l.voter(l.v)
	if h == nil || !l.due("start set") {
		return nil
	}
	if b := s.bnb; b != nil && s.bnbOf == l.v.Minter {
		if onItsWay, err := setOnItsWay(l.v, b, l.known); err != nil || onItsWay {
			return err
		}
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
	if l.messengers[l.operator].Status != messengerListed {
		wait *= 2 // the safety net, if no messenger does it
	}
	from := unix(last.Uint64()).Add(wait + 5*time.Second)
	if again, err := l.unsignedSet(); err != nil {
		return err
	} else if !again.IsZero() && again.Before(from) {
		from = again
	}
	if l.setSince.After(from) {
		from = l.setSince
	}
	if who, left := turn(rank(l.v.Active.Signers, fmt.Sprintf("start set %d", numberOf(l.v.Active.Nonce)+1)), from, time.Now(), l.cfg.Turn); who != h.addr || left <= l.cfg.Turn/3 {
		return nil
	}
	if err := h.hub.Send(l.ctx, &hubABI, h.hub.Addr, "startSetUpdate"); err != nil {
		l.postpone("start set", 30*time.Second)
		if isRevert(err, "TooEarly", "NoChange") {
			return nil // somebody else just did it
		}
		return err
	}
	delete(l.wait, "start set")
	l.log.Info("bridge: stake changed, started a validator-set update")
	return nil
}

// unsignedSet is from when on this validator may replace the pending set, because the
// others don't sign it: stake or keys changed again right after it was made. Zero if
// they did sign, or if this validator has to wait like for any other update.
func (l *messengerLoop) unsignedSet() (time.Time, error) {
	if !l.v.hasNext() {
		return time.Time{}, nil
	}
	digest := Digest(l.v.Domain, HashSet(l.v.Pending.set()))
	who, sigs, _, err := l.hub.Signatures(l.ctx, digest)
	if err != nil {
		return time.Time{}, err
	}
	if _, weight := collectSigs(l.v.Active, digest, who, sigs, TotalWeight); setLevel(weight) != 0 {
		return time.Time{}, nil // two thirds are enough, after a longer wait on BNB
	}
	starter, err := setsRead[common.Address](l.ctx, l.hub, "starter")
	if err != nil || starter == l.operator {
		return time.Time{}, err
	}
	barred, err := setsRead[*big.Int](l.ctx, l.hub, "barredUntil", l.operator)
	if err != nil {
		return time.Time{}, err
	}
	from := unix(l.v.Pending.CreatedAt).Add(retrySetAfter + 5*time.Second)
	if until := unix(barred.Uint64()).Add(5 * time.Second); until.After(from) {
		from = until
	}
	return from, nil
}

// applyVotes puts passed votes into effect on SteemVM.
func (l *messengerLoop) applyVotes(s messengerView) error {
	var errs []error
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		key := fmt.Sprintf("apply %d", n)
		switch a.Kind {
		case KindPause, KindAddMessenger, KindRemoveMessenger, KindUpgradeRemote, KindAddToken:
			continue // nothing to apply here
		}
		if a.PassedAt == 0 || a.Applied || !l.due(key) || !l.myTurn(key, unix(a.PassedAt)) {
			continue
		}
		if endedByPause(a, l.v.PausedAt) {
			continue
		}
		if a.Kind == KindSetCap || a.Kind == KindSetDailyLimit {
			raise, err := l.raises(a)
			if err != nil {
				return err
			}
			if raise && ((!a.Carried && !l.fromRemote(s, a)) || l.v.Paused || a.CreatedAt <= l.v.PausedAt) {
				// The chain that pays out goes first, so nothing is locked for a transfer it
				// would refuse: BNB for tokens from SteemVM. A pause ends the raises before it.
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
func (l *messengerLoop) fromRemote(s messengerView, a Action) bool {
	return s.tokens[targetAsset(a.Target)].Info.ChainId == l.hub.RemoteChainID
}

func (l *messengerLoop) raises(a Action) (bool, error) {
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

// --------------------------------------------------------------- carrying to BNB

// job is one transaction a messenger could send to BNB.
type job struct {
	key    string
	what   string
	since  time.Time
	self   bool  // carrying its own approval or removal, if nobody else does
	alone  int64 // self may start at once if BNB lists no more messengers than this: nobody else can
	urgent bool  // a pause: every messenger sends it at once, a wasted fee is worth it
	waits  bool  // an unpause: BNB refuses less than 90% until its wait is over
	needed func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error)
	pack   func() ([]byte, error)
	fee    *big.Int // a transfer: the STEEM its sender pays for the gas
}

// purseFor is what a job's gas is paid from.
func (j job) purseFor() purse {
	switch {
	case j.urgent:
		return noLimit
	case j.fee != nil:
		return forTransfers
	}
	return forOthers
}

var (
	errNoSigs = errors.New("not enough signatures for BNB's current set yet")
	errBudget = errors.New("today's gas budget is used up (ORACLE_MESSENGER_MAX_BNB_PER_DAY)")
	errTurn   = errors.New("it's another messenger's turn by now")
)

func (l *messengerLoop) carry(me MessengerInfo, s messengerView, alarmed bool) error {
	jobs, err := l.jobs(me, s, alarmed)
	if err != nil {
		return err
	}
	l.forget(jobs)
	var errs []error
	ready := false
	for _, j := range jobs {
		if l.ctx.Err() != nil {
			return nil
		}
		if !j.urgent && !j.self && !ready { // a pause waits for nothing
			if err := l.refreshBalances(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			ready = true
		}
		if err := l.tryJob(me, j); err != nil {
			if errors.Is(err, errNoSigs) {
				l.postpone(j.key, 5*time.Second)
				continue
			}
			if errors.Is(err, errTurn) {
				continue
			}
			if errors.Is(err, errBudget) { // only this one: the next may cost its own fee, or another budget
				l.wait[j.key] = backoff{until: time.Now().Add(l.cfg.Turn)}
				l.logEvery("budget", time.Hour, "bridge messenger: leaving something to the others", fmt.Errorf("%s: %w", j.what, err))
				continue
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
func (l *messengerLoop) jobs(me MessengerInfo, s messengerView, alarmed bool) ([]job, error) {
	var pauses, sets, others, transfers []job
	now := time.Now()
	listed := l.cfg.Messenger && me.Status == messengerListed
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		if a.PassedAt == 0 || a.Carried || !remoteKind(a.Kind) || tooOldForRemote(a, now) {
			continue
		}
		if a.Kind == KindPause {
			if j := l.pauseJob(n, a, me); j != nil {
				pauses = append(pauses, *j)
			}
			continue
		}
		own := a.Target == l.operator && ((a.Kind == KindAddMessenger && l.cfg.Messenger && me.Status == messengerPending) ||
			(a.Kind == KindRemoveMessenger && me.Status == messengerLeaving))
		if alarmed || (!listed && !own) {
			continue
		}
		if (a.Kind == KindSetCap || a.Kind == KindSetDailyLimit) && (l.v.Paused || a.CreatedAt <= l.v.PausedAt) {
			raise, err := l.raises(a)
			if err != nil {
				return nil, err
			}
			if raise {
				continue // not while paused, and a pause ends the ones before it
			}
		}
		if (a.Kind == KindSetCap || a.Kind == KindSetDailyLimit) && !a.Applied && l.fromRemote(s, a) {
			continue // SteemVM pays these out, so it goes first
		}
		if a.Kind == KindUpgradeRemote {
			if a.CreatedAt <= l.v.PausedAt {
				continue // a pause ends the upgrades before it; later ones work while paused
			}
			if b := s.bnb; b != nil && s.bnbOf == l.v.Minter && b.Upgrade.ReadyAt != 0 && b.Upgrade.Target != a.Target {
				continue // BNB takes one contract after the other
			}
		}
		if a.Kind == KindUnpause && a.Value.Sign() == 0 {
			continue // it opened SteemVM's side; BNB's starts open
		}
		if a.Kind == KindAddToken && l.v.Paused {
			continue // BNB lists nothing while paused
		}
		others = append(others, l.actionJob(n, a, own))
	}
	if !listed || (alarmed && !l.v.Paused) {
		return append(pauses, others...), nil
	}
	if alarmed { // nothing but the set that replaces stolen keys
		j, err := l.nextSetJob(s)
		if j != nil {
			pauses = append(pauses, *j)
		}
		return append(pauses, others...), err
	}
	for _, n := range sortedKeys(s.actions) {
		a := s.actions[n]
		if a.PassedAt == 0 || (a.Kind != KindSetCap && a.Kind != KindSetDailyLimit) || a.CreatedAt <= l.v.PausedAt {
			continue
		}
		ready, err := l.readyAt(a.nonce(n))
		if err != nil {
			return nil, err
		}
		if !ready.IsZero() && time.Now().After(ready) {
			others = append(others, l.applyJob(n, a, ready))
		}
	}
	if s.bnb != nil && s.bnbOf == l.v.Minter {
		j, err := l.applyUpgradeJob(s)
		if err != nil {
			return nil, err
		}
		if j != nil {
			others = append(others, *j)
		}
	}
	j, err := l.nextSetJob(s)
	if err != nil {
		return nil, err
	}
	if j != nil {
		sets = append(sets, *j)
	}
	if !l.v.Paused {
		for _, id := range sortedKeys(s.withdrawals) {
			w := s.withdrawals[id]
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

// nextSetJob brings the next validator set to BNB, or into effect there.
func (l *messengerLoop) nextSetJob(s messengerView) (*job, error) {
	if s.bnb != nil && s.bnbOf == l.v.Minter && s.bnb.Next.ReadyAt != 0 {
		if j, err := l.applySetJob(s.bnb.Next); j != nil || err != nil {
			return j, err
		}
	}
	if l.v.hasNext() {
		return l.setJob()
	}
	return nil, nil //nolint:nilnil // nothing to do
}

// known reports whether the hub made a validator set.
func (l *messengerLoop) known(h common.Hash) (bool, error) {
	set, err := l.hub.Set(l.ctx, h)
	return set.Nonce != 0, err
}

// signed collects the signatures for a message, in the form BNB wants.
func (l *messengerLoop) signed(structHash common.Hash, need int) ([]Sig, error) {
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

func (l *messengerLoop) deliverJob(id uint64, w Withdrawal) (*job, error) {
	h := HashDeliver(bigU(id), w.Asset, w.To, w.Amount)
	key := fmt.Sprintf("deliver %s %d", l.v.Minter, id)
	var since time.Time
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
			return d.Messenger, err
		}
	}
	return common.Address{}, err
}

func (l *messengerLoop) setJob() (*job, error) {
	hash, pending := l.v.PendingHash, l.v.Pending
	next := pending.set()
	h := HashSet(next)
	digest := Digest(l.v.Domain, h)
	who, all, at, err := l.hub.Signatures(l.ctx, digest)
	if err != nil {
		return nil, err
	}
	// The set before it has to sign, and BNB still holds that one if this is needed there. l.set may be old here, or
	// empty after a restart: it's loaded only before something is sent.
	_, weight := collectSigs(l.v.Active, digest, who, all, StrongSet)
	level := setLevel(weight)
	if level == 0 || tooOldSet(next.Nonce, time.Now()) {
		return nil, nil
	}
	gap, err := hubRead[*big.Int](l.ctx, l.hub, "setInterval")
	if err != nil {
		return nil, err
	}
	since := carrySetFrom(level, pending.CreatedAt, at, time.Duration(gap.Int64())*time.Second)
	if time.Now().Before(since) {
		return nil, nil
	}
	return &job{
		key: fmt.Sprintf("set %s %d", hash, level), since: since, what: fmt.Sprintf("validator set %d, signed by %d%%", numberOf(next.Nonce), weight/100),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			n, err := read1[uint64](ctx, c, &minterABI, l.v.Minter, nil, "setNonce")
			if err != nil {
				return false, common.Address{}, err
			}
			if numberOf(n) >= numberOf(next.Nonce) {
				who, err := read1[common.Address](ctx, c, &minterABI, l.v.Minter, nil, "setCarrier")
				return false, who, err
			}
			q, err := readNext(ctx, c, l.v.Minter)
			if err != nil {
				return false, common.Address{}, err
			}
			paused, err := read1[bool](ctx, c, &minterABI, l.v.Minter, nil, "paused")
			if err != nil {
				return false, common.Address{}, err
			}
			waiting, err := l.hub.Set(ctx, q.Hash)
			if err != nil {
				return false, common.Address{}, err
			}
			return replacesSet(q, hash, next.Nonce, level, keepsSet(waiting, pending, paused), paused), q.Carrier, nil
		},
		pack: func() ([]byte, error) {
			sigs, weight := collectSigs(l.set, digest, who, all, StrongSet)
			if setLevel(weight) < level {
				return nil, errNoSigs
			}
			return minterABI.Pack("updateValidatorSet", next, l.set.set(), sigs)
		},
	}, nil
}

func readNext(ctx context.Context, c *ethclient.Client, minter common.Address) (nextSet, error) {
	out, err := read(ctx, c, &minterABI, minter, nil, "nextSet")
	if err != nil {
		return nextSet{}, err
	}
	return nextSet{out[0].([32]byte), out[1].(uint64), out[2].(uint64), out[3].(common.Address), out[4].(uint8)}, nil
}

// applySetJob puts the validator set that waits on BNB into effect once its time
// has come. One SteemVM never made is left alone.
func (l *messengerLoop) applySetJob(next nextSet) (*job, error) {
	ready := unix(next.ReadyAt).Add(5 * time.Second)
	if time.Now().Before(ready) {
		return nil, nil
	}
	set, err := l.hub.Set(l.ctx, next.Hash)
	if err != nil || set.Nonce == 0 {
		return nil, err
	}
	return &job{
		key: "apply set " + common.Hash(next.Hash).Hex(), since: ready, what: fmt.Sprintf("validator set %d after its wait", numberOf(next.Nonce)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			q, err := readNext(ctx, c, l.v.Minter)
			return q.ReadyAt != 0 && q.Hash == next.Hash, common.Address{}, err
		},
		pack: func() ([]byte, error) { return minterABI.Pack("applySet") },
	}, nil
}

// applyUpgradeJob puts the new code that waits on BNB into effect once its time has
// come. Code SteemVM's validators didn't vote for is left alone, and so is code they
// have ended with a pause or a newer vote that isn't on BNB yet.
func (l *messengerLoop) applyUpgradeJob(s messengerView) (*job, error) {
	b := s.bnb
	u := b.Upgrade
	ready := unix(u.ReadyAt).Add(5 * time.Second)
	if u.ReadyAt == 0 || time.Now().Before(ready) || l.upgradeEnded(u, l.v, s.actions) {
		return nil, nil
	}
	strange, err := strangeUpgrade(b, func(n uint64) (Action, error) { return l.hub.Action(l.ctx, n) })
	if err != nil || strange {
		return nil, err
	}
	return &job{
		key: fmt.Sprintf("apply upgrade %d", u.Nonce), since: ready, what: fmt.Sprintf("upgrade of %s after its wait", u.Target),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "nextUpgrade")
			if err != nil {
				return false, common.Address{}, err
			}
			return out[2].(uint64) != 0 && out[0].(*big.Int).Cmp(bigU(u.Nonce)) == 0, common.Address{}, nil
		},
		pack: func() ([]byte, error) { return minterABI.Pack("applyUpgrade") },
	}, nil
}

// pauseJob carries a pause. Messengers do it at once. Any other key in the set BNB
// holds may do it too and follows shortly after, in case no messenger is left.
func (l *messengerLoop) pauseJob(n uint64, a Action, me MessengerInfo) *job {
	j := l.actionJob(n, a, false)
	if me.Status != messengerListed {
		who := l.signers(l.v)
		if len(who) == 0 {
			return nil
		}
		others := 0
		for _, info := range l.messengers {
			if info.Status == messengerListed {
				others++
			}
		}
		if others > 0 {
			place := min(indexOf(rank(l.v.Active.Signers, j.key), who[0].addr), 3)
			j.since = j.since.Add(l.cfg.Turn * time.Duration(1+place))
		}
	}
	return &j
}

func (l *messengerLoop) actionJob(n uint64, a Action, self bool) job {
	since := unix(a.PassedAt)
	alone := int64(0)
	if self {
		since = since.Add(selfCarryAfter)
		if a.Kind == KindRemoveMessenger {
			alone = 1 // itself
		}
	}
	nonce := bigU(a.nonce(n))
	return job{
		key: fmt.Sprintf("action %s %d", l.v.Minter, n), since: since, self: self, alone: alone,
		urgent: a.Kind == KindPause, waits: a.Kind == KindUnpause,
		what: fmt.Sprintf("action %d (%s)", n, KindName(a.Kind)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "carried", nonce)
			if err != nil {
				return false, common.Address{}, err
			}
			if who := out[0].(common.Address); who != (common.Address{}) {
				return false, who, nil
			}
			// A newer action about the same thing makes this one obsolete.
			last, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lastNonce", [32]byte(actionGroup(a.Kind, a.Target)))
			if err != nil || last.Cmp(nonce) >= 0 {
				return false, common.Address{}, err
			}
			switch a.Kind {
			case KindPause: // over already
				lifted, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lifted")
				return err == nil && lifted.Cmp(nonce) < 0, common.Address{}, err
			case KindUnpause: // nothing to lift, or a newer pause
				paused, err := read1[bool](ctx, c, &minterABI, l.v.Minter, nil, "paused")
				if err != nil {
					return false, common.Address{}, err
				}
				if !paused { // with 90% it also ends a pause that never got there, as long as somebody still could carry it
					lifted, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lifted")
					if err != nil || lifted.Cmp(a.Value) >= 0 || time.Since(timeOf(a.Value.Uint64())) > remotePauseLife {
						return false, common.Address{}, err
					}
				}
				pause, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lastPause")
				return err == nil && pause.Cmp(a.Value) <= 0, common.Address{}, err
			}
			return true, common.Address{}, nil
		},
		pack: func() ([]byte, error) {
			need := Threshold
			switch a.Kind {
			case KindPause:
				need = PauseThreshold
			case KindUnpause:
				need = TotalWeight // all there are: 9000 skips the wait
			}
			sigs, err := l.signed(a.hash(n), need)
			if err != nil {
				return nil, err
			}
			set := l.set.set()
			switch a.Kind {
			case KindPause:
				return minterABI.Pack("pause", nonce, set, sigs)
			case KindUnpause:
				return minterABI.Pack("unpause", nonce, a.Value, set, sigs)
			case KindAddMessenger:
				return minterABI.Pack("addMessenger", nonce, a.Target, set, sigs)
			case KindRemoveMessenger:
				return minterABI.Pack("removeMessenger", nonce, a.Target, set, sigs)
			case KindUpgradeRemote:
				return minterABI.Pack("queueUpgrade", nonce, a.Target, common.BigToAddress(a.Value), set, sigs)
			case KindAddToken:
				t, err := l.hub.TokenInfo(l.ctx, targetAsset(a.Target))
				if err != nil {
					return nil, err
				}
				return minterABI.Pack("addToken", nonce, targetAsset(a.Target), t, set, sigs)
			}
			return minterABI.Pack("queueSetting", nonce, a.Kind, a.Target, a.Value, set, sigs)
		},
	}
}

// queueEntry is when a raise waiting on BNB may be finished; zero if nothing waits.
type queueEntry struct {
	ready, readAt time.Time
}

// readyAt reads that from two providers. It hardly ever changes, so it's cached.
func (l *messengerLoop) readyAt(nonce uint64) (time.Time, error) {
	key := fmt.Sprintf("%s %d", l.v.Minter, nonce)
	e, ok := l.queue[key]
	if ok && (time.Since(e.readAt) < time.Minute || (!e.ready.IsZero() && time.Now().Before(e.ready))) {
		return e.ready, nil
	}
	got, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (uint64, error) {
		out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "queued", bigU(nonce))
		if err != nil {
			return 0, err
		}
		paused, err := read1[uint64](ctx, c, &minterABI, l.v.Minter, nil, "pausedAt")
		if err != nil {
			return 0, err
		}
		if paused >= out[2].(uint64) {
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

// applyJob finishes a raise once its wait on BNB is over.
func (l *messengerLoop) applyJob(n uint64, a Action, ready time.Time) job {
	nonce := bigU(a.nonce(n))
	return job{
		key: fmt.Sprintf("apply %s %d", l.v.Minter, n), since: ready,
		what: fmt.Sprintf("action %d (%s) after its wait", n, KindName(a.Kind)),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			out, err := read(ctx, c, &minterABI, l.v.Minter, nil, "queued", nonce)
			if err != nil || out[3].(uint64) == 0 {
				return false, common.Address{}, err
			}
			// A newer vote about the same thing stopped it.
			last, err := read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "lastNonce", [32]byte(actionGroup(a.Kind, a.Target)))
			return err == nil && last.Cmp(nonce) == 0, common.Address{}, err
		},
		pack: func() ([]byte, error) { return minterABI.Pack("applySetting", nonce) },
	}
}

// actionGroup mirrors BridgeMinter._group.
func actionGroup(kind uint8, target common.Address) common.Hash {
	if kind == KindRemoveMessenger {
		kind = KindAddMessenger
	}
	return hashWords(uint64(kind), target)
}

func (l *messengerLoop) forget(jobs []job) {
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
// same order, so at any moment only one messenger may send.
func turn(order []common.Address, start, now time.Time, length time.Duration) (common.Address, time.Duration) {
	if len(order) == 0 || now.Before(start) {
		return common.Address{}, 0
	}
	since := now.Sub(start)
	return order[int(since/length)%len(order)], length - since%length
}

func (l *messengerLoop) tryJob(me MessengerInfo, j job) error {
	it := l.items[j.key]
	if it == nil {
		it = &messengerItem{start: j.since}
		l.items[j.key] = it
	}
	if !l.due(j.key) {
		return nil
	}
	left := l.cfg.Turn
	mine := func() bool { return true } // looks again: the providers may have been slow
	if it.seen != (common.Address{}) {
		// Already on BNB: only watch that its block isn't dropped, until SteemVM knows.
	} else if j.urgent {
		if time.Now().Before(it.start) { // no turns, but messengers come first
			return nil
		}
	} else if !j.self {
		mine = func() bool {
			var who common.Address
			who, left = turn(rankFirst(l.eligible(), j.key, it.first), it.start, time.Now(), l.cfg.Turn)
			return who == l.operator && left >= l.cfg.Turn/3
		}
		if !mine() {
			return nil // somebody else's turn, or too late to finish in mine
		}
	} else if time.Now().Before(it.start) {
		n, _, err := onTwo(l.ctx, l.remote, func(ctx context.Context, c *ethclient.Client) (*big.Int, error) {
			return read1[*big.Int](ctx, c, &minterABI, l.v.Minter, nil, "messengerCount")
		})
		alone := big.NewInt(j.alone)
		if err != nil || n[0].Cmp(alone) > 0 || n[1].Cmp(alone) > 0 {
			return err // another messenger goes first
		}
	}

	// Two providers must both say it's still needed. A delivery in ANY block, final
	// or not, is enough to stand down.
	type answer struct {
		needed bool
		who    common.Address
	}
	// A pause is different: one of them, true or false, may not hold it back.
	ask := func(ctx context.Context, c *ethclient.Client) (answer, error) {
		n, who, err := j.needed(ctx, c)
		return answer{n, who}, err
	}
	got, err := onTwoOrOne(l.ctx, l.remote, j.urgent, ask)
	if err != nil {
		return err
	}
	yes := 0
	for _, g := range got {
		if g.needed {
			yes++
		}
	}
	if yes == 0 || (yes < len(got) && !j.urgent) {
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
		l.log.Info("bridge messenger: a block with "+j.what+" was dropped", "goes_first", it.first)
		return nil
	}
	if err := l.refreshSet(j.urgent); err != nil {
		return err
	}
	data, err := j.pack()
	if err != nil {
		return err
	}
	if !mine() {
		return errTurn
	}
	mined, err := l.sendJob(me, j, data, left-l.cfg.Turn/6, mine)
	if mined {
		it.seen = l.operator
		delete(l.wait, j.key)
		l.log.Info("bridge messenger: carried "+j.what, "chain", l.hub.RemoteChainID)
	}
	if j.urgent && isRevert(err, "StaleNonce") {
		return nil // another messenger's pause was first
	}
	if j.waits && isRevert(err, "NotEnoughWeight") { // refused by the simulation, so it cost nothing
		l.wait[j.key] = backoff{until: time.Now().Add(time.Minute)}
		return nil
	}
	return err
}

// eligible lists the messengers that take turns: listed, and able to pay for gas.
func (l *messengerLoop) eligible() []common.Address {
	var out []common.Address
	for a, info := range l.messengers {
		if info.Status == messengerListed && l.balances[a] != nil {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cmp(out[j]) < 0 })
	return out
}

// refreshBalances keeps only messengers with enough gas money.
func (l *messengerLoop) refreshBalances() error {
	var listed []common.Address
	for a, info := range l.messengers {
		if info.Status == messengerListed {
			listed = append(listed, a)
		}
	}
	slices.SortFunc(listed, common.Address.Cmp)
	// Everybody has to know a new messenger at the same time, or two think it's their turn.
	if time.Since(l.balanceAt) < time.Minute && slices.Equal(listed, l.balanceFor) {
		return nil
	}
	need, err := hubRead[*big.Int](l.ctx, l.hub, "messengerMinBalance")
	if err != nil {
		return err
	}
	m := map[common.Address]*big.Int{}
	for _, a := range listed {
		b, err := l.remote.Balance(l.ctx, a)
		if err != nil {
			return err
		}
		if b.Cmp(need) >= 0 {
			m[a] = b
		} else if a == l.operator {
			l.logEvery("low", 10*time.Minute, "bridge messenger: skipped until this address is topped up",
				fmt.Errorf("%s holds %s, needs %s", a, Units(b), Units(need)))
		}
	}
	l.balances, l.balanceAt, l.balanceFor = m, time.Now(), listed
	return nil
}

// refreshSet loads the validator set BNB holds right now.
func (l *messengerLoop) refreshSet(urgent bool) error {
	got, err := threeAtBest(l.ctx, l.remote, urgent, func(ctx context.Context, c *ethclient.Client) (common.Hash, error) {
		h, err := read1[[32]byte](ctx, c, &minterABI, l.v.Minter, nil, "setHash")
		return h, err
	})
	if err != nil {
		return err
	}
	// What two of them say, or the newest set if all differ: one may be behind.
	h, found, _ := pick(got)
	if found && h == l.remoteSet {
		return nil
	}
	if found {
		got = []common.Hash{h}
	}
	var best SetData
	for _, h := range got {
		set, err := l.hub.Set(l.ctx, h)
		if err != nil {
			return err
		}
		if numberOf(set.Nonce) > numberOf(best.Nonce) {
			best, l.remoteSet = set, h
		}
	}
	if l.set = best; best.Nonce == 0 {
		l.remoteSet = common.Hash{}
		return errors.New("BNB holds a validator set SteemVM doesn't know")
	}
	return nil
}

// sendJob sends with the operator key, which is the messenger. A pause goes out with
// the bridge key instead if this validator is no messenger, or none BNB knows any
// more: whoever steals 75% of the keys could empty BNB's messenger list first.
func (l *messengerLoop) sendJob(me MessengerInfo, j job, data []byte, wait time.Duration, mine func() bool) (bool, error) {
	x := remoteTx{key: l.cfg.OperatorKey, to: l.v.Minter, data: data, purse: j.purseFor(), fee: j.fee, mine: mine}
	if !j.urgent || me.Status == messengerListed {
		mined, err := l.sendRemote(x, wait)
		if !j.urgent || !isRevert(err, "OnlyMessenger") {
			return mined, err
		}
	}
	if selfListed(l.set, l.operator) { // BNB still knows this validator by its operator address
		return l.sendRemote(x, wait)
	}
	if l.set.weightOf(l.hub.Self) == 0 {
		return false, errors.New("this validator's bridge key isn't in the set BNB holds")
	}
	x.key = l.cfg.BridgeKey
	if err := l.fuel(x, wait); err != nil {
		return false, err
	}
	return l.sendRemote(x, wait)
}

// fuel gives the bridge key enough of BNB's gas coin for one transaction, from the
// operator address. Normally the bridge key only sends on SteemVM.
func (l *messengerLoop) fuel(x remoteTx, wait time.Duration) error {
	type info struct{ have, price *big.Int }
	got, err := threeAtBest(l.ctx, l.remote, true, func(ctx context.Context, c *ethclient.Client) (i info, err error) {
		if i.have, err = c.BalanceAt(ctx, l.hub.Self, nil); err != nil {
			return i, err
		}
		if i.price, err = c.SuggestGasPrice(ctx); err != nil {
			return i, err
		}
		// Don't move coins for something BNB would refuse.
		_, err = c.CallContract(ctx, ethereum.CallMsg{From: l.hub.Self, To: &x.to, Data: x.data}, nil)
		if err != nil {
			err = fmt.Errorf("simulation: %w", explain(err))
		}
		return i, err
	})
	if err != nil {
		return err
	}
	price := median(got, func(i info) *big.Int { return i.price })
	need := new(big.Int).Mul(price, big.NewInt(2*pauseGas))
	if median(got, func(i info) *big.Int { return i.have }).Cmp(need) >= 0 {
		return nil
	}
	l.log.Info("bridge: moving gas money to the bridge key to carry a pause", "amount", Units(need))
	if _, err := l.sendRemote(remoteTx{key: l.cfg.OperatorKey, to: l.hub.Self, value: need, purse: noLimit}, wait); err != nil {
		return fmt.Errorf("the bridge key %s needs %s for gas to carry a pause, and the operator address couldn't send it: %w", l.hub.Self, Units(need), err)
	}
	return nil
}

// pauseGas is more than a pause ever needs, with 100 validators signing.
const pauseGas = 1_500_000

// remoteTx is one transaction for BNB.
type remoteTx struct {
	key   *ecdsa.PrivateKey
	to    common.Address
	value *big.Int
	data  []byte
	purse purse
	fee   *big.Int    // a transfer's messenger fee
	mine  func() bool // still this messenger's turn; may be nil
}

// threeAtBest asks three providers, or as many as answer: two at least, or one for
// something urgent. The middle of three can't be moved far by one that lies.
func threeAtBest[T any](ctx context.Context, r *Remote, urgent bool, f func(context.Context, *ethclient.Client) (T, error)) ([]T, error) {
	least := 2
	if urgent {
		least = 1
	}
	got, _, err := ask(ctx, r, 3, least, nil, f)
	return got, err
}

// median is the middle of what they said, the higher of two.
func median[T any](got []T, of func(T) *big.Int) *big.Int {
	var v []*big.Int
	for _, x := range got {
		v = append(v, of(x))
	}
	slices.SortFunc(v, (*big.Int).Cmp)
	return v[len(v)/2]
}

// covered reports whether a transfer's own fee pays for its gas. That doesn't count
// against the day's budget, or cheap transfers could use it up.
func (l *messengerLoop) covered(x remoteTx, cost *big.Int) bool {
	if x.fee == nil || !(l.coin > 0) {
		return false
	}
	steem, _ := new(big.Float).Mul(new(big.Float).SetInt(cost), big.NewFloat(l.coin)).Int(nil)
	return x.fee.Cmp(steem) >= 0
}

// settleDebts puts transactions into the budget that were mined after their wait.
func (l *messengerLoop) settleDebts() {
	if len(l.debts) == 0 || !l.due("debts") {
		return
	}
	l.wait["debts"] = backoff{until: time.Now().Add(15 * time.Second)}
	l.debts = slices.DeleteFunc(l.debts, func(d debt) bool {
		for _, h := range d.hashes {
			r := l.receipt(h)
			if r == nil || r.EffectiveGasPrice == nil {
				continue
			}
			if err := l.store.spend(d.purse, new(big.Int).Mul(r.EffectiveGasPrice, bigU(r.GasUsed))); err != nil {
				l.logEvery("debts", time.Minute, "bridge messenger", err)
			}
			return true
		}
		return time.Since(d.at) > 10*time.Minute
	})
}

// sendRemote simulates and sends one transaction, raises its gas price if it isn't
// mined halfway, and waits until time runs out. Nonces are always the next unmined
// one, so a stuck transaction gets replaced.
func (l *messengerLoop) sendRemote(x remoteTx, wait time.Duration) (bool, error) {
	to, from := x.to, crypto.PubkeyToAddress(x.key.PublicKey)
	call := ethereum.CallMsg{From: from, To: &to, Data: x.data, Value: x.value}
	urgent := x.purse == noLimit
	type info struct {
		nonce, gas uint64
		price      *big.Int
	}
	// The price the messenger fee is worked out from, so that the fee covers it. A
	// pause doesn't wait for it, and pays the middle price of its providers.
	usual := make(chan *big.Int, 1)
	if urgent {
		usual <- nil
	} else {
		go func() {
			p, _ := l.remote.GasPrice(l.ctx)
			usual <- p
		}()
	}
	// The gas estimate is the simulation, too. It takes two providers to refuse one.
	got, err := threeAtBest(l.ctx, l.remote, urgent, func(ctx context.Context, c *ethclient.Client) (info, error) {
		var i info
		var err error
		if i.nonce, err = c.NonceAt(ctx, from, nil); err != nil {
			return i, err
		}
		if i.price, err = c.SuggestGasPrice(ctx); err != nil {
			return i, err
		}
		i.gas, err = c.EstimateGas(ctx, call)
		if err != nil {
			return i, fmt.Errorf("simulation: %w", explain(err))
		}
		if i.gas > maxTxGas {
			return i, fmt.Errorf("a gas estimate of %d makes no sense", i.gas)
		}
		return i, nil
	})
	if err != nil {
		return false, err
	}
	nonce := median(got, func(i info) *big.Int { return bigU(i.nonce) }).Uint64()
	gas := median(got, func(i info) *big.Int { return bigU(i.gas) }).Uint64()
	price := median(got, func(i info) *big.Int { return i.price })
	if p := <-usual; p != nil {
		price = p
	}
	if x.mine != nil && !x.mine() {
		return false, errTurn
	}
	gas += gas / 4
	price = percent(price, sendPrice)
	if last := l.last[from]; last.price != nil && nonce == last.nonce { // replaces one that never got mined
		if bump := percent(last.price, 125); bump.Cmp(price) > 0 {
			price = bump
		}
	}
	start := time.Now()
	var hashes []common.Hash
	send := func() error {
		cost := new(big.Int).Mul(price, bigU(gas))
		if !l.covered(x, cost) && !l.store.allowed(x.purse, cost, l.cfg.MessengerMaxCost) {
			return errBudget
		}
		tx, err := types.SignNewTx(x.key, types.LatestSignerForChainID(bigU(l.hub.RemoteChainID)),
			&types.LegacyTx{Nonce: nonce, GasPrice: price, Gas: gas, To: &to, Data: x.data, Value: x.value})
		if err != nil {
			return err
		}
		if err := l.remote.Send(l.ctx, tx); err != nil {
			if strings.Contains(err.Error(), "underpriced") { // one from before a restart is stuck
				l.last[from] = lastTx{nonce, percent(price, 150)}
			}
			return err
		}
		l.last[from] = lastTx{nonce, price}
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
			// A transaction that failed is never paid back.
			if r.Status != types.ReceiptStatusSuccessful || !l.covered(x, cost) {
				if err := l.store.spend(x.purse, cost); err != nil {
					return true, err
				}
			}
			delete(l.last, from)
			if r.Status != types.ReceiptStatusSuccessful {
				return false, fmt.Errorf("transaction %s failed", h)
			}
			l.log.Info("bridge messenger: mined", "tx", h, "block", r.BlockNumber, "gas_cost", Units(cost))
			return true, nil
		}
		if !bumped && time.Since(start) > wait/2 {
			bumped = true
			price = percent(price, 125)
			if err := send(); err != nil {
				l.logEvery("bump", time.Minute, "bridge messenger: could not raise the gas price", err)
			}
		}
	}
	if !urgent {
		l.debts = append(l.debts, debt{hashes, x.purse, time.Now()})
	}
	return false, fmt.Errorf("%s: %w", hashes[0], errNotMined)
}

// receipt asks all providers in turn; nil if none has it.
func (l *messengerLoop) receipt(h common.Hash) *types.Receipt {
	providers, _ := l.remote.order()
	for i, p := range providers {
		if i == 2 {
			break
		}
		ctx, cancel := context.WithTimeout(l.ctx, remoteTimeout)
		var r *types.Receipt
		c, err := l.remote.ready(ctx, p)
		if err == nil {
			r, err = c.TransactionReceipt(ctx, h)
		}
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

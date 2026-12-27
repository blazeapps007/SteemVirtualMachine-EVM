package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Logger is the oracle's logger.
type Logger interface {
	Info(msg string, keyVals ...any)
	Error(msg string, keyVals ...any)
}

// Config is the bridge part of oracle/.env.
type Config struct {
	NodeEVM     string // the validator's own node, EVM JSON-RPC
	Hub         common.Address
	OperatorKey *ecdsa.PrivateKey
	BridgeKey   *ecdsa.PrivateKey
	OldKey      *ecdsa.PrivateKey // the bridge key before this one; may be nil
	StateDir    string
	RPCs        []RPC  // the operator's own BNB RPCs; empty = the shared list on the hub
	RPCChainID  uint64 // the chain those RPCs are for

	// How much STEEM one gas coin of the other chain is worth: a fixed number for
	// test chains, and a website to ask when the prices on chain can't be read.
	FixedCoinPrice float64
	CoinPrice      func() (float64, error)

	Payee common.Address // who gets this validator's fees; zero = the operator address

	// Unpayable knows SteemVM's system accounts, which can't be paid.
	Unpayable func(common.Address) bool
	// In is where a command reads the operator's answer.
	In io.Reader

	// Published are the bridges this release knows, by SteemVM's EVM chain ID. They give the hub if none is set, and
	// what to check before AutoOpen votes for a new bridge to start.
	Published map[uint64]Deployment
	AutoOpen  bool
	// Optional means nobody asked for the bridge: it runs only where one is published.
	Optional bool

	Messenger        bool
	MessengerMaxCost *big.Int // most BNB to spend per day on transfers, in wei; as much again on the rest

	Interval       time.Duration // pass over SteemVM
	RemoteInterval time.Duration // pass over BNB
	Turn           time.Duration // how long a messenger or payer has before the next one may act
}

// DefaultTurn is how long one messenger's turn lasts on each chain. It must be the
// same on every oracle.
func DefaultTurn(chainID uint64) time.Duration {
	if chainID == 11155111 { // Sepolia: 12-second blocks
		return 60 * time.Second
	}
	return 20 * time.Second
}

const (
	batchSize  = 10
	maxBatches = 3 // per pass
	// While more than this many transfers are open, their fees are read less often.
	manyOpen   = 300
	slowReread = 30 * time.Second
)

// Runner does one validator's bridge duties.
type Runner struct {
	cfg      Config
	log      Logger
	hub      *Hub
	old      *Hub // the same with the previous bridge key; nil if there is none
	remote   *Remote
	operator common.Address
	store    *store

	view   *View
	tokens map[uint32]TokenRow // the listed tokens

	nextWithdrawal uint64
	openWithdraw   map[uint64]Withdrawal
	nextAction     uint64
	openActions    map[uint64]Action
	tracks         []*track

	// done remembers what this oracle already reported, and against which set:
	// after a set change a vote is repeated, which makes the hub recount.
	done   map[string]common.Hash
	retry  map[string]backoff
	logMu  sync.Mutex
	logged map[string]time.Time

	age        time.Duration // of the own node's newest block
	blockAt    time.Time     // when that was made
	withdrawAt time.Time     // when all open transfers were last read
	actionsAt  time.Time     // and all open votes
	suspects   suspicions
	agreedAt   time.Time   // when two providers last said the same about BNB
	registered atomic.Bool // the bridge key belongs to the operator address on SteemVM
	checked    bool        // every contract of a new bridge is what it should be
	wasClosed  bool        // this oracle saw the bridge before it opened

	messengerMu sync.Mutex
	shared      messengerView
	unpaid      map[common.Address]unpaid // returns, by BNB contract
}

// track follows the BNB contract.
type track struct {
	minter  common.Address
	cur     cursors
	doubt   map[uint64]Delivery // seen on BNB and not yet found among SteemVM's requests, by id
	returns map[uint64]Return
	deliver map[uint64]Delivery
	last    *agreed
	lastAt  time.Time
}

type backoff struct {
	until time.Time
	wait  time.Duration
}

// longer waits twice as long as the last time, up to an hour.
func (b backoff) longer(first time.Duration) backoff {
	b.wait = min(max(first, 2*b.wait), time.Hour)
	b.until = time.Now().Add(b.wait)
	return b
}

func New(ctx context.Context, cfg Config, log Logger) (*Runner, error) {
	hub, err := OpenHub(ctx, cfg.NodeEVM, cfg.Hub, cfg.BridgeKey)
	if err != nil {
		return nil, err
	}
	if len(cfg.RPCs) > 0 && cfg.RPCChainID != hub.RemoteChainID {
		return nil, fmt.Errorf("ORACLE_EVM_RPCS_%d is set, but this hub bridges to chain %d", cfg.RPCChainID, hub.RemoteChainID)
	}
	if cfg.Interval == 0 {
		cfg.Interval = 3 * time.Second
	}
	if cfg.RemoteInterval == 0 {
		cfg.RemoteInterval = 5 * time.Second
		if hub.RemoteChainID == 11155111 { // Sepolia: 12-second blocks
			cfg.RemoteInterval = 12 * time.Second
		}
	}
	if cfg.Turn == 0 {
		cfg.Turn = DefaultTurn(hub.RemoteChainID)
	}
	var old *Hub
	if cfg.OldKey != nil && !cfg.OldKey.Equal(cfg.BridgeKey) {
		if old, err = OpenHub(ctx, cfg.NodeEVM, cfg.Hub, cfg.OldKey); err != nil {
			return nil, err
		}
	}
	st, err := openStore(cfg.StateDir, hub.Addr)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		old: old, agreedAt: time.Now(), unpaid: map[common.Address]unpaid{},
		cfg: cfg, log: log, hub: hub, store: st,
		operator:       crypto.PubkeyToAddress(cfg.OperatorKey.PublicKey),
		remote:         NewRemote(hub.RemoteChainID, orderOf(cfg.BridgeKey)),
		nextWithdrawal: max(1, st.s.Withdrawal), openWithdraw: map[uint64]Withdrawal{},
		nextAction: max(1, st.s.Action), openActions: map[uint64]Action{},
		done: map[string]common.Hash{}, retry: map[string]backoff{}, suspects: suspicions{}, logged: map[string]time.Time{},
	}
	r.remote.onWarn = func(about, msg string, err error) { r.logEvery("remote "+about+msg, 30*time.Minute, msg, err) }
	for minter, ns := range st.s.Unpaid {
		r.expectPayouts(common.HexToAddress(minter), ns...)
	}
	return r, nil
}

// Run works until ctx ends. Every failure is logged and retried.
func (r *Runner) Run(ctx context.Context) error {
	r.log.Info("bridge started", "hub", r.hub.Addr, "remote_chain", r.hub.RemoteChainID,
		"operator", r.operator, "bridge_key", r.hub.Self, "messenger", r.cfg.Messenger)
	if a := r.store.alarm(); a != "" {
		r.log.Error("bridge alarm is set: not signing anything. Clear it with `bridge clear-alarm` once it's understood", "alarm", a)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, loop := range []func(context.Context){r.runMessenger, r.runFees, r.runPayouts} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop(ctx)
		}()
	}
	var rpcAt, remoteAt time.Time
	for {
		if time.Since(rpcAt) > time.Hour || len(r.remote.Names()) == 0 {
			if err := r.loadRPCs(ctx); err != nil {
				r.logEvery("rpcs", time.Minute, "cannot load the BNB RPC list", err)
			} else {
				rpcAt = time.Now()
			}
		}
		start := time.Now()
		if err := guarded(func() error { return r.pass(ctx, &remoteAt) }); err != nil && ctx.Err() == nil {
			r.logEvery("pass", 30*time.Second, "bridge pass failed", err)
		}
		if took := time.Since(start); took > 2*time.Minute {
			r.logEvery("slow", 10*time.Minute, "bridge: this validator's node is slow", fmt.Errorf("one round of duties took %s", took.Round(time.Second)))
		}
		if !sleep(ctx, r.cfg.Interval) {
			r.log.Info("bridge stopped")
			return nil
		}
	}
}

func (r *Runner) loadRPCs(ctx context.Context) error {
	list := r.cfg.RPCs
	if len(list) == 0 {
		var err error
		if list, err = r.hub.RPCList(ctx); err != nil {
			return err
		}
	}
	return r.remote.Load(list)
}

func (r *Runner) logEvery(key string, d time.Duration, msg string, err error) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if t, ok := r.logged[key]; ok && time.Since(t) < d {
		return
	}
	r.logged[key] = time.Now()
	r.log.Error(msg, "err", err)
}

// refresh reads the bridge's state on SteemVM.
func (r *Runner) refresh(ctx context.Context) error {
	v, err := r.hub.View(ctx)
	if err != nil {
		return err
	}
	tokens, err := r.hub.Listed(ctx)
	if err != nil {
		return err
	}
	r.view, r.tokens = v, tokens
	r.shareView(v, tokens)
	if r.age, err = r.hub.Age(ctx); err != nil {
		return err
	}
	r.blockAt = time.Now().Add(-r.age)
	return nil
}

// pass runs every duty once. One failing duty never stops the others, and between two
// duties it looks at BNB again if it's time: nothing may hold the alarm up.
func (r *Runner) pass(ctx context.Context, remoteAt *time.Time) error {
	if err := r.refresh(ctx); err != nil {
		return err
	}
	if r.view.Retired {
		return errors.New("the hub is retired")
	}
	step := func(name string, f func(context.Context) error) {
		if ctx.Err() != nil {
			return
		}
		if err := guarded(func() error { return f(ctx) }); err != nil && ctx.Err() == nil {
			r.logEvery("step "+name, 30*time.Second, "bridge: "+name+" failed", err)
		}
	}
	looked := false
	look := func() {
		if time.Since(*remoteAt) >= r.cfg.RemoteInterval {
			*remoteAt, looked = time.Now(), true
			step("reading BNB", r.readBNB)
		}
	}
	started := r.view.started()
	if started && r.store.alarmNow() != "" { // pausing comes before everything else
		step("reading actions", r.readActions)
		step("voting to pause", r.votePause)
		look()
		// Stolen keys are replaced while the bridge is paused: a new key, and a set with it.
		if r.view.Paused && r.age <= nodeTooOld {
			step("registering the bridge key", r.ensureRegistered)
			step("signing a set update", r.signSet)
			if looked {
				step("confirming a set update", r.confirmSet)
			}
		}
		return nil
	}
	if r.age > nodeTooOld {
		return fmt.Errorf("this validator's node is %s behind (or this machine's clock is wrong): waiting", r.age.Round(time.Second))
	}
	step("registering the bridge key", r.ensureRegistered)
	if !started {
		r.logEvery("start", 10*time.Minute, "bridge idle", errors.New("the hub has no validator set yet"))
		return nil
	}
	look()
	step("reading actions", r.readActions)
	if r.store.alarm() != "" {
		step("voting to pause", r.votePause)
		return nil
	}
	step("opening the bridge", r.openBridge)
	step("reading transfers", r.readWithdrawals)
	step("signing a set update", r.signSet)
	if len(r.signers(r.view)) == 0 {
		r.logEvery("member", 10*time.Minute, "bridge idle", fmt.Errorf("bridge key %s isn't in the validator set yet; it joins with the next set update", r.hub.Self))
		return nil
	}
	type duty struct {
		name string
		f    func(context.Context) error
	}
	duties := []duty{{"signing actions", r.signActions}, {"signing transfers", r.signWithdrawals}}
	if looked {
		duties = append(duties, duty{"confirming a set update", r.confirmSet})
		if r.self(r.view) != (common.Address{}) { // only the active set confirms the rest
			duties = append(duties, duty{"confirming returns", r.confirmReturns}, duty{"confirming deliveries", r.confirmDeliveries},
				duty{"confirming actions", r.confirmActions})
		}
	}
	for _, d := range duties {
		step(d.name, d.f)
		if time.Since(*remoteAt) < max(r.cfg.RemoteInterval, r.cfg.Interval) {
			continue
		}
		if err := r.refresh(ctx); err != nil {
			return err
		}
		if look(); r.store.alarm() != "" || r.age > nodeTooOld || r.view.Retired {
			return nil // the next pass is about that
		}
	}
	step("saving", r.save)
	return nil
}

// signer is a key a validator set may list this validator under.
type signer struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

func signerOf(key *ecdsa.PrivateKey) signer {
	return signer{key, crypto.PubkeyToAddress(key.PublicKey)}
}

// selfListed reports whether a set lists this validator under its operator address: the
// first set does, because it's made before anybody has a bridge key.
func selfListed(s SetData, operator common.Address) bool {
	return operator != common.Address{} && s.signerOf(operator) == operator
}

// signersOf are this validator's keys whose signatures count: in the active set, which
// comes first, or in the one after it, which BNB may hold already.
func signersOf(cfg Config, v *View) []signer {
	bridge, operator := signerOf(cfg.BridgeKey), signerOf(cfg.OperatorKey)
	var out []signer
	for _, s := range []SetData{v.Active, v.Pending} {
		if s.weightOf(bridge.addr) > 0 && !slices.Contains(out, bridge) {
			out = append(out, bridge)
		}
		if selfListed(s, operator.addr) && !slices.Contains(out, operator) {
			out = append(out, operator)
		}
	}
	return out
}

func (r *Runner) signers(v *View) []signer { return signersOf(r.cfg, v) }

// signKey is what `done` remembers a signature by.
func (r *Runner) signKey(what string, s signer) string {
	if s.addr == r.hub.Self {
		return what
	}
	return what + " as " + s.addr.Hex()
}

// self is the signer this validator is listed as in the active set, if its bridge key
// may send transactions for it. Zero if not.
func (r *Runner) self(v *View) common.Address {
	switch {
	case v.member(r.hub.Self):
		return r.hub.Self
	case r.registered.Load() && selfListed(v.Active, r.operator):
		return r.operator
	}
	return common.Address{}
}

// voice is how this validator speaks in the active set.
type voice struct {
	hub    *Hub // sends for it
	signer      // is listed there
}

// voter is this validator in the active set: with its key, or with the one before it
// until the new one is in the set, or with the operator key while the set lists that
// address. Nil if it has no weight there.
func (r *Runner) voter(v *View) *voice {
	switch {
	case v.member(r.hub.Self):
		return &voice{r.hub, signerOf(r.cfg.BridgeKey)}
	case r.old != nil && v.member(r.old.Self):
		return &voice{r.old, signer{r.old.key, r.old.Self}}
	case selfListed(v.Active, r.operator):
		return &voice{r.hub, signerOf(r.cfg.OperatorKey)}
	}
	return nil
}

// ensureRegistered links the bridge key to the operator key, once.
func (r *Runner) ensureRegistered(ctx context.Context) error {
	cur, err := setsRead[common.Address](ctx, r.hub, "keyOf", r.operator)
	if err != nil {
		return err
	}
	r.registered.Store(cur == r.hub.Self)
	if cur == r.hub.Self {
		return nil
	}
	if !r.ready("register") {
		return nil
	}
	bal, err := r.hub.c.BalanceAt(ctx, r.hub.Self, nil)
	if err != nil {
		return err
	}
	if bal.Sign() == 0 {
		if err := r.fundBridgeKey(ctx); err != nil { // look every minute, not ever later: a new bridge opens only once most have registered
			r.retry["register"] = backoff{until: time.Now().Add(time.Minute)}
			return err
		}
	}
	nonce, err := setsRead[*big.Int](ctx, r.hub, "keyNonce", r.operator)
	if err != nil {
		return err
	}
	sig, err := SignDigest(r.cfg.OperatorKey, Digest(HubDomain(r.hub.chainID.Uint64(), r.hub.Addr), HashRegister(r.operator, r.hub.Self, nonce)))
	if err != nil {
		return err
	}
	if err := r.hub.Send(ctx, &setsABI, r.hub.Sets, "registerBridgeKey", r.operator, sig.V, sig.R, sig.S); err != nil {
		r.fail("register", 30*time.Second)
		return err
	}
	r.registered.Store(true)
	r.log.Info("bridge key registered", "operator", r.operator, "bridge_key", r.hub.Self)
	return nil
}

var (
	// firstGas is what a new bridge key gets from the operator address (1 STEEM): enough for thousands of reports.
	firstGas = big.NewInt(1_000_000_000_000_000_000)
	// firstGasLeaves stays on the operator address, for its price votes (0.2 STEEM).
	firstGasLeaves = big.NewInt(200_000_000_000_000_000)
)

// fundBridgeKey sends a new bridge key its first STEEM, once for each key. Never again:
// whoever steals the key could otherwise empty the operator address through it.
func (r *Runner) fundBridgeKey(ctx context.Context) error {
	ask := func(why string) error {
		return fmt.Errorf("send about 1 STEEM to the bridge key %s, which pays the gas for reports: %s", r.hub.Self, why)
	}
	if r.store.funded(r.hub.Self) {
		return ask("it got its first STEEM already")
	}
	have, err := r.hub.c.BalanceAt(ctx, r.operator, nil)
	if err != nil {
		return err
	}
	if have.Cmp(new(big.Int).Add(firstGas, firstGasLeaves)) < 0 {
		return ask(fmt.Sprintf("the operator address %s has only %s", r.operator, Units(have)))
	}
	// Written down first. If the transaction gets lost, the operator is asked; it's never sent twice.
	if err := r.store.update(func(s *savedState) { s.Funded = r.hub.Self.Hex() }); err != nil {
		return err
	}
	err = r.hub.submit(ctx, r.cfg.OperatorKey, 0, 100_000, r.hub.Self, firstGas, "funding the bridge key", nil)
	if err != nil {
		var onChain *OnChainError
		if !errors.As(err, &onChain) && !errors.Is(err, errNotMined) && !errors.Is(err, errNoResult) && ctx.Err() == nil { // it never went out
			err = errors.Join(err, r.store.update(func(s *savedState) { s.Funded = "" }))
		}
		return err
	}
	r.log.Info("bridge: sent the new bridge key its first STEEM, for gas", "from", r.operator, "bridge_key", r.hub.Self, "steem", Units(firstGas))
	return nil
}

// ---------------------------------------------------------------- SteemVM side

func (r *Runner) readWithdrawals(ctx context.Context) error {
	// Fees change and deliveries get confirmed: refresh what's still open.
	if len(r.openWithdraw) <= manyOpen || time.Since(r.withdrawAt) > slowReread {
		ids := sortedKeys(r.openWithdraw)
		list, err := r.hub.Withdrawals(ctx, ids)
		if err != nil {
			return err
		}
		for i, w := range list {
			if w.Delivered {
				delete(r.openWithdraw, ids[i])
			} else {
				r.openWithdraw[ids[i]] = w
			}
		}
		r.withdrawAt = time.Now()
	}
	for r.nextWithdrawal <= r.view.LastID {
		ids := upTo(r.nextWithdrawal, min(r.view.LastID, r.nextWithdrawal+manyOpen-1))
		list, err := r.hub.Withdrawals(ctx, ids)
		if err != nil {
			return err
		}
		for i, w := range list {
			if !w.Delivered && w.Amount.Sign() > 0 {
				r.openWithdraw[ids[i]] = w
			}
		}
		r.nextWithdrawal += uint64(len(ids))
	}
	r.shareWithdrawals()
	return nil
}

func (r *Runner) signWithdrawals(ctx context.Context) error {
	var ids []*big.Int
	var sigs []Sig
	var keys []string
	batches := 0
	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		err := r.hub.Send(ctx, &hubABI, r.hub.Addr, "signWithdrawals", ids, sigs)
		if err == nil {
			r.log.Info("bridge: signed transfers to BNB", "ids", fmt.Sprint(ids))
			r.mark(keys...)
		} else if len(ids) > 1 { // find the one that's in the way
			err = nil
			for i := range ids {
				if e := r.hub.Send(ctx, &hubABI, r.hub.Addr, "signWithdrawals", ids[i:i+1], sigs[i:i+1]); e == nil || isRevert(e, "AlreadyDone") {
					r.mark(keys[i])
				} else {
					r.fail(keys[i], 10*time.Second)
					err = e
				}
			}
		} else if isRevert(err, "AlreadyDone") {
			r.mark(keys...)
			err = nil
		} else {
			r.fail(keys[0], 10*time.Second)
		}
		ids, sigs, keys = nil, nil, nil
		return err
	}
	signers := r.signers(r.view)
	for _, id := range sortedKeys(r.openWithdraw) {
		w := r.openWithdraw[id]
		for _, s := range signers {
			// The contract address is part of the key, because it's part of the signature.
			key := r.signKey(fmt.Sprintf("sign %s %d", r.view.Minter, id), s)
			if !r.todo(key) {
				continue
			}
			sig, err := SignDigest(s.key, Digest(r.view.Domain, HashDeliver(bigU(id), w.Asset, w.To, w.Amount)))
			if err != nil {
				return err
			}
			ids, sigs, keys = append(ids, bigU(id)), append(sigs, sig), append(keys, key)
			if len(ids) == batchSize {
				if err := flush(); err != nil {
					return err
				}
				if batches++; batches == maxBatches {
					return nil // the other duties need their turn
				}
			}
		}
	}
	return flush()
}

// signSet signs a pending validator set after computing the same weights from
// live stake.
func (r *Runner) signSet(ctx context.Context) error {
	v := r.view
	key := "set " + v.Minter.Hex() + v.PendingHash.Hex()
	if !v.hasNext() || !r.todo(key) {
		return nil
	}
	h := r.voter(v) // only the active set's signatures count
	if h == nil {
		return nil
	}
	if err := r.checkSet(ctx, v.Pending); err != nil {
		r.fail(key, 30*time.Second)
		return fmt.Errorf("not signing set %d: %w", numberOf(v.Pending.Nonce), err)
	}
	sig, err := SignDigest(h.key, Digest(v.Domain, HashSet(v.Pending.set())))
	if err != nil {
		return err
	}
	return r.report(key, h.hub.Send(ctx, &hubABI, r.hub.Addr, "signSet", [32]byte(v.PendingHash), sig),
		"bridge: signed a validator-set update", "set", numberOf(v.Pending.Nonce))
}

func (r *Runner) checkSet(ctx context.Context, s SetData) error {
	var errs []error
	// The state before and after the block it was made in, and as it is now: the node
	// may not keep state that old.
	for _, at := range []*big.Int{bigU(s.Height), bigU(s.Height - 1), nil} {
		stakes, err := r.hub.StakesAt(ctx, at, s)
		if err == nil {
			err = checkWeights(s, stakes)
		}
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errs[len(errs)-1]
}

func (r *Runner) readActions(ctx context.Context) error {
	all := time.Since(r.actionsAt) > slowReread
	var ns []uint64
	for _, n := range sortedKeys(r.openActions) {
		if all || interesting(r.openActions[n]) {
			ns = append(ns, n)
		}
	}
	if all {
		r.actionsAt = time.Now()
	}
	for r.nextAction <= r.view.Actions || len(ns) > 0 {
		if len(ns) == 0 {
			ns = upTo(r.nextAction, min(r.view.Actions, r.nextAction+manyOpen-1))
		}
		list, err := r.hub.ActionList(ctx, ns)
		if err != nil {
			return err
		}
		for i, a := range list {
			if finished(a) {
				delete(r.openActions, ns[i])
			} else {
				r.openActions[ns[i]] = a
			}
			r.nextAction = max(r.nextAction, ns[i]+1)
		}
		ns = nil
	}
	r.shareActions()
	r.announceUpgrades(ctx)
	return nil
}

// announceUpgrades repeats every hour that new code is on its way. Whoever steals
// 75% of the keys can vote for it too, so an operator who doesn't know it must see it.
func (r *Runner) announceUpgrades(ctx context.Context) {
	warn := func(key string, target, code common.Address, at time.Time) {
		r.logEvery("upgrade "+key, time.Hour, "BRIDGE UPGRADE: if you don't know about it, vote now: bridge pause",
			fmt.Errorf("%s gets the code %s from %s on", target, code, at.UTC().Format(time.DateTime+" MST")))
	}
	for n, a := range r.openActions {
		if a.Kind != KindUpgradeLocal || a.PassedAt == 0 || a.CreatedAt <= r.view.PausedAt || replaced(n, a, r.openActions) {
			continue
		}
		now, err := read1[common.Address](ctx, r.hub.c, &proxyABI, a.Target, nil, "currentCode")
		if err == nil && now == common.BigToAddress(a.Value) {
			continue // a vote that stopped another one
		}
		wait, err := votesRead[*big.Int](ctx, r.hub, "upgradeDelay")
		if err != nil {
			wait = new(big.Int)
		}
		warn(fmt.Sprintf("%d", n), a.Target, common.BigToAddress(a.Value), unix(a.PassedAt+wait.Uint64()))
	}
	r.messengerMu.Lock()
	b := r.shared.bnb
	r.messengerMu.Unlock()
	if b != nil && b.Upgrade.ReadyAt != 0 && !r.upgradeEnded(b.Upgrade, r.view, r.openActions) {
		warn(fmt.Sprintf("BNB %d", b.Upgrade.Nonce), b.Upgrade.Target, b.Upgrade.Code, unix(b.Upgrade.ReadyAt))
	}
}

// replaced reports whether a newer vote about the same thing has passed.
func replaced(n uint64, a Action, actions map[uint64]Action) bool {
	for m, b := range actions {
		if m > n && b.PassedAt != 0 && actionGroup(b.Kind, b.Target) == actionGroup(a.Kind, a.Target) {
			return true
		}
	}
	return false
}

// upgradeEnded reports whether SteemVM's validators have ended an upgrade that still
// waits on BNB, by a pause or by a newer vote that's on its way.
func (r *Runner) upgradeEnded(u nextUpgrade, v *View, actions map[uint64]Action) bool {
	a := Action{Kind: KindUpgradeRemote, Target: u.Target}
	return u.Nonce>>32 <= v.PausedAt || replaced(numberOf(u.Nonce), a, actions)
}

func clock(t uint64) string   { return unix(t).UTC().Format(time.DateTime + " MST") }
func unix(t uint64) time.Time { return time.Unix(int64(t), 0) } //nolint:gosec // block times fit

// signActions approves messengers joining and leaving. Everything else (tokens,
// limits, prices, RPC addresses, unpausing, upgrades) needs the operator's command.
func (r *Runner) signActions(ctx context.Context) error {
	for _, n := range sortedKeys(r.openActions) {
		a := r.openActions[n]
		key := pauseKey(r.view, n)
		if a.Carried || (a.Kind != KindAddMessenger && a.Kind != KindRemoveMessenger) || !r.ready(key) {
			continue
		}
		todo := r.unsigned(key)
		if len(todo) == 0 {
			continue
		}
		if a.PassedAt != 0 && time.Since(unix(a.PassedAt)) < selfCarryAfter {
			continue // enough signatures, unless BNB still holds another set and nobody could carry it
		}
		if err := r.checkMessengerAction(ctx, n, a); err != nil {
			r.fail(key, 30*time.Second)
			r.logEvery(key, 10*time.Minute, fmt.Sprintf("bridge: not approving action %d (%s %s) yet", n, KindName(a.Kind), a.Target), err)
			continue
		}
		for _, s := range todo {
			if err := r.report(r.signKey(key, s), SignAction(ctx, r.hub, s.key, r.view.Domain, n, a), "bridge: approved",
				"action", n, "kind", KindName(a.Kind), "messenger", a.Target); err != nil {
				return err
			}
		}
	}
	return nil
}

// unsigned are this validator's signers that haven't signed something yet.
func (r *Runner) unsigned(key string) []signer {
	var out []signer
	for _, s := range r.signers(r.view) {
		if r.todo(r.signKey(key, s)) {
			out = append(out, s)
		}
	}
	return out
}

func (r *Runner) checkMessengerAction(ctx context.Context, n uint64, a Action) error {
	messengers, err := r.hub.Messengers(ctx)
	if err != nil {
		return err
	}
	info := messengers[a.Target]
	if info.OpenVote == nil || info.OpenVote.Uint64() != n {
		return errors.New("a newer request replaced it")
	}
	bonded, err := setsRead[bool](ctx, r.hub, "bonded", a.Target)
	if err != nil {
		return err
	}
	if a.Kind == KindRemoveMessenger {
		return nil // the hub only creates these for the messenger itself, or when it isn't bonded
	}
	if !bonded {
		return errors.New("its validator is jailed or not bonded")
	}
	need, err := hubRead[*big.Int](ctx, r.hub, "messengerMinBalance")
	if err != nil {
		return err
	}
	have, err := r.remote.Balance(ctx, a.Target)
	if err != nil {
		return err
	}
	if have.Cmp(need) < 0 {
		return fmt.Errorf("it holds %s, needs %s", Units(have), Units(need))
	}
	return nil
}

// SignAction signs a proposed action and stores the signature, which is also
// the vote. a must be what the hub holds as action n.
func SignAction(ctx context.Context, h *Hub, key *ecdsa.PrivateKey, domain common.Hash, n uint64, a Action) error {
	sig, err := SignDigest(key, Digest(domain, a.hash(n)))
	if err != nil {
		return err
	}
	spare := uint64(250_000)
	if a.Kind == KindPause { // the last signature also ends every raise, token by token
		spare = 1_500_000
	}
	return h.sendGas(ctx, spare, &hubABI, h.Addr, "signAction", bigU(n), sig)
}

// openVote finds the vote about a change that still collects signatures or
// waits to take effect. One that's stuck doesn't count: it needs a new vote.
func openVote(ctx context.Context, h *Hub, count uint64, kind uint8, target common.Address, value *big.Int) (uint64, Action, error) {
	ns := upTo(max(1, count-min(count, 1000)), count)
	list, err := h.ActionList(ctx, ns)
	if err != nil {
		return 0, Action{}, err
	}
	for i := len(list) - 1; i >= 0; i-- {
		a := list[i]
		if a.Kind != kind || a.Target != target || a.Value.Cmp(value) != 0 || finished(a) || replaceable(a, time.Now()) {
			continue
		}
		open, err := votesRead[bool](ctx, h, "isOpen", bigU(ns[i]))
		if err != nil || open {
			return ns[i], a, err
		}
	}
	return 0, Action{}, nil
}

// Vote signs the open vote about a change, or proposes it first. h pays for it; the
// vote is key's.
func Vote(ctx context.Context, h *Hub, key *ecdsa.PrivateKey, v *View, kind uint8, target common.Address, value *big.Int) (uint64, Action, error) {
	n, a, err := openVote(ctx, h, v.Actions, kind, target, value)
	if err != nil {
		return 0, a, err
	}
	if n == 0 {
		// Somebody else may propose the same at this moment; then theirs is signed.
		if err := h.Send(ctx, &votesABI, h.Votes, "propose", kind, target, value); err != nil && !isRevert(err, "AlreadyDone") {
			return 0, a, err
		}
		count, err := votesRead[*big.Int](ctx, h, "count")
		if err != nil {
			return 0, a, err
		}
		if n, a, err = openVote(ctx, h, count.Uint64(), kind, target, value); err != nil {
			return 0, a, err
		}
		if n == 0 {
			return 0, a, errors.New("the vote was proposed but isn't open")
		}
	}
	return n, a, SignAction(ctx, h, key, v.Domain, n, a)
}

// -------------------------------------------------------------------- BNB side

func (r *Runner) trackFor(minter common.Address) *track {
	for _, t := range r.tracks {
		if t.minter == minter {
			return t
		}
	}
	c := r.store.s.Minters[minter.Hex()]
	t := &track{minter: minter, cur: cursors{Return: max(1, c.Return), Delivery: c.Delivery},
		returns: map[uint64]Return{}, deliver: map[uint64]Delivery{}, doubt: map[uint64]Delivery{}}
	r.tracks = append(r.tracks, t)
	return t
}

func (r *Runner) readBNB(ctx context.Context) error {
	r.trackFor(r.view.Minter)
	var errs []error
	for i := 0; i < len(r.tracks); i++ {
		t := r.tracks[i]
		current := t.minter == r.view.Minter
		if !current && time.Since(t.lastAt) < 30*time.Second {
			continue
		}
		var want []uint64
		for n, a := range r.openActions {
			if remoteKind(a.Kind) && a.PassedAt != 0 && !a.Carried {
				want = append(want, a.nonce(n))
			}
		}
		sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
		a, names, err := r.remote.snapshot(ctx, t.minter, t.cur, want)
		if errors.Is(err, errDisagree) {
			r.log.Error("bridge: BNB RPC providers contradict each other, waiting", "providers", strings.Join(names, ", "))
		}
		if current {
			r.watchAgreement(err == nil && a.view() != nil)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t.last, t.lastAt = a, time.Now()
		if current {
			r.shareBNB(t.minter, a.view())
			before := r.store.alarm()
			if err := r.checkHealth(ctx, t, a); err != nil {
				errs = append(errs, err)
			}
			if before == "" && r.store.alarm() != "" {
				return errors.Join(errs...)
			}
		}
		for k, x := range a.Returns {
			n := t.cur.Return + uint64(k) //nolint:gosec // small
			t.returns[n] = x
			r.expectPayouts(t.minter, n)
		}
		t.cur.Return += uint64(len(a.Returns))
		for k, x := range a.Deliveries {
			t.deliver[t.cur.Delivery+uint64(k)] = x //nolint:gosec // small
		}
		t.cur.Delivery += uint64(len(a.Deliveries))
	}
	return errors.Join(errs...)
}

// watchAgreement tells the operator when BNB can't be judged for a while: nobody would
// notice otherwise that the alarm is off.
func (r *Runner) watchAgreement(agree bool) {
	if agree {
		r.agreedAt = time.Now()
	} else if blind := time.Since(r.agreedAt); blind > time.Minute {
		r.logEvery("blind", 5*time.Minute, "BRIDGE: this oracle can't tell what happens on BNB, so it couldn't notice a theft",
			fmt.Errorf("no two RPC providers have said the same for %s", blind.Round(time.Second)))
	}
}

// checkHealth compares both chains. More wrapped tokens than are locked on the
// token's home chain, a delivery nobody asked for, or a validator set or an
// unpause SteemVM doesn't know means someone else signs with our keys or a
// contract is broken: stop signing at once and vote to pause. A single reading
// proves nothing: this node may be behind, or a payout lands between two reads.
// During an alarm it writes down everything that's wrong, for the operator to accept.
func (r *Runner) checkHealth(ctx context.Context, t *track, a *agreed) error {
	for _, d := range a.Recent {
		if !d.Id.IsUint64() { // there can't be such an id
			key, p := "delivery "+d.Id.String(), problem{Why: r.unasked(ctx, d)}
			if r.store.accepted(key, p) {
				continue
			}
			return r.alarm(map[string]problem{key: p}, p.Why)
		}
		t.doubt[d.Id.Uint64()] = d
	}
	if r.age > nodeNotSecure {
		return nil // it may not know yet what BNB already has
	}
	problems := map[string]problem{}
	ids := sortedKeys(t.doubt)
	list, err := r.hub.Withdrawals(ctx, ids) // newer than the BNB read
	if err != nil {
		return err
	}
	for i, w := range list {
		d := t.doubt[ids[i]]
		if w.Amount.Sign() == 0 || w.Asset != d.Asset || w.To != d.To || w.Amount.Cmp(d.Amount) != 0 {
			key, p := "delivery "+d.Id.String(), problem{Why: r.unasked(ctx, d)}
			if problems[key] = p; r.store.accepted(key, p) {
				delete(t.doubt, ids[i])
			}
		} else {
			delete(t.doubt, ids[i])
		}
	}
	for id, row := range r.tokens {
		here, err := r.hub.held(ctx, id, row) // newer than the BNB read, so a payout can't look like a shortfall
		if err != nil {
			return err
		}
		over, wrong := 0, 0
		var there, missing *big.Int
		var other common.Address
		for _, s := range a.States {
			x := s.asset(id)
			if x == nil { // that provider is behind
				continue
			}
			if x.Token != row.RemoteToken {
				wrong++
				other = x.Token
			}
			minted, locked := x.Amount, here
			if row.Info.ChainId == r.hub.RemoteChainID {
				minted, locked = here, x.Amount
			}
			if short := new(big.Int).Sub(minted, locked); short.Sign() > 0 {
				over++
				if missing == nil || short.Cmp(missing) < 0 { // what two of them say at least
					missing, there = short, x.Amount
				}
			}
		}
		if over >= 2 {
			problems[fmt.Sprintf("supply %d", id)] = problem{fmt.Sprintf("more %s was minted than is locked: %s on SteemVM, %s on BNB", row.Info.Label(),
				UnitsOf(here, row.Info.Decimals), UnitsOf(there, row.Info.Decimals)), missing}
		}
		if wrong >= 2 {
			problems[fmt.Sprintf("contract %d %s", id, other)] = problem{Why: fmt.Sprintf("BNB uses another contract for %s than SteemVM's list: %s", row.Info.Label(), other)}
		}
	}
	if b := a.view(); b != nil {
		active, queued, err := strangeSet(b, r.knownSet(ctx))
		if err != nil {
			return err
		}
		if active {
			problems["set "+b.SetHash.Hex()] = problem{Why: fmt.Sprintf("BNB uses the validator set %s, which SteemVM never made", b.SetHash)}
		}
		if queued {
			next := common.Hash(b.Next.Hash)
			why := fmt.Sprintf("the validator set %s waits on BNB, which SteemVM never made", next)
			if b.Next.Level >= setStrong {
				why += ". 90% signed it, so a pause doesn't stop it: replace the bridge keys with a new set before " + clock(b.Next.ReadyAt)
			}
			problems["next set "+next.Hex()] = problem{Why: why}
		} else if b.Next.Level == setSlow {
			r.logEvery("slow set", time.Hour, "BRIDGE: only two thirds signed the validator set that waits on BNB",
				fmt.Errorf("set %d takes effect there on %s; a pause stops it", numberOf(b.Next.Nonce), clock(b.Next.ReadyAt)))
		}
		if strange, err := strangeUpgrade(b, r.vote(ctx)); err != nil {
			return err
		} else if strange {
			problems[fmt.Sprintf("upgrade %d %s", b.Upgrade.Nonce, b.Upgrade.Code)] = problem{Why: fmt.Sprintf("new code %s for %s waits on BNB, which SteemVM's validators didn't vote for", b.Upgrade.Code, b.Upgrade.Target)}
		}
		if strangeUnpause(r.view, b) {
			problems[fmt.Sprintf("unpause %d", b.LastPause)] = problem{Why: "BNB was unpaused, but SteemVM's validators didn't vote for that"}
		}
	}
	if r.store.alarm() != "" {
		return r.store.recordProblems(problems)
	}
	for key, p := range problems {
		if r.store.accepted(key, p) {
			delete(problems, key)
		}
	}
	if why := r.suspects.look(problems, r.blockAt); why != "" {
		return r.alarm(problems, why)
	}
	for _, p := range problems {
		r.logEvery("suspect", 30*time.Second, "bridge: something looks wrong, checking again", errors.New(p.Why))
	}
	return nil
}

func (r *Runner) unasked(ctx context.Context, d Delivery) string {
	return fmt.Sprintf("BNB delivered %s to %s as transfer %s, which SteemVM never requested", r.hub.Amount(ctx, d.Asset, d.Amount), d.To, d.Id)
}

// knownSet reports whether the hub made a validator set.
func (r *Runner) knownSet(ctx context.Context) func(common.Hash) (bool, error) {
	return func(h common.Hash) (bool, error) {
		s, err := r.hub.Set(ctx, h)
		return s.Nonce != 0, err
	}
}

// vote reads one of SteemVM's votes.
func (r *Runner) vote(ctx context.Context) func(uint64) (Action, error) {
	return func(n uint64) (Action, error) { return r.hub.Action(ctx, n) }
}

// held is what SteemVM holds of a token: what's locked, or the supply of a
// wrapped one.
func (h *Hub) held(ctx context.Context, asset uint32, t TokenRow) (*big.Int, error) {
	if t.Info.ChainId == h.RemoteChainID {
		return read1[*big.Int](ctx, h.c, &tokenABI, t.SvmToken, nil, "totalSupply")
	}
	return custodyRead[*big.Int](ctx, h, "locked", asset)
}

func (r *Runner) alarm(problems map[string]problem, why string) error {
	r.log.Error("BRIDGE ALARM: signing stopped, voting to pause", "reason", why)
	r.suspects = suspicions{}
	return r.store.update(func(s *savedState) { s.Alarm, s.Problems = why, problems })
}

// votePause joins the open pause vote, or starts one, until both sides stand
// still.
func (r *Runner) votePause(ctx context.Context) error {
	h := r.voter(r.view)
	if h == nil {
		return nil
	}
	r.messengerMu.Lock()
	b := r.shared.bnb
	r.messengerMu.Unlock()
	strange := false
	if b != nil {
		var err error
		if _, strange, err = strangeSet(b, r.knownSet(ctx)); err != nil {
			return err
		}
		strange = strange && b.Next.Level < setStrong // no pause stops that one, only the validators' own set
		code, err := strangeUpgrade(b, r.vote(ctx))
		if err != nil {
			return err
		}
		strange = strange || code
	}
	if !r.ready("pause") {
		return nil
	}
	// With every key that counts: BNB may hold the active set, or the next one already.
	with := []signer{h.signer}
	for _, s := range r.signers(r.view) {
		if s != h.signer {
			with = append(with, s)
		}
	}
	has := func(n uint64, s signer) bool {
		return r.done[r.signKey(pauseKey(r.view, n), s)] == r.view.ActiveHash
	}
	n, a, signed := pauseVote(r.view, r.openActions, time.Now(), func(n uint64) bool {
		return !slices.ContainsFunc(with, func(s signer) bool { return !has(n, s) })
	})
	// One that passed is signed too until it's on BNB: that chain may still hold a set in
	// which the signatures so far weigh too little.
	wanted := pauseWanted(r.view, b, strange, r.openActions, time.Now())
	if signed || (n == 0 && !wanted) || (a.PassedAt == 0 && !wanted) {
		return nil
	}
	from := h.hub.payer(ctx, r.cfg.OperatorKey)
	if from != h.hub {
		r.logEvery("payer", 10*time.Minute, "bridge: the operator address pays for this validator's pause vote", errors.New("the bridge key has no STEEM"))
	}
	later := func(err error) error {
		r.retry["pause"] = backoff{until: time.Now().Add(3 * time.Second)}
		return err
	}
	if n == 0 {
		var err error
		if n, a, err = Vote(ctx, from, h.key, r.view, KindPause, common.Address{}, new(big.Int)); err != nil && !isRevert(err, "AlreadyDone") {
			return later(err)
		}
		r.mark(r.signKey(pauseKey(r.view, n), h.signer))
		r.log.Info("bridge: voted to pause", "action", n)
	}
	for _, s := range with {
		if has(n, s) {
			continue
		}
		err := SignAction(ctx, from, s.key, r.view.Domain, n, a)
		if err != nil && !isRevert(err, "AlreadyDone", "Expired") { // expired: it no longer counts
			return later(err)
		}
		r.mark(r.signKey(pauseKey(r.view, n), s))
		if err == nil {
			r.log.Info("bridge: voted to pause", "action", n)
		}
	}
	return nil
}

func pauseKey(v *View, n uint64) string { return fmt.Sprintf("action %s %d", v.Minter, n) }

func (r *Runner) confirmSet(ctx context.Context) error {
	t := r.trackFor(r.view.Minter)
	if t.last == nil || t.last.Set == nil {
		return nil
	}
	s := t.last.Set
	if numberOf(s.SetNonce) != numberOf(r.view.Active.Nonce)+1 {
		return nil
	}
	key := "confirm set " + s.SetHash.Hex()
	if !r.todo(key) {
		return nil
	}
	err := r.hub.Send(ctx, &hubABI, r.hub.Addr, "confirmSetUpdate", [32]byte(s.SetHash), s.SetCarrier)
	if isRevert(err, "Unknown") { // the others completed it a moment ago, or it's an alarm
		return nil
	}
	return r.report(key, err,
		"bridge: confirmed the new validator set on BNB", "set", numberOf(s.SetNonce))
}

func (r *Runner) confirmReturns(ctx context.Context) error {
	var errs []error
	for _, t := range r.tracks {
		for n := range t.returns {
			if r.settledReturn(t.minter, n) {
				delete(t.returns, n)
			}
		}
		var facts []ReturnFact
		var keys []string
		var ns []uint64
		for _, n := range sortedKeys(t.returns) {
			if _, ok := r.tokens[t.returns[n].Asset]; !ok { // BNB listed it a moment ago; SteemVM follows once that's confirmed
				continue
			}
			if r.todo(returnKey(t, n)) && len(ns) < manyOpen {
				ns = append(ns, n)
			}
		}
		list, err := r.hub.ReturnStates(ctx, t.minter, ns)
		if err != nil {
			return err
		}
		for i, st := range list {
			n, key := ns[i], returnKey(t, ns[i])
			if st.FinalizedAt != 0 {
				r.mark(key)
				continue
			}
			if len(facts) < batchSize {
				x := t.returns[n]
				facts = append(facts, ReturnFact{t.minter, bigU(n), x.Asset, x.Sender, x.To, x.Amount})
				keys = append(keys, key)
			}
		}
		errs = append(errs, confirmBatch(ctx, r, 250_000, "confirmReturns", "bridge: confirmed returns from BNB", facts, keys))
	}
	return errors.Join(errs...)
}

func returnKey(t *track, n uint64) string { return fmt.Sprintf("return %s %d", t.minter, n) }

func (r *Runner) confirmDeliveries(ctx context.Context) error {
	var errs []error
	for _, t := range r.tracks {
		var facts []CarriedFact
		var keys []string
		at := firstN(sortedKeys(t.deliver), manyOpen)
		ids := make([]uint64, len(at))
		for i, k := range at {
			ids[i] = t.deliver[k].Id.Uint64()
		}
		list, err := r.hub.Withdrawals(ctx, ids)
		if err != nil {
			return err
		}
		for i, w := range list {
			d := t.deliver[at[i]]
			if w.Delivered {
				delete(t.deliver, at[i])
				continue
			}
			if w.Asset != d.Asset || w.To != d.To || w.Amount.Cmp(d.Amount) != 0 {
				if r.store.accepted("delivery "+d.Id.String(), problem{}) {
					delete(t.deliver, at[i]) // stolen, and the operator knows
					continue
				}
				r.logEvery("differs", time.Minute, "bridge: not confirming a delivery", errors.New(r.unasked(ctx, d))) // checkHealth raises the alarm
				continue
			}
			key := fmt.Sprintf("delivery %d", ids[i])
			if len(facts) == batchSize || !r.todo(key) {
				continue
			}
			facts, keys = append(facts, CarriedFact{d.Id, d.Messenger}), append(keys, key)
		}
		errs = append(errs, confirmBatch(ctx, r, 250_000, "confirmDeliveries", "bridge: confirmed deliveries on BNB", facts, keys))
	}
	return errors.Join(errs...)
}

func firstN(list []uint64, n int) []uint64 { return list[:min(n, len(list))] }

func (r *Runner) confirmActions(ctx context.Context) error {
	spare := uint64(250_000)
	var facts []CarriedFact
	var keys []string
	for _, t := range r.tracks {
		if t.last == nil {
			continue
		}
		for _, x := range t.last.Actions {
			n := numberOf(x.Nonce)
			a, ok := r.openActions[n]
			if !ok || a.Carried || a.nonce(n) != x.Nonce || x.Hash != a.hash(n) {
				continue
			}
			if a.Kind == KindAddToken {
				if err := r.checkAdded(ctx, targetAsset(a.Target), t.last.States); err != nil {
					r.logEvery("added", time.Minute, "bridge: not confirming a new token", err)
					continue
				}
				spare += listingGas
			}
			key := fmt.Sprintf("carried %d", n)
			if r.todo(key) {
				facts, keys = append(facts, CarriedFact{bigU(n), x.Messenger}), append(keys, key)
			}
		}
	}
	return confirmBatch(ctx, r, spare, "confirmActions", "bridge: confirmed actions on BNB", facts, keys)
}

// checkAdded makes sure BNB uses the token contract SteemVM is about to record.
func (r *Runner) checkAdded(ctx context.Context, asset uint32, states []*remoteState) error {
	info, err := r.hub.TokenInfo(ctx, asset)
	if err != nil {
		return err
	}
	want := info.Token
	if info.ChainId != r.hub.RemoteChainID {
		if want, err = tokensRead[common.Address](ctx, r.hub, "wrappedAt", asset); err != nil {
			return err
		}
	}
	same := 0
	for _, s := range states {
		if x := s.asset(asset); x != nil && x.Token == want {
			same++
		}
	}
	if same < 2 {
		return fmt.Errorf("%s (token %d) should be at %s on BNB, but %d of %d providers show that", info.Label(), asset, want, same, len(states))
	}
	return nil
}

// confirmBatch reports several facts in one transaction. If the batch is
// refused, each goes alone, so one bad record can't block the others.
func confirmBatch[T any](ctx context.Context, r *Runner, spare uint64, method, msg string, facts []T, keys []string) error {
	if len(facts) == 0 {
		return nil
	}
	err := r.hub.sendGas(ctx, spare, &hubABI, r.hub.Addr, method, facts)
	if err == nil {
		r.mark(keys...)
		r.log.Info(msg, "count", len(facts), "what", strings.Join(keys, ", "))
		return nil
	}
	if len(facts) == 1 {
		return r.report(keys[0], err, msg)
	}
	var errs []error
	for i := range facts {
		errs = append(errs, r.report(keys[i], r.hub.sendGas(ctx, spare, &hubABI, r.hub.Addr, method, facts[i:i+1]), msg, "what", keys[i]))
	}
	return errors.Join(errs...)
}

// save remembers where to resume: before the oldest thing still open.
func (r *Runner) save(context.Context) error {
	w, a := r.nextWithdrawal, r.nextAction
	for id := range r.openWithdraw {
		w = min(w, id)
	}
	for n := range r.openActions {
		a = min(a, n)
	}
	m := map[string]cursors{}
	for _, t := range r.tracks {
		c := t.cur
		for n := range t.returns {
			c.Return = min(c.Return, n)
		}
		for i := range t.deliver {
			c.Delivery = min(c.Delivery, i)
		}
		m[t.minter.Hex()] = c
	}
	open := r.unpaidNumbers()
	return r.store.update(func(s *savedState) { s.Withdrawal, s.Action, s.Minters, s.Unpaid = w, a, m, open })
}

// ------------------------------------------------------------------ bookkeeping

// todo reports whether something still has to be reported for the current set.
func (r *Runner) todo(key string) bool {
	return r.done[key] != r.view.ActiveHash && r.ready(key)
}

func (r *Runner) mark(keys ...string) {
	for _, k := range keys {
		r.done[k] = r.view.ActiveHash
		delete(r.retry, k)
	}
}

func (r *Runner) ready(key string) bool { return time.Now().After(r.retry[key].until) }

// fail waits before trying again: twice as long each time, up to an hour.
func (r *Runner) fail(key string, first time.Duration) { r.retry[key] = r.retry[key].longer(first) }

// report handles the outcome of one report: done, already done, or try later.
func (r *Runner) report(key string, err error, msg string, kv ...any) error {
	if err == nil {
		r.log.Info(msg, kv...)
	}
	if err == nil || isRevert(err, "AlreadyDone") {
		r.mark(key)
		return nil
	}
	r.fail(key, 5*time.Second)
	return fmt.Errorf("%s: %w", key, err)
}

func sortedKeys[V any](m map[uint64]V) []uint64 {
	out := make([]uint64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// rank orders addresses for one item, the same way on every oracle.
func rank(list []common.Address, item string) []common.Address {
	out := append([]common.Address(nil), list...)
	h := func(a common.Address) common.Hash { return crypto.Keccak256Hash([]byte(item), a[:]) }
	sort.Slice(out, func(i, j int) bool { return h(out[i]).Cmp(h(out[j])) < 0 })
	return out
}

// rankFirst is rank with one address moved to the front.
func rankFirst(list []common.Address, item string, first common.Address) []common.Address {
	out := rank(list, item)
	for i, a := range out {
		if a == first {
			copy(out[1:i+1], out[:i])
			out[0] = first
			break
		}
	}
	return out
}

func indexOf(list []common.Address, a common.Address) int {
	for i, x := range list {
		if x == a {
			return i
		}
	}
	return len(list)
}

// Units prints an 18-decimal amount without trailing zeros.
func Units(v *big.Int) string { return UnitsOf(v, 18) }

// UnitsOf does so for any number of decimals.
func UnitsOf(v *big.Int, decimals uint8) string {
	if v == nil {
		return "0"
	}
	q, m := new(big.Int).QuoRem(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil), new(big.Int))
	s := q.String()
	if m.Sign() != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%0*s", int(decimals), m.Abs(m).String()), "0")
	}
	return s
}

// ParseUnits reads a decimal amount with up to 18 decimals.
func ParseUnits(s string) (*big.Int, error) { return ParseUnitsOf(s, 18) }

// LimitOf prints a cap or daily limit, and ParseLimitOf reads one. "none" is the
// highest number the contracts take.
func LimitOf(v *big.Int, decimals uint8) string {
	if v.Cmp(maxAmount) >= 0 {
		return "none"
	}
	return UnitsOf(v, decimals)
}

func ParseLimitOf(s string, decimals uint8) (*big.Int, error) {
	if strings.EqualFold(s, "none") {
		return new(big.Int).Set(maxAmount), nil
	}
	return ParseUnitsOf(s, decimals)
}

// ParseUnitsOf does so for any number of decimals.
func ParseUnitsOf(s string, decimals uint8) (*big.Int, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" || len(frac) > int(decimals) || strings.Trim(whole+frac, "0123456789") != "" {
		return nil, fmt.Errorf("%q is not an amount with up to %d decimals", s, decimals)
	}
	v, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", int(decimals)-len(frac)), 10)
	if !ok || v.Sign() < 0 {
		return nil, fmt.Errorf("%q is not an amount", s)
	}
	return v, nil
}

// RunForever starts the bridge and keeps trying while the node isn't ready yet.
func RunForever(ctx context.Context, cfg Config, log Logger) {
	var said string
	var saidAt time.Time
	for {
		err := guarded(func() error {
			cfg, err := cfg.resolved(ctx)
			if err != nil {
				return err
			}
			r, err := New(ctx, cfg, log)
			if err != nil {
				return err
			}
			return r.Run(ctx)
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNoBridge) && cfg.Optional {
			return // nobody asked for one
		}
		if err != nil && (err.Error() != said || time.Since(saidAt) > 5*time.Minute) {
			said, saidAt = err.Error(), time.Now()
			log.Error("bridge not running, trying again", "err", err)
		}
		if !sleep(ctx, 15*time.Second) {
			return
		}
	}
}

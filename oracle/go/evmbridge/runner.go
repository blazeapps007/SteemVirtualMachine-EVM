package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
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
	StateDir    string
	RPCs        []RPC  // the operator's own BNB RPCs; empty = the shared list on the hub
	RPCChainID  uint64 // the chain those RPCs are for

	Relayer        bool
	RelayerMinFee  *big.Int
	RelayerPayee   common.Address
	RelayerMaxCost *big.Int // most BNB to spend per day, in wei

	Interval       time.Duration // pass over SteemVM
	RemoteInterval time.Duration // pass over BNB
	Turn           time.Duration // how long a relayer or payer has before the next one may act
}

// DefaultTurn is how long one relayer's turn lasts on each chain. It must be the
// same on every oracle.
func DefaultTurn(chainID uint64) time.Duration {
	if chainID == 11155111 { // Sepolia: 12-second blocks
		return 60 * time.Second
	}
	return 20 * time.Second
}

const batchSize = 10

// Runner does one validator's bridge duties.
type Runner struct {
	cfg      Config
	log      Logger
	hub      *Hub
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

	suspect int // health checks failed in a row

	relayMu sync.Mutex
	relay   relayView
}

// track follows one BNB contract. After a migration the old one is still read,
// so its last returns and deliveries count.
type track struct {
	minter  common.Address
	cur     cursors
	returns map[uint64]Return
	deliver map[uint64]Delivery
	last    *agreed
	lastAt  time.Time
}

type backoff struct {
	until time.Time
	wait  time.Duration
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
	st, err := openStore(cfg.StateDir, hub.Addr)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		cfg: cfg, log: log, hub: hub, store: st,
		operator:       crypto.PubkeyToAddress(cfg.OperatorKey.PublicKey),
		remote:         NewRemote(hub.RemoteChainID, hub.Self),
		nextWithdrawal: max(1, st.s.Withdrawal), openWithdraw: map[uint64]Withdrawal{},
		nextAction: max(1, st.s.Action), openActions: map[uint64]Action{},
		done: map[string]common.Hash{}, retry: map[string]backoff{}, logged: map[string]time.Time{},
	}
	return r, nil
}

// Run works until ctx ends. Every failure is logged and retried.
func (r *Runner) Run(ctx context.Context) error {
	r.log.Info("bridge started", "hub", r.hub.Addr, "remote_chain", r.hub.RemoteChainID,
		"operator", r.operator, "bridge_key", r.hub.Self, "relayer", r.cfg.Relayer)
	if a := r.store.alarm(); a != "" {
		r.log.Error("bridge alarm is set: not signing anything. Clear it with `bridge clear-alarm` once it's understood", "alarm", a)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runRelayer(ctx)
	}()
	var rpcAt, remoteAt time.Time
	for {
		if time.Since(rpcAt) > time.Hour || len(r.remote.Names()) == 0 {
			if err := r.loadRPCs(ctx); err != nil {
				r.logEvery("rpcs", time.Minute, "cannot load the BNB RPC list", err)
			} else {
				rpcAt = time.Now()
			}
		}
		if err := r.pass(ctx, &remoteAt); err != nil && ctx.Err() == nil {
			r.logEvery("pass", 30*time.Second, "bridge pass failed", err)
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

// pass runs every duty once. One failing duty never stops the others.
func (r *Runner) pass(ctx context.Context, remoteAt *time.Time) error {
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
	if v.Retired {
		return errors.New("the hub is retired")
	}
	step := func(name string, f func(context.Context) error) {
		if ctx.Err() != nil {
			return
		}
		if err := f(ctx); err != nil && ctx.Err() == nil {
			r.logEvery("step "+name, 30*time.Second, "bridge: "+name+" failed", err)
		}
	}
	step("registering the bridge key", r.ensureRegistered)
	if !v.started() {
		return nil
	}
	remoteDue := time.Since(*remoteAt) >= r.cfg.RemoteInterval
	if remoteDue {
		*remoteAt = time.Now()
		step("reading BNB", r.readBNB)
	}
	step("reading transfers", r.readWithdrawals)
	step("reading actions", r.readActions)
	if r.store.alarm() != "" {
		step("voting to pause", r.votePause)
		return nil
	}
	if !v.canSign(r.hub.Self) {
		r.logEvery("member", 10*time.Minute, "bridge idle", fmt.Errorf("bridge key %s isn't in the validator set yet; it joins with the next set update", r.hub.Self))
		return nil
	}
	step("signing transfers", r.signWithdrawals)
	step("signing a set update", r.signSet)
	step("signing actions", r.signActions)
	if remoteDue {
		step("confirming a set update", r.confirmSet)
		step("confirming returns", r.confirmReturns)
		step("confirming deliveries", r.confirmDeliveries)
		step("confirming actions", r.confirmActions)
	}
	step("paying returns", r.payReturns)
	step("saving", r.save)
	return nil
}

// ensureRegistered links the bridge key to the operator key, once.
func (r *Runner) ensureRegistered(ctx context.Context) error {
	cur, err := setsRead[common.Address](ctx, r.hub, "keyOf", r.operator)
	if err != nil {
		return err
	}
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
		r.fail("register", time.Minute)
		return fmt.Errorf("send about 1 STEEM to the bridge key %s: it pays the gas for reports", r.hub.Self)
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
	r.log.Info("bridge key registered", "operator", r.operator, "bridge_key", r.hub.Self)
	return nil
}

// ---------------------------------------------------------------- SteemVM side

func (r *Runner) readWithdrawals(ctx context.Context) error {
	for ; r.nextWithdrawal <= r.view.LastID; r.nextWithdrawal++ {
		w, err := r.hub.Withdrawal(ctx, r.nextWithdrawal)
		if err != nil {
			return err
		}
		if !w.Delivered && w.Amount.Sign() > 0 {
			r.openWithdraw[r.nextWithdrawal] = w
		}
	}
	// Fees change and deliveries get confirmed: refresh what's still open.
	for _, id := range sortedKeys(r.openWithdraw) {
		w, err := r.hub.Withdrawal(ctx, id)
		if err != nil {
			return err
		}
		if w.Delivered {
			delete(r.openWithdraw, id)
			continue
		}
		r.openWithdraw[id] = w
	}
	r.shareWithdrawals()
	return nil
}

func (r *Runner) signWithdrawals(ctx context.Context) error {
	var ids []*big.Int
	var sigs []Sig
	var keys []string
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
	for _, id := range sortedKeys(r.openWithdraw) {
		w := r.openWithdraw[id]
		// The contract address is part of the key, so a migration signs again.
		key := fmt.Sprintf("sign %s %d", r.view.Minter, id)
		if !r.todo(key) {
			continue
		}
		sig, err := SignDigest(r.cfg.BridgeKey, Digest(r.view.Domain, HashDeliver(bigU(id), w.Asset, w.To, w.Amount)))
		if err != nil {
			return err
		}
		ids, sigs, keys = append(ids, bigU(id)), append(sigs, sig), append(keys, key)
		if len(ids) == batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// signSet signs a pending validator set after computing the same weights from
// live stake.
func (r *Runner) signSet(ctx context.Context) error {
	v := r.view
	key := "set " + v.PendingHash.Hex()
	if v.PendingHash == (common.Hash{}) || v.Pending.Nonce != v.Active.Nonce+1 || !r.todo(key) {
		return nil
	}
	if err := r.checkSet(ctx, v.Pending); err != nil {
		r.fail(key, 30*time.Second)
		return fmt.Errorf("not signing set %d: %w", v.Pending.Nonce, err)
	}
	sig, err := SignDigest(r.cfg.BridgeKey, Digest(v.Domain, HashSet(v.Pending.set())))
	if err != nil {
		return err
	}
	return r.report(key, r.hub.Send(ctx, &hubABI, r.hub.Addr, "signSet", [32]byte(v.PendingHash), sig),
		"bridge: signed a validator-set update", "nonce", v.Pending.Nonce)
}

func (r *Runner) checkSet(ctx context.Context, s SetData) error {
	stakes, err := r.hub.StakesAt(ctx, bigU(s.Height))
	exact := err == nil
	if err != nil { // the node may not keep state that old: compare with now
		if stakes, err = r.hub.StakesAt(ctx, nil); err != nil {
			return err
		}
	}
	signers, weights, err := Weights(stakes)
	if err != nil {
		return err
	}
	if len(signers) != len(s.Signers) {
		return fmt.Errorf("it has %d members, I count %d", len(s.Signers), len(signers))
	}
	for i := range signers {
		diff := int(weights[i]) - int(s.Weights[i])
		if signers[i] != s.Signers[i] || (exact && diff != 0) || diff > WeightTolerance || diff < -WeightTolerance {
			return fmt.Errorf("member %d is %s with %d, I compute %s with %d", i, s.Signers[i], s.Weights[i], signers[i], weights[i])
		}
	}
	return nil
}

func (r *Runner) readActions(ctx context.Context) error {
	for ; r.nextAction <= r.view.Actions; r.nextAction++ {
		a, err := r.hub.Action(ctx, r.nextAction)
		if err != nil {
			return err
		}
		if !finished(a) {
			r.openActions[r.nextAction] = a
		}
	}
	for _, n := range sortedKeys(r.openActions) {
		a, err := r.hub.Action(ctx, n)
		if err != nil {
			return err
		}
		if finished(a) {
			delete(r.openActions, n)
			continue
		}
		r.openActions[n] = a
	}
	r.shareActions()
	return nil
}

// actionLifetime mirrors the hub: votes must reach their threshold within it.
const actionLifetime = 7 * 24 * time.Hour

func finished(a Action) bool {
	if a.PassedAt == 0 {
		return time.Since(unix(a.CreatedAt)) > actionLifetime
	}
	age := time.Since(unix(a.PassedAt))
	if age > 30*24*time.Hour { // e.g. replaced by a newer one and never carried
		return true
	}
	switch a.Kind {
	case KindPause, KindAddRelayer, KindRemoveRelayer, KindMigrate, KindAddToken:
		return a.Carried
	case KindUnpause, KindSetMinAmount, KindSetTokenOpen:
		return a.Carried && a.Applied
	case KindSetCap, KindSetDailyLimit: // a raise still has to be finished on BNB after its wait
		return a.Carried && a.Applied && age > 8*24*time.Hour
	}
	return a.Applied
}

func unix(t uint64) time.Time { return time.Unix(int64(t), 0) } //nolint:gosec // block times fit

// signActions approves relayers joining and leaving. Everything else (tokens,
// limits, RPC addresses, unpausing, migration) needs the operator's command.
func (r *Runner) signActions(ctx context.Context) error {
	for _, n := range sortedKeys(r.openActions) {
		a := r.openActions[n]
		key := fmt.Sprintf("action %s %d", r.view.Minter, n)
		if a.PassedAt != 0 || (a.Kind != KindAddRelayer && a.Kind != KindRemoveRelayer) || !r.todo(key) {
			continue
		}
		if err := r.checkRelayerAction(ctx, n, a); err != nil {
			r.fail(key, 30*time.Second)
			r.logEvery(key, 10*time.Minute, fmt.Sprintf("bridge: not approving action %d (%s %s) yet", n, KindName(a.Kind), a.Target), err)
			continue
		}
		if err := r.report(key, r.signAction(ctx, n, a), "bridge: approved", "action", n, "kind", KindName(a.Kind), "relayer", a.Target); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) checkRelayerAction(ctx context.Context, n uint64, a Action) error {
	relayers, err := r.hub.Relayers(ctx)
	if err != nil {
		return err
	}
	info := relayers[a.Target]
	if info.OpenNonce == nil || info.OpenNonce.Uint64() != n {
		return errors.New("a newer request replaced it")
	}
	bonded, err := setsRead[bool](ctx, r.hub, "bonded", a.Target)
	if err != nil {
		return err
	}
	if a.Kind == KindRemoveRelayer {
		return nil // the hub only creates these for the relayer itself, or when it isn't bonded
	}
	if !bonded {
		return errors.New("its validator is jailed or not bonded")
	}
	need, err := hubRead[*big.Int](ctx, r.hub, "relayerMinBalance")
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

func (r *Runner) signAction(ctx context.Context, n uint64, a Action) error {
	return SignAction(ctx, r.hub, r.cfg.BridgeKey, r.view.Domain, n, a.Kind, a.Target, a.Value)
}

// SignAction signs an action and stores the signature, which is also the vote.
func SignAction(ctx context.Context, h *Hub, key *ecdsa.PrivateKey, domain common.Hash, n uint64, kind uint8, target common.Address, value *big.Int) error {
	sig, err := SignDigest(key, Digest(domain, HashAction(bigU(n), kind, target, value)))
	if err != nil {
		return err
	}
	return h.Send(ctx, &hubABI, h.Addr, "signAction", bigU(n), kind, target, value, sig)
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
		returns: map[uint64]Return{}, deliver: map[uint64]Delivery{}}
	r.tracks = append(r.tracks, t)
	return t
}

func (r *Runner) readBNB(ctx context.Context) error {
	r.trackFor(r.view.Minter)
	var errs []error
	for i := 0; i < len(r.tracks); i++ { // grows while following previous contracts
		t := r.tracks[i]
		current := t.minter == r.view.Minter
		if !current && time.Since(t.lastAt) < 30*time.Second {
			continue
		}
		var want []uint64
		for n, a := range r.openActions {
			if remoteKind(a.Kind) && a.PassedAt != 0 {
				want = append(want, n)
			}
		}
		sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
		a, names, err := r.remote.snapshot(ctx, t.minter, t.cur, want)
		if errors.Is(err, errDisagree) {
			r.log.Error("bridge: BNB RPC providers contradict each other, waiting", "providers", strings.Join(names, ", "))
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t.last, t.lastAt = a, time.Now()
		if prev := a.States[0].Previous; prev != (common.Address{}) && prev == a.States[1].Previous {
			r.trackFor(prev)
		}
		if current && r.store.alarm() == "" {
			if err := r.checkHealth(ctx, a); err != nil {
				errs = append(errs, err)
			}
			if r.store.alarm() != "" {
				return errors.Join(errs...)
			}
		}
		for k, x := range a.Returns {
			t.returns[t.cur.Return+uint64(k)] = x //nolint:gosec // small
		}
		t.cur.Return += uint64(len(a.Returns))
		for k, x := range a.Deliveries {
			t.deliver[t.cur.Delivery+uint64(k)] = x //nolint:gosec // small
		}
		t.cur.Delivery += uint64(len(a.Deliveries))
	}
	return errors.Join(errs...)
}

// checkHealth compares both chains. More wrapped tokens than are locked on the
// token's home chain, or a delivery nobody asked for, means someone else signs with our keys or a
// contract is broken: stop signing at once and vote to pause.
func (r *Runner) checkHealth(ctx context.Context, a *agreed) error {
	for _, d := range a.Recent {
		id := d.Id.Uint64()
		var w Withdrawal
		last, err := custodyRead[*big.Int](ctx, r.hub, "lastId") // newer than the BNB read
		if err != nil {
			return err
		}
		if d.Id.IsUint64() && d.Id.Cmp(last) <= 0 {
			if w, err = r.hub.Withdrawal(ctx, id); err != nil {
				return err
			}
		}
		if w.Amount == nil || w.Asset != d.Asset || w.To != d.To || w.Amount.Cmp(d.Amount) != 0 {
			return r.alarm(fmt.Sprintf("BNB delivered %s to %s as transfer %s, which SteemVM never requested",
				r.hub.Amount(ctx, d.Asset, d.Amount), d.To, d.Id))
		}
	}
	var trouble string
	for id, t := range r.tokens {
		here, err := r.hub.held(ctx, id, t) // newer than the BNB read, so a payout can't look like a shortfall
		if err != nil {
			return err
		}
		over, wrong := 0, 0
		var there *big.Int
		for _, s := range a.States {
			x := s.asset(id)
			if x == nil { // that provider is behind
				continue
			}
			there = x.Amount
			if x.Token != t.RemoteToken {
				wrong++
			}
			minted, locked := x.Amount, here
			if t.Info.ChainId == r.hub.RemoteChainID {
				minted, locked = here, x.Amount
			}
			if minted.Cmp(locked) > 0 {
				over++
			}
		}
		if over >= 2 {
			trouble = fmt.Sprintf("more %s was minted than is locked: %s on SteemVM, %s on BNB", t.Info.Symbol,
				UnitsOf(here, t.Info.Decimals), UnitsOf(there, t.Info.Decimals))
		}
		if wrong >= 2 {
			trouble = fmt.Sprintf("BNB uses another contract for %s than SteemVM's list", t.Info.Symbol)
		}
	}
	// A payout can land between the two reads, so this has to hold three times.
	if trouble == "" {
		r.suspect = 0
		return nil
	}
	if r.suspect++; r.suspect < 3 {
		return nil
	}
	return r.alarm(trouble)
}

// held is what SteemVM holds of a token: what's locked, or the supply of a
// wrapped one.
func (h *Hub) held(ctx context.Context, asset uint32, t TokenRow) (*big.Int, error) {
	if t.Info.ChainId == h.RemoteChainID {
		return read1[*big.Int](ctx, h.c, &tokenABI, t.SvmToken, nil, "totalSupply")
	}
	return custodyRead[*big.Int](ctx, h, "locked", asset)
}

func (r *Runner) alarm(why string) error {
	r.log.Error("BRIDGE ALARM: signing stopped, voting to pause", "reason", why)
	return r.store.update(func(s *savedState) { s.Alarm = why })
}

// votePause joins the open pause vote, or starts one.
func (r *Runner) votePause(ctx context.Context) error {
	if r.view.Paused || !r.view.member(r.hub.Self) {
		return nil
	}
	n, zero := r.view.Actions+1, new(big.Int)
	for _, k := range sortedKeys(r.openActions) {
		if a := r.openActions[k]; a.Kind == KindPause && a.PassedAt == 0 {
			n = k
		}
	}
	key := fmt.Sprintf("action %s %d", r.view.Minter, n)
	if !r.todo(key) {
		return nil
	}
	err := SignAction(ctx, r.hub, r.cfg.BridgeKey, r.view.Domain, n, KindPause, common.Address{}, zero)
	if err != nil && !isRevert(err, "AlreadyDone") {
		r.fail(key, 3*time.Second) // somebody may have taken the number: look again
		return err
	}
	r.mark(key)
	r.log.Info("bridge: voted to pause", "action", n)
	return nil
}

func (r *Runner) confirmSet(ctx context.Context) error {
	t := r.trackFor(r.view.Minter)
	if t.last == nil || t.last.Set == nil {
		return nil
	}
	s := t.last.Set
	if s.SetNonce != r.view.Active.Nonce+1 {
		return nil
	}
	key := "confirm set " + s.SetHash.Hex()
	if !r.todo(key) {
		return nil
	}
	err := r.hub.Send(ctx, &hubABI, r.hub.Addr, "confirmSetUpdate", [32]byte(s.SetHash), s.SetCarrier)
	if isRevert(err, "Unknown") { // the others completed it a moment ago
		return nil
	}
	return r.report(key, err,
		"bridge: confirmed the new validator set on BNB", "nonce", s.SetNonce)
}

func (r *Runner) confirmReturns(ctx context.Context) error {
	var errs []error
	for _, t := range r.tracks {
		var facts []ReturnFact
		var keys []string
		for _, n := range sortedKeys(t.returns) {
			x := t.returns[n]
			key := fmt.Sprintf("return %s %d", t.minter, n)
			if _, ok := r.tokens[x.Asset]; !ok { // BNB listed it a moment ago; SteemVM follows once that's confirmed
				continue
			}
			if !r.todo(key) {
				continue
			}
			st, err := r.hub.ReturnState(ctx, t.minter, n)
			if err != nil {
				return err
			}
			if st.FinalizedAt != 0 {
				r.mark(key)
				continue
			}
			facts = append(facts, ReturnFact{t.minter, bigU(n), x.Asset, x.Sender, x.To, x.Amount})
			keys = append(keys, key)
			if len(facts) == batchSize {
				break
			}
		}
		errs = append(errs, confirmBatch(ctx, r, 250_000, "confirmReturns", "bridge: confirmed returns from BNB", facts, keys))
	}
	return errors.Join(errs...)
}

func (r *Runner) confirmDeliveries(ctx context.Context) error {
	var errs []error
	for _, t := range r.tracks {
		var facts []CarriedFact
		var keys []string
		for _, i := range sortedKeys(t.deliver) {
			d := t.deliver[i]
			id := d.Id.Uint64()
			w, err := r.hub.Withdrawal(ctx, id)
			if err != nil {
				return err
			}
			if w.Delivered {
				delete(t.deliver, i)
				continue
			}
			if w.Asset != d.Asset || w.To != d.To || w.Amount.Cmp(d.Amount) != 0 {
				return r.alarm(fmt.Sprintf("the delivery of transfer %d on BNB differs from the request", id))
			}
			key := fmt.Sprintf("delivery %d", id)
			if !r.todo(key) {
				continue
			}
			facts, keys = append(facts, CarriedFact{d.Id, d.Relayer}), append(keys, key)
			if len(facts) == batchSize {
				break
			}
		}
		errs = append(errs, confirmBatch(ctx, r, 250_000, "confirmDeliveries", "bridge: confirmed deliveries on BNB", facts, keys))
	}
	return errors.Join(errs...)
}

func (r *Runner) confirmActions(ctx context.Context) error {
	spare := uint64(250_000)
	var facts []CarriedFact
	var keys []string
	for _, t := range r.tracks {
		if t.last == nil {
			continue
		}
		for _, x := range t.last.Actions {
			a, ok := r.openActions[x.Nonce]
			if !ok || a.Carried || x.Hash != HashAction(bigU(x.Nonce), a.Kind, a.Target, a.Value) {
				continue
			}
			if a.Kind == KindMigrate { // counts only once the tokens have moved
				if t.last.States[0].MigratedTo != a.Target || t.last.States[1].MigratedTo != a.Target {
					continue
				}
			}
			if a.Kind == KindAddToken {
				if err := r.checkAdded(ctx, targetAsset(a.Target), t.last.States); err != nil {
					r.logEvery("added", time.Minute, "bridge: not confirming a new token", err)
					continue
				}
				spare += listingGas
			}
			key := fmt.Sprintf("carried %d", x.Nonce)
			if r.todo(key) {
				facts, keys = append(facts, CarriedFact{bigU(x.Nonce), x.Relayer}), append(keys, key)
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
		return fmt.Errorf("%s (token %d) should be at %s on BNB, but %d of %d providers show that", info.Symbol, asset, want, same, len(states))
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

// payReturns sends finalized returns to their recipients. The oracle that
// completed the 7500 goes first; the others follow one by one.
func (r *Runner) payReturns(ctx context.Context) error {
	if r.view.Paused {
		return nil
	}
	var errs []error
	for _, t := range r.tracks {
		for _, n := range sortedKeys(t.returns) {
			st, err := r.hub.ReturnState(ctx, t.minter, n)
			if err != nil {
				return err
			}
			if st.Paid {
				delete(t.returns, n)
				continue
			}
			if st.FinalizedAt == 0 {
				continue
			}
			key := fmt.Sprintf("pay %s %d", t.minter, n)
			order := rankFirst(r.view.Active.Signers, key, st.FinalizedBy)
			if !r.ready(key) || time.Since(unix(st.FinalizedAt)) < r.cfg.Turn*time.Duration(indexOf(order, r.hub.Self)) {
				continue
			}
			err = r.hub.Send(ctx, &hubABI, r.hub.Addr, "payOut", t.minter, bigU(n))
			switch {
			case err == nil:
				r.log.Info("bridge: paid a return", "number", n, "to", st.To, "amount", r.hub.Amount(ctx, st.Asset, st.Amount))
				delete(t.returns, n)
			case isRevert(err, "AlreadyDone"):
				delete(t.returns, n)
			case isRevert(err, "DailyLimitExceeded"):
				r.fail(key, time.Minute)
				r.logEvery(key, time.Hour, "bridge: a payout waits for the daily limit", err)
			default: // e.g. a recipient that refuses STEEM: keep trying, ever more rarely
				r.fail(key, 30*time.Second)
				errs = append(errs, fmt.Errorf("return %d to %s: %w", n, st.To, err))
			}
		}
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
	return r.store.update(func(s *savedState) { s.Withdrawal, s.Action, s.Minters = w, a, m })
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
func (r *Runner) fail(key string, first time.Duration) {
	b := r.retry[key]
	b.wait = min(max(first, 2*b.wait), time.Hour)
	b.until = time.Now().Add(b.wait)
	r.retry[key] = b
}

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

// ParseUnitsOf does so for any number of decimals.
func ParseUnitsOf(s string, decimals uint8) (*big.Int, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" || len(frac) > int(decimals) {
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
	for {
		r, err := New(ctx, cfg, log)
		if err == nil {
			err = r.Run(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		log.Error("bridge not running, trying again", "err", err)
		if !sleep(ctx, 15*time.Second) {
			return
		}
	}
}

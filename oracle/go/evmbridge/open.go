package evmbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	shared "steemvm/oracle/evmbridge"
)

// Opening a new bridge. Its contracts are deployed first, with a validator set made from
// live stake, and start paused. Then a release of this oracle comes out that knows their
// addresses. Every validator that updates checks the contracts and votes to open, and
// with 90% of the weight, or 75% two days after the deployment, the bridge opens.

// PublishedBridges are the bridges this release knows, by SteemVM's EVM chain ID.
func PublishedBridges() (map[uint64]Deployment, error) { return readPublished(shared.Published) }

func readPublished(b []byte) (map[uint64]Deployment, error) {
	var byName map[string]Deployment
	if err := json.Unmarshal(b, &byName); err != nil {
		return nil, fmt.Errorf("the published bridges: %w", err)
	}
	m := map[uint64]Deployment{}
	for name, d := range byName {
		id, err := strconv.ParseUint(name, 10, 64)
		if err != nil || d.Hub == (common.Address{}) {
			return nil, fmt.Errorf("the published bridges: %q isn't an EVM chain ID with a hub", name)
		}
		m[id] = d
	}
	return m, nil
}

var errNoBridge = errors.New("this release knows no bridge on this chain, and ORACLE_BRIDGE_HUB isn't set")

// resolved fills in the hub: the one this release knows for the chain of the validator's
// node, if the operator named none.
func (c Config) resolved(ctx context.Context) (Config, error) {
	if c.Hub != (common.Address{}) {
		return c, nil
	}
	client, err := ethclient.DialContext(ctx, c.NodeEVM)
	if err != nil {
		return c, fmt.Errorf("SteemVM EVM RPC %s: %w", c.NodeEVM, err)
	}
	defer client.Close()
	ctx, stop := context.WithTimeout(ctx, nodeTimeout)
	defer stop()
	id, err := client.ChainID(ctx)
	if err != nil {
		return c, fmt.Errorf("SteemVM EVM RPC %s: %w", c.NodeEVM, err)
	}
	d, ok := c.Published[id.Uint64()]
	if !ok {
		return c, fmt.Errorf("%w (chain %s)", errNoBridge, id)
	}
	c.Hub = d.Hub
	return c, nil
}

// published is what this release knows about the hub in use.
func (c Config) published(h *Hub) (Deployment, bool) {
	d, ok := c.Published[h.chainID.Uint64()]
	return d, ok && d.Hub == h.Addr
}

// neverOpened reports whether the bridge is new. After any pause the validators have to
// decide themselves when it goes on.
func (v *View) neverOpened() bool { return v.Paused && v.PauseNonce == 0 }

const (
	openEvery  = 15 * time.Second
	checkLimit = 3 * time.Minute
)

// openBridge checks a new bridge once and votes for it to start.
func (r *Runner) openBridge(ctx context.Context) error {
	v := r.view
	if !v.neverOpened() {
		if r.wasClosed && !v.Paused {
			r.wasClosed = false
			r.log.Info("THE BRIDGE IS OPEN: enough validators have checked it and voted")
		}
		return nil
	}
	r.wasClosed = true
	if !r.ready("open") {
		return nil
	}
	r.retry["open"] = backoff{until: time.Now().Add(openEvery), wait: r.retry["open"].wait}
	d, known := r.cfg.published(r.hub)
	if !known || !r.cfg.AutoOpen {
		r.logEvery("open", time.Hour, "bridge: not open yet, and this oracle doesn't vote for that by itself",
			errors.New("check the contracts with `bridge verify-deployment`, then vote with `bridge unpause`"))
		return nil
	}
	me := r.voter(v)
	if me == nil || r.self(v) == (common.Address{}) {
		r.logEvery("open", 10*time.Minute, "bridge: not voting to open it yet", errors.New("this validator isn't in the validator set, or its bridge key isn't registered"))
		return nil
	}
	if err := r.checkNew(ctx, d); err != nil {
		r.checked = false
		r.fail("open", time.Minute)
		r.logEvery("open", 10*time.Minute, "BRIDGE: NOT VOTING TO OPEN IT, because a check failed. Trying again later", err)
		return nil
	}
	n, a, err := openVote(ctx, r.hub, v.Actions, KindUnpause, common.Address{}, new(big.Int))
	if err != nil {
		return err
	}
	var who []common.Address
	if n != 0 {
		if who, _, _, err = r.hub.Signatures(ctx, Digest(v.Domain, a.hash(n))); err != nil {
			return err
		}
	}
	if !slices.Contains(who, me.addr) {
		if n, _, err = Vote(ctx, me.hub, me.key, v, KindUnpause, common.Address{}, new(big.Int)); err != nil && !isRevert(err, "AlreadyDone") {
			return err
		}
		r.log.Info("bridge: every contract is what it should be. Voted to open the bridge", "action", n)
		r.logMu.Lock()
		delete(r.logged, "open")
		r.logMu.Unlock()
		return nil
	}
	r.logMu.Lock()
	quiet := time.Since(r.logged["opening"]) < 10*time.Minute
	if !quiet {
		r.logged["opening"] = time.Now()
	}
	r.logMu.Unlock()
	if !quiet {
		early, err := r.hub.opensEarly(ctx, v)
		if err != nil {
			return err
		}
		r.log.Info("bridge: waiting for the other validators to vote", "voted", percentOf(v.Active.sum(who)), "opens_at", "90%, or 75% from "+early.UTC().Format(time.DateTime+" MST"))
	}
	return nil
}

func percentOf(weight int) string { return fmt.Sprintf("%.2f%%", float64(weight)/TotalWeight*100) }

// sum is the weight of several signers.
func (s SetData) sum(who []common.Address) int {
	total := 0
	for _, a := range who {
		total += int(s.weightOf(a))
	}
	return total
}

// opensEarly is from when on 75% are enough.
func (h *Hub) opensEarly(ctx context.Context, v *View) (time.Time, error) {
	wait, err := hubRead[*big.Int](ctx, h, "unpauseDelay")
	if err != nil {
		return time.Time{}, err
	}
	return unix(v.PausedAt + wait.Uint64()), nil
}

// checkNew is everything a vote to open vouches for: how each contract was created, and
// that the two chains agree about the validators and the tokens.
func (r *Runner) checkNew(ctx context.Context, d Deployment) error {
	v := r.view
	t := r.trackFor(v.Minter)
	if t.last == nil || t.last.Set == nil {
		return errors.New("two BNB providers haven't shown the contract there yet")
	}
	s := t.last.Set
	if s.Paused || s.LastPause != 0 {
		return errors.New("the BNB side is paused")
	}
	if known, err := r.knownSet(ctx)(s.SetHash); err != nil {
		return err
	} else if !known {
		return fmt.Errorf("BNB holds a validator set SteemVM never made: %s", s.SetHash)
	}
	for _, id := range tokenIDs(r.tokens) {
		if err := r.checkAdded(ctx, id, t.last.States); err != nil {
			return err
		}
	}
	if r.checked {
		return nil // how they were created can't change any more
	}
	ctx, stop := context.WithTimeout(ctx, checkLimit)
	defer stop()
	list, err := r.hub.verify(ctx, d, nil, r.remote)
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		if x.err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", x.name, x.addr, x.err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	r.checked = true
	r.log.Info("bridge: checked how every contract was created", "contracts", len(list), "hub", r.hub.Addr, "minter", v.Minter)
	return nil
}

// openingStatus is what `bridge status` says about a bridge that isn't open yet.
func openingStatus(ctx context.Context, h *Hub, v *View, out io.Writer) error {
	early, err := h.opensEarly(ctx, v)
	if err != nil {
		return err
	}
	n, a, err := openVote(ctx, h, v.Actions, KindUnpause, common.Address{}, new(big.Int))
	if err != nil {
		return err
	}
	voted := 0
	if n != 0 {
		who, _, _, err := h.Signatures(ctx, Digest(v.Domain, a.hash(n)))
		if err != nil {
			return err
		}
		voted = v.Active.sum(who)
	}
	fmt.Fprintf(out, "  it hasn't been opened for transfers yet. Voted for it: %s. It opens at 90%%, or 75%% from %s\n",
		percentOf(voted), early.UTC().Format(time.DateTime+" MST"))
	return nil
}

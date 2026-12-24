package evmbridge

import (
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// The decisions in this file only look at their arguments, so tests can cover
// every case.

// How long votes live. The first three mirror SvmBridgeVotes, the next two
// BridgeMinter, which refuses older ones.
const (
	voteLifetime      = 7 * 24 * time.Hour // to reach the threshold
	pauseVoteLifetime = 24 * time.Hour
	useLifetime       = 21 * 24 * time.Hour // to take effect, counted from the proposal
	remoteLifetime    = 14 * 24 * time.Hour
	remotePauseLife   = 2 * 24 * time.Hour
	// A raise carried on its last day still has to wait on BNB.
	followLifetime = useLifetime + 2*24*time.Hour
)

const (
	// readings is how often in a row something has to look wrong before it's an
	// alarm: a transaction can land between two reads.
	readings = 3
	// A node this far behind can't be used at all, and one a little behind can't
	// accuse BNB of anything.
	nodeTooOld    = 2 * time.Minute
	nodeNotSecure = 30 * time.Second
)

// finished reports whether an action needs no more attention.
func finished(a Action) bool {
	age := time.Since(unix(a.CreatedAt))
	if a.PassedAt == 0 {
		if a.Kind == KindPause {
			return age > pauseVoteLifetime
		}
		return age > voteLifetime
	}
	if age > followLifetime { // e.g. replaced by a newer one and never carried
		return true
	}
	switch a.Kind {
	case KindPause:
		return a.Carried || age > remotePauseLife
	case KindAddMessenger, KindRemoveMessenger, KindUpgradeRemote, KindAddToken:
		return a.Carried
	case KindUnpause, KindSetMinAmount, KindSetTokenOpen:
		return a.Carried && a.Applied
	case KindSetCap, KindSetDailyLimit: // a raise still has to be finished on BNB after its wait
		return a.Carried && a.Applied && time.Since(unix(a.PassedAt)) > 8*24*time.Hour
	}
	return a.Applied
}

// tooOldForRemote reports whether BNB refuses an action for its age.
func tooOldForRemote(a Action, now time.Time) bool {
	life := remoteLifetime
	if a.Kind == KindPause {
		life = remotePauseLife
	}
	return now.After(unix(a.CreatedAt).Add(life))
}

// interesting actions are read again on every pass, the others only now and
// then: any validator can open votes.
func interesting(a Action) bool {
	switch a.Kind {
	case KindPause, KindUnpause, KindAddMessenger, KindRemoveMessenger:
		return true
	}
	return a.PassedAt != 0
}

// bnbView is what two providers both said about the BNB contract's state.
type bnbView struct {
	SetHash   common.Hash
	Next      nextSet
	Paused    bool
	LastPause uint64
	Upgrade   nextUpgrade
}

// view returns that state, or nil while the providers differ.
func (a *agreed) view() *bnbView {
	var v []bnbView
	for _, s := range a.States {
		v = append(v, bnbView{s.SetHash, s.Next, s.Paused, s.LastPause, s.Upgrade})
	}
	if x, found, _ := pick(v); found {
		return &x
	}
	return nil
}

// strangeSet reports a validator set on BNB, in effect or waiting, that SteemVM
// never made: whoever has 75% of the keys is replacing the validators.
func strangeSet(b *bnbView, known func(common.Hash) (bool, error)) (active, queued bool, err error) {
	ok, err := known(b.SetHash)
	if err != nil {
		return false, false, err
	}
	active = !ok
	if b.Next.ReadyAt != 0 {
		if ok, err = known(b.Next.Hash); err != nil {
			return false, false, err
		}
		queued = !ok
	}
	return active, queued, nil
}

// strangeUpgrade reports new code waiting on BNB that SteemVM's validators didn't
// vote for: whoever has 75% of the keys is taking the contract over.
func strangeUpgrade(b *bnbView, vote func(n uint64) (Action, error)) (bool, error) {
	u := b.Upgrade
	if u.ReadyAt == 0 {
		return false, nil
	}
	a, err := vote(numberOf(u.Nonce))
	if isRevert(err, "Unknown") {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	want := Action{Kind: KindUpgradeRemote, Target: u.Target, CreatedAt: u.Nonce >> 32, Value: new(big.Int).SetBytes(u.Code[:])}
	n := numberOf(u.Nonce)
	return a.PassedAt == 0 || a.hash(n) != want.hash(n), nil
}

// strangeUnpause reports that BNB was unpaused although SteemVM's validators
// haven't lifted the pause BNB had received.
func strangeUnpause(v *View, b *bnbView) bool {
	return v.Paused && !b.Paused && b.LastPause != 0 && b.LastPause >= v.PauseNonce && v.Lifted < v.PauseNonce
}

// pauseWanted reports whether an alarmed oracle should vote to pause (again):
// one side still runs, or a set or code nobody here made waits on BNB, and no passed
// pause is on its way that would stop it. b is nil if BNB can't be read.
func pauseWanted(v *View, b *bnbView, strangeQueued bool, actions map[uint64]Action, now time.Time) bool {
	if !v.Paused {
		return true
	}
	if b == nil || (b.Paused && !strangeQueued) {
		return false
	}
	for n, a := range actions {
		if a.Kind == KindPause && a.PassedAt != 0 && !a.Carried && !tooOldForRemote(a, now) && a.nonce(n) > max(b.LastPause, v.Lifted) {
			return false
		}
	}
	return true
}

// suspicions counts how often in a row each problem was seen.
type suspicions map[string]int

// look records the problems of one reading and returns one that has been there
// often enough to be real.
func (s suspicions) look(problems map[string]string) string {
	for k := range s {
		if _, ok := problems[k]; !ok {
			delete(s, k)
		}
	}
	why := ""
	for k, p := range problems {
		if s[k]++; s[k] >= readings && (why == "" || p < why) {
			why = p
		}
	}
	return why
}

// checkWeights compares a set with my own calculation. The hub computes it in
// the middle of a block and I read the state at a block's end, so a delegation
// in between may move a weight: the usual tolerance always applies.
func checkWeights(s SetData, stakes []Stake) error {
	signers, weights, err := Weights(stakes)
	if err != nil {
		return err
	}
	if len(signers) != len(s.Signers) {
		return fmt.Errorf("it has %d members, I count %d", len(s.Signers), len(signers))
	}
	for i := range signers {
		diff := int(weights[i]) - int(s.Weights[i])
		if signers[i] != s.Signers[i] || diff > WeightTolerance || diff < -WeightTolerance {
			return fmt.Errorf("member %d is %s with %d, I compute %s with %d", i, s.Signers[i], s.Weights[i], signers[i], weights[i])
		}
	}
	return nil
}

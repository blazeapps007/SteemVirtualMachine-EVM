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
	case KindUnpause:
		return a.Applied && (a.Carried || a.Value.Sign() == 0) // 0 opened a new bridge, which BNB doesn't need to know
	case KindSetMinAmount, KindSetTokenOpen:
		return a.Carried && a.Applied
	case KindSetCap, KindSetDailyLimit: // a raise still has to be finished on BNB after its wait
		return a.Carried && a.Applied && time.Since(unix(a.PassedAt)) > 8*24*time.Hour
	}
	return a.Applied
}

// replaceable reports whether a vote that only BNB can put into effect passed so long
// ago without getting there that the same change may be proposed again
// (SvmBridgeVotes.REPLACE_AFTER): BNB refuses it for good if its own pause came later.
func replaceable(a Action, now time.Time) bool {
	switch a.Kind {
	case KindAddMessenger, KindRemoveMessenger, KindUpgradeRemote, KindAddToken:
		return a.PassedAt != 0 && !a.Carried && now.After(unix(a.PassedAt).Add(24*time.Hour+time.Minute))
	}
	return false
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

// endedByPause reports whether a pause ends a vote proposed before it: whoever stole
// 75% of the keys may have passed it.
func endedByPause(a Action, pausedAt uint64) bool {
	switch a.Kind {
	case KindAddRPC, KindSetBridgeFee, KindMessengerBalance, KindUpgradeLocal, KindUpgradeRemote:
		return a.CreatedAt <= pausedAt
	}
	return false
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

// Levels of a validator set that waits on BNB (BridgeMinter.NextSet.level).
const (
	setSlow   uint8 = 1 // two thirds signed it: 28 days, and a pause stops it
	setNormal uint8 = 2 // 75%: a pause stops it
	setStrong uint8 = 3 // 90%: it survives a pause
)

func setLevel(weight int) uint8 {
	switch {
	case weight >= StrongSet:
		return setStrong
	case weight >= Threshold:
		return setNormal
	case weight >= SlowSet:
		return setSlow
	}
	return 0
}

// carrySetFrom is from when on a messenger carries the next set. One that not everybody
// signed yet gets a little longer: with more weight it waits less on BNB, or no pause can
// stop it there. interval is the least time between two sets: on a test chain it can be
// shorter than these waits, and then a newer set would always come before the carrying.
func carrySetFrom(level uint8, createdAt, reachedAt uint64, interval time.Duration) time.Time {
	switch level {
	case setStrong:
		return unix(max(createdAt, reachedAt))
	case setNormal:
		return unix(max(createdAt, reachedAt)).Add(min(10*time.Minute, interval/4))
	}
	return unix(createdAt).Add(min(retrySetAfter, interval/2))
}

// tooOldSet reports whether BNB refuses a set for its age, or soon will.
func tooOldSet(nonce uint64, now time.Time) bool {
	return now.After(timeOf(nonce).Add(remoteLifetime - time.Minute))
}

// replacesSet reports whether the hub's next set should go to BNB, where q waits now.
// One with more weight takes its place there, and with 90% also a newer one. keep means
// that q is fine as it is: the hub made it, and nothing speaks against it.
func replacesSet(q nextSet, hash common.Hash, nonce uint64, level uint8, keep, paused bool) bool {
	switch {
	case q.ReadyAt == 0:
		return true
	case common.Hash(q.Hash) == hash:
		// A shorter wait is worth the gas. Surviving a pause only matters during one.
		return level > q.Level && (q.Level == setSlow || paused)
	case q.Level == setSlow:
		return level > setSlow
	case keep:
		return false
	}
	return level > q.Level || (level == setStrong && nonce > q.Nonce)
}

// keepsSet reports whether a set the hub made may go on waiting on BNB. While the bridge
// is paused, its keys may have been stolen and replaced since.
func keepsSet(waiting, next SetData, paused bool) bool {
	return waiting.Nonce != 0 && (!paused || sameSet(waiting, next))
}

// sameSet compares two sets like the hub does before it makes a new one.
func sameSet(a, b SetData) bool {
	if len(a.Signers) != len(b.Signers) {
		return false
	}
	for i, x := range a.Signers {
		diff := int(a.Weights[i]) - int(b.weightOf(x))
		if b.weightOf(x) == 0 || diff > WeightTolerance || diff < -WeightTolerance {
			return false
		}
	}
	return true
}

// setOnItsWay reports that BNB still has to finish the last set, so that the next one can
// wait. One that only two thirds signed, or that SteemVM never made, doesn't hold it up,
// and neither does one that waits while the bridge is paused.
func setOnItsWay(v *View, b *bnbView, known func(common.Hash) (bool, error)) (bool, error) {
	if b.SetHash != v.ActiveHash {
		return true, nil
	}
	if b.Next.ReadyAt == 0 || b.Next.Level == setSlow || v.Paused {
		return false, nil
	}
	return known(b.Next.Hash)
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

// pauseVote picks the pause vote this validator should sign: the newest open one that is
// still on its way. signed reports that it has signed one that's still collecting.
func pauseVote(v *View, actions map[uint64]Action, now time.Time, done func(uint64) bool) (n uint64, a Action, signed bool) {
	for m, b := range actions {
		if b.Kind != KindPause || b.Carried || tooOldForRemote(b, now) || b.nonce(m) <= v.Lifted || (b.PassedAt == 0 && finished(b)) {
			continue
		}
		if done(m) {
			signed = signed || b.PassedAt == 0
		} else if m > n {
			n, a = m, b
		}
	}
	return n, a, signed
}

// suspicions counts how often in a row each problem was seen, and since when.
type suspicions map[string]suspicion

type suspicion struct {
	times int
	since time.Time
}

// look records the problems of one reading and returns one that has been there
// often enough to be real. block is when the own node's newest block was made: as long
// as that's older than the first sight of a problem, the node may just be stuck.
func (s suspicions) look(problems map[string]problem, block time.Time) string {
	for k := range s {
		if _, ok := problems[k]; !ok {
			delete(s, k)
		}
	}
	why := ""
	for k, p := range problems {
		x := s[k]
		if x.times++; x.times == 1 {
			x.since = time.Now()
		}
		s[k] = x
		if x.times >= readings && block.After(x.since) && (why == "" || p.Why < why) {
			why = p.Why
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

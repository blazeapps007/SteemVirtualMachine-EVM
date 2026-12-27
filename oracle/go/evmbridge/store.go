package evmbridge

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	stateFile  = "evm_bridge_state.json"
	keyFile    = "evm_bridge_key"
	oldKeyFile = "evm_bridge_key_old"
)

type savedState struct {
	Hub        string             `json:"hub"`
	Withdrawal uint64             `json:"withdrawal"`
	Action     uint64             `json:"action"`
	Minters    map[string]cursors `json:"minters"`
	// Returns that aren't paid yet. Some never can be, so they mustn't hold Minters back.
	Unpaid map[string][]uint64 `json:"unpaid,omitempty"`

	Alarm    string             `json:"alarm,omitempty"`
	Problems map[string]problem `json:"problems,omitempty"` // everything wrong during an alarm
	Accepted map[string]problem `json:"accepted,omitempty"` // what the operator has looked at

	Funded string `json:"funded,omitempty"` // the bridge key that got its first STEEM from the operator address

	SpendDay   string `json:"spend_day,omitempty"`
	Spent      string `json:"spent,omitempty"`       // on transfers
	SpentOther string `json:"spent_other,omitempty"` // on validator sets and votes
}

// problem is something that looks wrong on the other chain.
type problem struct {
	Why    string   `json:"why"`
	Amount *big.Int `json:"amount,omitempty"` // how much is missing, if that's what it's about
}

// covers reports whether the operator already accepted a problem, and it hasn't grown.
func (s *savedState) covers(key string, p problem) bool {
	a, ok := s.Accepted[key]
	return ok && (p.Amount == nil || (a.Amount != nil && p.Amount.Cmp(a.Amount) <= 0))
}

type store struct {
	mu      sync.Mutex
	path    string
	s       savedState
	written bool // the alarm is in the file
}

func openStore(dir string, hub common.Address) (*store, error) {
	st := &store{path: filepath.Join(dir, stateFile)}
	b, err := os.ReadFile(st.path)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, fmt.Errorf("corrupt bridge state file %s: %w", st.path, err)
		}
	}
	if st.s.Hub != hub.Hex() { // another hub: its counters mean nothing here
		st.s = savedState{Hub: hub.Hex()}
	}
	st.written = st.s.Alarm != ""
	return st, nil
}

// update changes the state and writes it atomically.
func (st *store) update(f func(*savedState)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.adopt()
	f(&st.s)
	b, err := json.MarshalIndent(st.s, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(st.path, b, true); err != nil {
		return err
	}
	st.written = st.s.Alarm != ""
	return nil
}

// adopt takes over a cleared alarm: `bridge clear-alarm` runs beside the oracle.
func (st *store) adopt() {
	if !st.written {
		return
	}
	var s savedState
	b, err := os.ReadFile(st.path)
	if err != nil || json.Unmarshal(b, &s) != nil || s.Hub != st.s.Hub || s.Alarm != "" {
		return
	}
	st.s.Alarm, st.s.Problems, st.s.Accepted, st.written = "", nil, s.Accepted, false
}

// writeFile puts a file in place in one step, so a crash or a full disk leaves the old
// one or none, never half of it.
func writeFile(path string, b []byte, replace bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // only the owner may read it
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // gone already, if all went well
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if !replace {
		if err := os.Link(f.Name(), path); err == nil || errors.Is(err, os.ErrExist) {
			return err
		} else if _, serr := os.Stat(path); serr == nil {
			return os.ErrExist
		} // this file system has no links
	}
	return os.Rename(f.Name(), path)
}

// ClearAlarm lets an oracle sign again after its operator looked into it. What was
// wrong is remembered: a stolen transfer stays in BNB's records, and must not set off
// the same alarm again. It returns those problems.
func ClearAlarm(dir string, hub common.Address) ([]string, error) {
	st, err := openStore(dir, hub)
	if err != nil {
		return nil, err
	}
	if st.s.Alarm == "" {
		return nil, errors.New("there is no alarm")
	}
	var was []string
	for _, p := range st.s.Problems {
		was = append(was, p.Why)
	}
	if len(was) == 0 {
		was = []string{st.s.Alarm}
	}
	sort.Strings(was)
	st.written = false // nothing to take over: this is the one that clears it
	return was, st.update(func(s *savedState) {
		if s.Accepted == nil {
			s.Accepted = map[string]problem{}
		}
		for k, p := range s.Problems {
			s.Accepted[k] = p
		}
		s.Alarm, s.Problems = "", nil
	})
}

// PreviousBridgeKey is the key this validator used before, if there is one. It only
// signs what still needs the old validator set: the update that brings the new key in,
// and a pause.
func PreviousBridgeKey(configured, dir string) (*ecdsa.PrivateKey, error) {
	if strings.TrimSpace(configured) == "" {
		if _, err := os.Stat(filepath.Join(dir, oldKeyFile)); os.IsNotExist(err) {
			return nil, nil //nolint:nilnil // there is none
		}
	}
	return readKey("ORACLE_BRIDGE_KEY_OLD", configured, filepath.Join(dir, oldKeyFile))
}

// NewBridgeKey makes another bridge key and keeps the one so far as the previous one.
// keepOld leaves the previous key in place instead: it's the one still in use.
func NewBridgeKey(dir string, keepOld bool) (common.Address, error) {
	path := filepath.Join(dir, keyFile)
	now, err := os.ReadFile(path)
	if err != nil {
		return common.Address{}, fmt.Errorf("the bridge key isn't kept in %s: %w", path, err)
	}
	if !keepOld {
		if err := writeFile(filepath.Join(dir, oldKeyFile), now, true); err != nil {
			return common.Address{}, err
		}
	}
	k, err := crypto.GenerateKey()
	if err != nil {
		return common.Address{}, err
	}
	return crypto.PubkeyToAddress(k.PublicKey), writeFile(path, []byte(hex.EncodeToString(crypto.FromECDSA(k))), true)
}

func readKey(setting, configured, path string) (*ecdsa.PrivateKey, error) {
	if configured = strings.TrimPrefix(strings.TrimSpace(configured), "0x"); configured != "" {
		k, err := crypto.HexToECDSA(configured)
		if err != nil {
			return nil, fmt.Errorf("%s isn't a valid private key", setting) // never echo it
		}
		return k, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := crypto.HexToECDSA(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("%s doesn't hold a valid private key", path)
	}
	return k, nil
}

// BridgeKey returns the configured key, or one made on first use and kept in the
// oracle's state directory.
func BridgeKey(configured, dir string) (*ecdsa.PrivateKey, bool, error) {
	path := filepath.Join(dir, keyFile)
	k, err := readKey("ORACLE_BRIDGE_KEY", configured, path)
	if !errors.Is(err, os.ErrNotExist) {
		return k, false, err
	}
	if k, err = crypto.GenerateKey(); err != nil {
		return nil, false, err
	}
	err = writeFile(path, []byte(hex.EncodeToString(crypto.FromECDSA(k))), false)
	if errors.Is(err, os.ErrExist) { // another process was faster
		k, err = readKey("", "", path)
		return k, false, err
	}
	return k, true, err
}

// funded reports whether a bridge key got its first STEEM already.
func (st *store) funded(key common.Address) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s.Funded == key.Hex()
}

func (st *store) alarm() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s.Alarm
}

// alarmNow is alarm, after a look at whether the operator cleared it.
func (st *store) alarmNow() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.adopt()
	return st.s.Alarm
}

// recordProblems writes down what's wrong during an alarm, for `bridge clear-alarm`.
func (st *store) recordProblems(now map[string]problem) error {
	st.mu.Lock()
	had := st.s.Problems
	same := len(had) == len(now)
	for k, p := range now {
		x, ok := had[k]
		same = same && ok && x.Why == p.Why
	}
	st.mu.Unlock()
	if same {
		return nil
	}
	return st.update(func(s *savedState) {
		if s.Alarm != "" {
			s.Problems = now
		}
	})
}

// accepted reports whether the operator has already looked at a problem.
func (st *store) accepted(key string, p problem) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s.covers(key, p)
}

func today() string { return time.Now().UTC().Format(time.DateOnly) }

// purse is what gas is paid for. Transfers have a daily budget of their own, so any
// number of them leaves enough for validator sets and votes.
type purse uint8

const (
	forTransfers purse = iota
	forOthers
	noLimit // a pause
)

func (s *savedState) spent(p purse) *big.Int {
	x := s.Spent
	if p == forOthers {
		x = s.SpentOther
	}
	if v, ok := new(big.Int).SetString(x, 10); ok && s.SpendDay == today() {
		return v
	}
	return new(big.Int)
}

// allowed reports whether spending cost more stays within today's budget.
func (st *store) allowed(p purse, cost, budget *big.Int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return p == noLimit || budget == nil || new(big.Int).Add(cost, st.s.spent(p)).Cmp(budget) <= 0
}

func (st *store) spend(p purse, cost *big.Int) error {
	if p == noLimit {
		return nil
	}
	return st.update(func(s *savedState) {
		a, b := s.spent(forTransfers), s.spent(forOthers)
		if p == forTransfers {
			a.Add(a, cost)
		} else {
			b.Add(b, cost)
		}
		s.Spent, s.SpentOther, s.SpendDay = a.String(), b.String(), today()
	})
}

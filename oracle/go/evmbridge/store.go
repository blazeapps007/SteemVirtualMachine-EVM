package evmbridge

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	stateFile = "evm_bridge_state.json"
	keyFile   = "evm_bridge_key"
)

type savedState struct {
	Hub        string             `json:"hub"`
	Withdrawal uint64             `json:"withdrawal"`
	Action     uint64             `json:"action"`
	Minters    map[string]cursors `json:"minters"`
	Alarm      string             `json:"alarm,omitempty"`
	SpendDay   string             `json:"spend_day,omitempty"`
	Spent      string             `json:"spent,omitempty"`
}

type store struct {
	mu   sync.Mutex
	path string
	s    savedState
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
	return st, nil
}

// update changes the state and writes it atomically.
func (st *store) update(f func(*savedState)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	f(&st.s)
	b, err := json.MarshalIndent(st.s, "", "  ")
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

// ClearAlarm lets an oracle sign again after its operator looked into it.
func ClearAlarm(dir string, hub common.Address) (string, error) {
	st, err := openStore(dir, hub)
	if err != nil {
		return "", err
	}
	was := st.s.Alarm
	return was, st.update(func(s *savedState) { s.Alarm = "" })
}

// BridgeKey returns the configured key, or one made on first use and kept in the
// oracle's state directory.
func BridgeKey(configured, dir string) (*ecdsa.PrivateKey, bool, error) {
	if configured = strings.TrimPrefix(strings.TrimSpace(configured), "0x"); configured != "" {
		k, err := crypto.HexToECDSA(configured)
		if err != nil {
			return nil, false, fmt.Errorf("ORACLE_BRIDGE_KEY isn't a valid private key") // never echo it
		}
		return k, false, nil
	}
	path := filepath.Join(dir, keyFile)
	if b, err := os.ReadFile(path); err == nil {
		k, err := crypto.HexToECDSA(strings.TrimSpace(string(b)))
		if err != nil {
			return nil, false, fmt.Errorf("%s doesn't hold a valid private key", path)
		}
		return k, false, nil
	} else if !os.IsNotExist(err) {
		return nil, false, err
	}
	k, err := crypto.GenerateKey()
	if err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if _, err := f.WriteString(hex.EncodeToString(crypto.FromECDSA(k))); err != nil {
		return nil, false, err
	}
	return k, true, f.Sync()
}

func (st *store) alarm() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s.Alarm
}

func today() string { return time.Now().UTC().Format(time.DateOnly) }

func (st *store) spentToday() *big.Int {
	if v, ok := new(big.Int).SetString(st.s.Spent, 10); ok && st.s.SpendDay == today() {
		return v
	}
	return new(big.Int)
}

// allowed reports whether spending cost more stays within today's budget.
func (st *store) allowed(cost, budget *big.Int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return budget == nil || cost.Add(cost, st.spentToday()).Cmp(budget) <= 0
}

func (st *store) spend(cost *big.Int) error {
	return st.update(func(s *savedState) {
		s.Spent = new(big.Int).Add(st.spentToday(), cost).String()
		s.SpendDay = today()
	})
}

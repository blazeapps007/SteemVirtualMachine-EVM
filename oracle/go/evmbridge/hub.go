package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Hub talks to the contracts on SteemVM through the validator's OWN node.
type Hub struct {
	c       *ethclient.Client
	chainID *big.Int
	key     *ecdsa.PrivateKey // bridge key
	Self    common.Address

	Addr, Sets, Rpcs, Tokens, Custody common.Address
	RemoteChainID                     uint64

	sendMu sync.Mutex
	setMu  sync.Mutex
	sets   map[common.Hash]SetData
	infos  map[uint32]Token // a described token never changes
}

// OpenHub connects and reads the addresses that never change.
func OpenHub(ctx context.Context, nodeEVM string, hub common.Address, key *ecdsa.PrivateKey) (*Hub, error) {
	c, err := ethclient.DialContext(ctx, nodeEVM)
	if err != nil {
		return nil, fmt.Errorf("SteemVM EVM RPC %s: %w", nodeEVM, err)
	}
	h := &Hub{c: c, key: key, Self: crypto.PubkeyToAddress(key.PublicKey), Addr: hub, sets: map[common.Hash]SetData{}, infos: map[uint32]Token{}}
	if h.chainID, err = c.ChainID(ctx); err != nil {
		return nil, fmt.Errorf("SteemVM EVM RPC %s: %w", nodeEVM, err)
	}
	for _, f := range []struct {
		name string
		to   *common.Address
	}{{"sets", &h.Sets}, {"rpcs", &h.Rpcs}, {"tokens", &h.Tokens}, {"custody", &h.Custody}} {
		if *f.to, err = read1[common.Address](ctx, c, &hubABI, hub, nil, f.name); err != nil {
			return nil, fmt.Errorf("bridge hub %s: %w", hub, err)
		}
	}
	h.RemoteChainID, err = read1[uint64](ctx, c, &hubABI, hub, nil, "remoteChainId")
	return h, err
}

func hubRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &hubABI, h.Addr, nil, method, args...)
}

func setsRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &setsABI, h.Sets, nil, method, args...)
}

func custodyRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &custodyABI, h.Custody, nil, method, args...)
}

// View is the hub's state at the start of a pass.
type View struct {
	Paused, Retired bool
	Minter          common.Address
	ActiveHash      common.Hash
	PendingHash     common.Hash
	Active          SetData
	Pending         SetData
	LastID          uint64
	Actions         uint64
	Domain          common.Hash
}

func (v *View) started() bool { return v.ActiveHash != common.Hash{} }

// member reports whether signer counts in the active set.
func (v *View) member(signer common.Address) bool { return v.Active.weightOf(signer) > 0 }

// canSign also includes the set waiting to be confirmed.
func (v *View) canSign(signer common.Address) bool {
	return v.member(signer) || v.Pending.weightOf(signer) > 0
}

func (h *Hub) View(ctx context.Context) (*View, error) {
	var v View
	var err error
	if v.Paused, err = hubRead[bool](ctx, h, "paused"); err != nil {
		return nil, err
	}
	if v.Retired, err = hubRead[bool](ctx, h, "retired"); err != nil {
		return nil, err
	}
	if v.Minter, err = hubRead[common.Address](ctx, h, "minter"); err != nil {
		return nil, err
	}
	v.Domain = MinterDomain(h.RemoteChainID, v.Minter)
	active, err := setsRead[[32]byte](ctx, h, "activeHash")
	if err != nil {
		return nil, err
	}
	pending, err := setsRead[[32]byte](ctx, h, "pendingHash")
	if err != nil {
		return nil, err
	}
	v.ActiveHash, v.PendingHash = active, pending
	if v.Active, err = h.Set(ctx, v.ActiveHash); err != nil {
		return nil, err
	}
	if v.Pending, err = h.Set(ctx, v.PendingHash); err != nil {
		return nil, err
	}
	last, err := custodyRead[*big.Int](ctx, h, "lastId")
	if err != nil {
		return nil, err
	}
	count, err := hubRead[*big.Int](ctx, h, "actionCount")
	if err != nil {
		return nil, err
	}
	v.LastID, v.Actions = last.Uint64(), count.Uint64()
	return &v, nil
}

// Set returns a validator set. Its content follows from its hash, so it's cached.
func (h *Hub) Set(ctx context.Context, hash common.Hash) (SetData, error) {
	if hash == (common.Hash{}) {
		return SetData{}, nil
	}
	h.setMu.Lock()
	s, ok := h.sets[hash]
	h.setMu.Unlock()
	if ok {
		return s, nil
	}
	s, err := setsRead[SetData](ctx, h, "getSet", [32]byte(hash))
	if err != nil {
		return SetData{}, err
	}
	if s.Nonce == 0 {
		return SetData{}, nil
	}
	if SetHash(s.set()) != hash {
		return SetData{}, fmt.Errorf("the hub's set %s doesn't match its own hash", hash)
	}
	h.setMu.Lock()
	h.sets[hash] = s
	h.setMu.Unlock()
	return s, nil
}

func (h *Hub) Withdrawal(ctx context.Context, id uint64) (Withdrawal, error) {
	return hubRead[Withdrawal](ctx, h, "withdrawal", bigU(id))
}

func (h *Hub) Action(ctx context.Context, nonce uint64) (Action, error) {
	return hubRead[Action](ctx, h, "action", bigU(nonce))
}

func (h *Hub) ReturnState(ctx context.Context, minter common.Address, number uint64) (ReturnState, error) {
	return hubRead[ReturnState](ctx, h, "returnState", minter, bigU(number))
}

func (h *Hub) HasVoted(ctx context.Context, key common.Hash) (bool, error) {
	return hubRead[bool](ctx, h, "hasVoted", [32]byte(key), h.Self)
}

// Signatures returns the signatures stored for a digest and when it first
// reached 7500 weight (0 = not yet).
func (h *Hub) Signatures(ctx context.Context, digest common.Hash) ([]common.Address, []Sig, uint64, error) {
	out, err := read(ctx, h.c, &hubABI, h.Addr, nil, "signaturesOf", [32]byte(digest))
	if err != nil {
		return nil, nil, 0, err
	}
	return out[0].([]common.Address), *abi.ConvertType(out[1], new([]Sig)).(*[]Sig), out[2].(uint64), nil
}

func (h *Hub) Relayers(ctx context.Context) (map[common.Address]RelayerInfo, error) {
	out, err := read(ctx, h.c, &hubABI, h.Addr, nil, "relayers")
	if err != nil {
		return nil, err
	}
	list := out[0].([]common.Address)
	infos := *abi.ConvertType(out[1], new([]RelayerInfo)).(*[]RelayerInfo)
	m := make(map[common.Address]RelayerInfo, len(list))
	for i, a := range list {
		m[a] = infos[i]
	}
	return m, nil
}

func (h *Hub) RPCList(ctx context.Context) ([]RPC, error) {
	return read1[[]RPC](ctx, h.c, &rpcsABI, h.Rpcs, nil, "list")
}

// StakesAt recomputes a set from the stake it was made from.
func (h *Hub) StakesAt(ctx context.Context, block *big.Int) ([]Stake, error) {
	out, err := read(ctx, h.c, &setsABI, h.Sets, block, "stakesNow")
	if err != nil {
		return nil, err
	}
	ops, amounts := out[0].([]common.Address), out[1].([]*big.Int)
	stakes := make([]Stake, len(ops))
	for i, op := range ops {
		signer, err := read1[common.Address](ctx, h.c, &setsABI, h.Sets, block, "keyOf", op)
		if err != nil {
			return nil, err
		}
		if signer == (common.Address{}) {
			signer = op
			taken, err := read1[common.Address](ctx, h.c, &setsABI, h.Sets, block, "operatorOfKey", op)
			if err != nil {
				return nil, err
			}
			if taken != (common.Address{}) && taken != op {
				signer = common.BytesToAddress(crypto.Keccak256(word(op))[12:])
			}
		}
		stakes[i] = Stake{Signer: signer, Tokens: amounts[i]}
	}
	return stakes, nil
}

func tokensRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &tokensABI, h.Tokens, nil, method, args...)
}

// Listed returns every token the bridge accepts, closed ones too.
func (h *Hub) Listed(ctx context.Context) (map[uint32]TokenRow, error) {
	list, err := tokensRead[[]listedToken](ctx, h, "listed")
	if err != nil {
		return nil, err
	}
	m := make(map[uint32]TokenRow, len(list))
	for _, x := range list {
		m[x.Asset] = x.Row
	}
	return m, nil
}

// TokenInfo is a token's description, listed or not.
func (h *Hub) TokenInfo(ctx context.Context, asset uint32) (Token, error) {
	h.setMu.Lock()
	t, ok := h.infos[asset]
	h.setMu.Unlock()
	if ok {
		return t, nil
	}
	row, err := tokensRead[TokenRow](ctx, h, "token", asset)
	if err != nil {
		return Token{}, err
	}
	h.setMu.Lock()
	h.infos[asset] = row.Info
	h.setMu.Unlock()
	return row.Info, nil
}

// Amount prints an amount with its token, for people.
func (h *Hub) Amount(ctx context.Context, asset uint32, v *big.Int) string {
	t, err := h.TokenInfo(ctx, asset)
	if err != nil {
		return fmt.Sprintf("%s units of token %d", v, asset)
	}
	return UnitsOf(v, t.Decimals) + " " + t.Symbol
}

// errNotMined means a transaction was sent and didn't show up in time.
var errNotMined = errors.New("transaction not mined in time")

// Send simulates a call to a SteemVM contract, sends it with the bridge key and
// waits for it. A call that would fail is never sent, so it costs nothing.
func (h *Hub) Send(ctx context.Context, a *abi.ABI, to common.Address, method string, args ...any) error {
	return h.sendGas(ctx, 250_000, a, to, method, args...)
}

// listingGas is what the vote that completes a listing needs on top: it creates
// the wrapped token.
const listingGas = 2_500_000

// sendGas is Send with a spare amount of gas on top of the estimate. The vote that
// reaches 7500 does more work than the ones before it, and it may turn out to be
// ours after the estimate.
func (h *Hub) sendGas(ctx context.Context, spare uint64, a *abi.ABI, to common.Address, method string, args ...any) error {
	data, err := a.Pack(method, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	for try := 0; ; try++ {
		err := h.sendOnce(ctx, spare, to, method, data)
		if err == nil || try == 5 || !nonceClash(err) || !sleep(ctx, 4*time.Second) {
			return err
		}
	}
}

// nonceClash reports that another program used the bridge key at the same moment:
// an operator command while the oracle runs.
func nonceClash(err error) bool {
	for _, s := range []string{"replacement transaction underpriced", "nonce too low", "invalid nonce", "invalid sequence", "already known"} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

func (h *Hub) sendOnce(ctx context.Context, spare uint64, to common.Address, method string, data []byte) error {
	gas, err := h.c.EstimateGas(ctx, ethereum.CallMsg{From: h.Self, To: &to, Data: data})
	if err != nil {
		return fmt.Errorf("%s: %w", method, explain(err))
	}
	gas += gas/2 + spare
	price, err := h.c.SuggestGasPrice(ctx)
	if err != nil {
		return err
	}
	price.Mul(price, big.NewInt(5)).Div(price, big.NewInt(4))
	nonce, err := h.c.PendingNonceAt(ctx, h.Self)
	if err != nil {
		return err
	}
	tx, err := types.SignNewTx(h.key, types.LatestSignerForChainID(h.chainID), &types.LegacyTx{
		Nonce: nonce, GasPrice: price, Gas: gas, To: &to, Data: data,
	})
	if err != nil {
		return err
	}
	if err := h.c.SendTransaction(ctx, tx); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if r, err := h.c.TransactionReceipt(ctx, tx.Hash()); err == nil {
			if r.Status != types.ReceiptStatusSuccessful {
				// Somebody else was faster, most likely. The same call now says why.
				if _, err := h.c.EstimateGas(ctx, ethereum.CallMsg{From: h.Self, To: &to, Data: data}); err != nil {
					return fmt.Errorf("%s: transaction %s failed: %w", method, tx.Hash(), explain(err))
				}
				return fmt.Errorf("%s: transaction %s failed", method, tx.Hash())
			}
			return nil
		}
		if !sleep(ctx, 700*time.Millisecond) {
			return ctx.Err()
		}
	}
	return fmt.Errorf("%s %s: %w", method, tx.Hash(), errNotMined)
}

func bigU(v uint64) *big.Int { return new(big.Int).SetUint64(v) }

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func isRevert(err error, names ...string) bool {
	var r *RevertError
	if !errors.As(err, &r) {
		return false
	}
	for _, n := range names {
		if r.Name == n {
			return true
		}
	}
	return len(names) == 0
}

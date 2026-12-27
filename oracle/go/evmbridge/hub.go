package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// nodeTimeout bounds one request to the validator's own node.
const nodeTimeout = 15 * time.Second

// Hub talks to the contracts on SteemVM through the validator's OWN node.
type Hub struct {
	c       *ethclient.Client
	chainID *big.Int
	key     *ecdsa.PrivateKey // bridge key
	Self    common.Address

	Addr, Votes, Fees, Sets, Rpcs, Tokens, Custody common.Address
	RemoteChainID                                  uint64

	sendMu sync.Mutex
	setMu  sync.Mutex
	sets   map[common.Hash]SetData
	infos  map[uint32]Token // a described token never changes
}

// OpenHub connects and reads the addresses that never change.
func OpenHub(ctx context.Context, nodeEVM string, hub common.Address, key *ecdsa.PrivateKey) (*Hub, error) {
	// A node that takes the request and never answers must not stop the bridge silently.
	client, err := rpc.DialOptions(ctx, nodeEVM, rpc.WithHTTPClient(&http.Client{Timeout: nodeTimeout}))
	if err != nil {
		return nil, fmt.Errorf("SteemVM EVM RPC %s: %w", nodeEVM, err)
	}
	c := ethclient.NewClient(client)
	h := &Hub{c: c, key: key, Self: crypto.PubkeyToAddress(key.PublicKey), Addr: hub, sets: map[common.Hash]SetData{}, infos: map[uint32]Token{}}
	if h.chainID, err = c.ChainID(ctx); err != nil {
		return nil, fmt.Errorf("SteemVM EVM RPC %s: %w", nodeEVM, err)
	}
	for _, f := range []struct {
		name string
		to   *common.Address
	}{{"votes", &h.Votes}, {"feeBook", &h.Fees}, {"sets", &h.Sets}, {"rpcs", &h.Rpcs}, {"tokens", &h.Tokens}, {"custody", &h.Custody}} {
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

func votesRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &votesABI, h.Votes, nil, method, args...)
}

// readMany calls one view function many times in few requests. Anyone can add
// transfers, and any validator votes, so one request each would slow every duty
// down.
func readMany[T any](ctx context.Context, h *Hub, a *abi.ABI, addr common.Address, method string, args [][]any) ([]T, error) {
	const size = 100
	out := make([]T, 0, len(args))
	for len(args) > 0 {
		part := args[:min(size, len(args))]
		args = args[len(part):]
		batch := make([]rpc.BatchElem, len(part))
		for i, x := range part {
			in, err := a.Pack(method, x...)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", method, err)
			}
			batch[i] = rpc.BatchElem{Method: "eth_call", Result: new(hexutil.Bytes),
				Args: []any{map[string]any{"to": addr, "data": hexutil.Bytes(in)}, "latest"}}
		}
		if err := h.c.Client().BatchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		for _, b := range batch {
			if b.Error != nil {
				return nil, fmt.Errorf("%s: %w", method, explain(b.Error))
			}
			v, err := a.Unpack(method, *b.Result.(*hexutil.Bytes))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", method, err)
			}
			out = append(out, *abi.ConvertType(v[0], new(T)).(*T))
		}
	}
	return out, nil
}

// Age is how old the node's newest block is. A node that is catching up shows an
// old state as if it were now.
func (h *Hub) Age(ctx context.Context) (time.Duration, error) {
	b, err := h.c.HeaderByNumber(ctx, nil)
	if err != nil { // the node can't show a block until it has indexed its transactions
		n, nerr := h.c.BlockNumber(ctx)
		if nerr != nil || n == 0 {
			return 0, err
		}
		if b, err = h.c.HeaderByNumber(ctx, bigU(n-1)); err != nil {
			return 0, err
		}
	}
	return time.Since(unix(b.Time)), nil
}

func custodyRead[T any](ctx context.Context, h *Hub, method string, args ...any) (T, error) {
	return read1[T](ctx, h.c, &custodyABI, h.Custody, nil, method, args...)
}

// View is the hub's state at the start of a pass.
type View struct {
	Paused, Retired bool
	PausedAt        uint64
	PauseNonce      uint64 // nonce of the latest pause that passed
	Lifted          uint64 // every pause up to this one is over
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

// hasNext reports whether the pending set is the one after the active set.
func (v *View) hasNext() bool {
	return numberOf(v.Pending.Nonce) == numberOf(v.Active.Nonce)+1
}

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
	if v.PendingHash != v.ActiveHash { // the same set may be made again later: then only its time differs
		h.forgetSet(v.PendingHash)
	}
	if v.Pending, err = h.Set(ctx, v.PendingHash); err != nil {
		return nil, err
	}
	last, err := custodyRead[*big.Int](ctx, h, "lastId")
	if err != nil {
		return nil, err
	}
	v.LastID = last.Uint64()
	if v.PausedAt, err = hubRead[uint64](ctx, h, "pausedAt"); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		to   *uint64
	}{{"count", &v.Actions}, {"pauseNonce", &v.PauseNonce}, {"lifted", &v.Lifted}} {
		x, err := votesRead[*big.Int](ctx, h, f.name)
		if err != nil {
			return nil, err
		}
		*f.to = x.Uint64()
	}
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

func (h *Hub) forgetSet(hash common.Hash) {
	h.setMu.Lock()
	delete(h.sets, hash)
	h.setMu.Unlock()
}

func (h *Hub) Withdrawal(ctx context.Context, id uint64) (Withdrawal, error) {
	return hubRead[Withdrawal](ctx, h, "withdrawal", bigU(id))
}

// Withdrawals reads several transfers at once.
func (h *Hub) Withdrawals(ctx context.Context, ids []uint64) ([]Withdrawal, error) {
	return readMany[Withdrawal](ctx, h, &hubABI, h.Addr, "withdrawal", numbers(ids))
}

func (h *Hub) Action(ctx context.Context, n uint64) (Action, error) {
	return votesRead[Action](ctx, h, "action", bigU(n))
}

// ActionList reads several votes at once.
func (h *Hub) ActionList(ctx context.Context, ns []uint64) ([]Action, error) {
	return readMany[Action](ctx, h, &votesABI, h.Votes, "action", numbers(ns))
}

func numbers(ns []uint64) [][]any {
	out := make([][]any, len(ns))
	for i, n := range ns {
		out[i] = []any{bigU(n)}
	}
	return out
}

// upTo lists the numbers from a to b.
func upTo(a, b uint64) []uint64 {
	var out []uint64
	for ; a <= b; a++ {
		out = append(out, a)
	}
	return out
}

func (h *Hub) ReturnState(ctx context.Context, minter common.Address, number uint64) (ReturnState, error) {
	return hubRead[ReturnState](ctx, h, "returnState", minter, bigU(number))
}

// ReturnStates reads several returns at once.
func (h *Hub) ReturnStates(ctx context.Context, minter common.Address, numbers []uint64) ([]ReturnState, error) {
	args := make([][]any, len(numbers))
	for i, n := range numbers {
		args[i] = []any{minter, bigU(n)}
	}
	return readMany[ReturnState](ctx, h, &hubABI, h.Addr, "returnState", args)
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

func (h *Hub) Messengers(ctx context.Context) (map[common.Address]MessengerInfo, error) {
	out, err := read(ctx, h.c, &hubABI, h.Addr, nil, "messengers")
	if err != nil {
		return nil, err
	}
	list := out[0].([]common.Address)
	infos := *abi.ConvertType(out[1], new([]MessengerInfo)).(*[]MessengerInfo)
	m := make(map[common.Address]MessengerInfo, len(list))
	for i, a := range list {
		m[a] = infos[i]
	}
	return m, nil
}

func (h *Hub) RPCList(ctx context.Context) ([]RPC, error) {
	return read1[[]RPC](ctx, h.c, &rpcsABI, h.Rpcs, nil, "list")
}

// StakesAt recomputes the set s from the stake it was made from. s may list a validator
// under any bridge key that validator registered: one that's replaced in the same block
// is no reason to refuse the set.
func (h *Hub) StakesAt(ctx context.Context, block *big.Int, s SetData) ([]Stake, error) {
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
				signer = placeholder(op)
			}
		}
		if listed := s.signerOf(op); listed != (common.Address{}) && listed != signer {
			owner, err := read1[common.Address](ctx, h.c, &setsABI, h.Sets, nil, "operatorOfKey", listed)
			if err != nil {
				return nil, err
			}
			// Its own address, or the placeholder: it registered its first key in that block.
			if owner == op || listed == op || listed == placeholder(op) {
				signer = listed
			}
		}
		stakes[i] = Stake{Signer: signer, Tokens: amounts[i]}
	}
	return stakes, nil
}

// placeholder stands for a validator whose address is another one's bridge key.
func placeholder(op common.Address) common.Address {
	return common.BytesToAddress(crypto.Keccak256(word(op))[12:])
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

// Minimum is the least of a token that can leave for BNB now.
func (h *Hub) Minimum(ctx context.Context, asset uint32) (*big.Int, error) {
	return tokensRead[*big.Int](ctx, h, "minimumOf", asset)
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
	return UnitsOf(v, t.Decimals) + " " + t.Label()
}

// OnChainError means a transaction was mined and failed, so its gas is gone.
type OnChainError struct {
	Tx  common.Hash
	Why error
}

func (e *OnChainError) Error() string {
	if e.Why == nil {
		return fmt.Sprintf("transaction %s failed", e.Tx)
	}
	return fmt.Sprintf("transaction %s failed: %v", e.Tx, e.Why)
}

func (e *OnChainError) Unwrap() error { return e.Why }

var (
	// errNotMined means a transaction was sent and didn't show up in time.
	errNotMined = errors.New("transaction not mined in time")
	// errNoResult means it was executed, but SteemVM couldn't write the result and made
	// no receipt: a payout to one of its system accounts ends like this.
	errNoResult = errors.New("SteemVM refused the result of the transaction")
)

// noReceiptAfter is how long a receipt may take once the transaction's nonce is used.
const noReceiptAfter = 8 * time.Second

// Send simulates a call to a SteemVM contract, sends it with the bridge key and
// waits for it. A call that would fail is never sent, so it costs nothing.
func (h *Hub) Send(ctx context.Context, a *abi.ABI, to common.Address, method string, args ...any) error {
	return h.sendGas(ctx, 250_000, a, to, method, args...)
}

// RPCByID looks up one RPC address, in use or only recorded. Its Url is empty if
// it's neither.
func (h *Hub) RPCByID(ctx context.Context, id common.Hash) (RPC, error) {
	return read1[RPC](ctx, h.c, &rpcsABI, h.Rpcs, nil, "get", [32]byte(id))
}

// maxTxGas is the most gas one transaction may have (EIP-7825).
const maxTxGas = 1 << 24

// payGas is the most gas a payout may have. The contract gives the recipient
// 100,000 at most, so more would mean something is wrong.
const payGas = 1_000_000

// bridgeKeyReserve stays on the bridge key for pausing and for validator sets (0.1
// STEEM): transfers, returns and payouts, which strangers cause, may not use it up.
var bridgeKeyReserve = big.NewInt(100_000_000_000_000_000)

// vital are the calls the reserve is for.
var vital = map[string]bool{"signAction": true, "propose": true, "signSet": true, "confirmSetUpdate": true, "registerBridgeKey": true, "startSetUpdate": true}

var errReserve = errors.New("the bridge key is almost empty: send it about 1 STEEM. What's left is kept for pausing and for validator sets")

// PayOut pays a finalized return with a gas limit nobody else can raise.
func (h *Hub) PayOut(ctx context.Context, minter common.Address, number uint64) error {
	return h.send(ctx, h.key, 0, payGas, &hubABI, h.Addr, "payOut", minter, bigU(number))
}

// voteBalance is what a key needs to propose a vote and sign it (0.02 STEEM).
var voteBalance = big.NewInt(20_000_000_000_000_000)

// payer is the hub client to vote to pause with: h itself, or one that sends from the
// operator address if the bridge key is almost empty. Whoever stole that key takes every
// STEEM sent to it, so filling it up again wouldn't help.
func (h *Hub) payer(ctx context.Context, operator *ecdsa.PrivateKey) *Hub {
	have, err := h.c.BalanceAt(ctx, h.Self, nil)
	if err != nil || have.Cmp(voteBalance) >= 0 {
		return h
	}
	return h.with(operator)
}

// with is the same hub, sending with another key.
func (h *Hub) with(key *ecdsa.PrivateKey) *Hub {
	return &Hub{
		c: h.c, chainID: h.chainID, key: key, Self: crypto.PubkeyToAddress(key.PublicKey),
		Addr: h.Addr, Votes: h.Votes, Fees: h.Fees, Sets: h.Sets, Rpcs: h.Rpcs, Tokens: h.Tokens, Custody: h.Custody,
		RemoteChainID: h.RemoteChainID, sets: map[common.Hash]SetData{}, infos: map[uint32]Token{},
	}
}

// listingGas is what the vote that completes a listing needs on top: it creates
// the wrapped token.
const listingGas = 2_500_000

// sendGas is Send with a spare amount of gas on top of the estimate. The vote that
// reaches 7500 does more work than the ones before it, and it may turn out to be
// ours after the estimate.
func (h *Hub) sendGas(ctx context.Context, spare uint64, a *abi.ABI, to common.Address, method string, args ...any) error {
	return h.send(ctx, h.key, spare, maxTxGas, a, to, method, args...)
}

func (h *Hub) send(ctx context.Context, key *ecdsa.PrivateKey, spare, limit uint64, a *abi.ABI, to common.Address, method string, args ...any) error {
	data, err := a.Pack(method, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if key == h.key && !vital[method] {
		have, err := h.c.BalanceAt(ctx, h.Self, nil)
		if err != nil {
			return err
		}
		if have.Cmp(bridgeKeyReserve) < 0 {
			return errReserve
		}
	}
	return h.submit(ctx, key, spare, limit, to, nil, method, data)
}

func (h *Hub) submit(ctx context.Context, key *ecdsa.PrivateKey, spare, limit uint64, to common.Address, value *big.Int, method string, data []byte) error {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	for try := 0; ; try++ {
		err := h.sendOnce(ctx, key, spare, limit, to, value, method, data)
		if err == nil || try == 5 || !nonceClash(err) || !sleep(ctx, 4*time.Second) {
			return err
		}
	}
}

// nonceClash reports that something else used the same address at the same moment: an
// operator command while the oracle runs, or a price vote from the operator address.
func nonceClash(err error) bool {
	for _, s := range []string{"replacement transaction underpriced", "nonce too low", "invalid nonce", "invalid sequence", "already known", "already reserved"} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// gasLimit adds a margin to an estimate without going over the limit.
func gasLimit(estimate, spare, limit uint64) (uint64, error) {
	if estimate > limit {
		return 0, fmt.Errorf("needs %d gas, more than the %d allowed", estimate, limit)
	}
	return min(estimate+estimate/2+spare, limit), nil
}

func (h *Hub) sendOnce(ctx context.Context, key *ecdsa.PrivateKey, spare, limit uint64, to common.Address, value *big.Int, method string, data []byte) error {
	from := crypto.PubkeyToAddress(key.PublicKey)
	call := ethereum.CallMsg{From: from, To: &to, Data: data, Value: value}
	gas, err := h.c.EstimateGas(ctx, call)
	if err != nil {
		return fmt.Errorf("%s: %w", method, explain(err))
	}
	if gas, err = gasLimit(gas, spare, limit); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	price, err := h.c.SuggestGasPrice(ctx)
	if err != nil {
		return err
	}
	price.Mul(price, big.NewInt(5)).Div(price, big.NewInt(4))
	nonce, err := h.c.PendingNonceAt(ctx, from)
	if err != nil {
		return err
	}
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(h.chainID), &types.LegacyTx{
		Nonce: nonce, GasPrice: price, Gas: gas, To: &to, Data: data, Value: value,
	})
	if err != nil {
		return err
	}
	if err := h.c.SendTransaction(ctx, tx); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	deadline := time.Now().Add(45 * time.Second)
	var used time.Time // since when a transaction with this nonce is in a block
	for time.Now().Before(deadline) {
		if r, err := h.c.TransactionReceipt(ctx, tx.Hash()); err == nil {
			if r.Status != types.ReceiptStatusSuccessful {
				// Somebody else was faster, most likely. The same call now says why.
				failed := &OnChainError{Tx: tx.Hash()}
				if _, err := h.c.EstimateGas(ctx, call); err != nil {
					failed.Why = explain(err)
				}
				return fmt.Errorf("%s: %w", method, failed)
			}
			return nil
		}
		if n, err := h.c.NonceAt(ctx, from, nil); err == nil && n > nonce {
			if used.IsZero() {
				used = time.Now()
			} else if time.Since(used) > noReceiptAfter {
				return fmt.Errorf("%s %s: %w", method, tx.Hash(), errNoResult)
			}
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

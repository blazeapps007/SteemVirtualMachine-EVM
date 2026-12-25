package evmbridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// One test or more for every finding of the internal audit about the oracle
// (contracts/evm-bridge/audits/2026-12-23-internal).

type quiet struct{}

func (quiet) Info(string, ...any)  {}
func (quiet) Error(string, ...any) {}

// fakeNode answers JSON-RPC like a node whose contracts are Go functions.
type fakeNode struct {
	mu       sync.Mutex
	views    map[string]func(in []any) []any // by selector
	abis     map[string]*abi.Method
	age      time.Duration
	estimate uint64
	balance  *big.Int
	requests int
	sent     []*types.Transaction
	failTx   bool
	code     bool                      // every address has code
	gasPrice int64                     // 0 = 1 gwei
	refuse   map[common.Address]string // simulations from this sender revert with that error
}

func newFake(t *testing.T) (*fakeNode, string) {
	f := &fakeNode{views: map[string]func([]any) []any{}, abis: map[string]*abi.Method{}, balance: big.NewInt(1e18), refuse: map[common.Address]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeNode) view(a abi.ABI, method string, fn func(in []any) []any) {
	m := a.Methods[method]
	f.views[string(m.ID)], f.abis[string(m.ID)] = fn, &m
}

func (f *fakeNode) constant(a abi.ABI, method string, out ...any) {
	f.view(a, method, func([]any) []any { return out })
}

type rpcRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func (f *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	w.Header().Set("Content-Type", "application/json")
	var raw json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	if raw[0] != '[' {
		var one rpcRequest
		_ = json.Unmarshal(raw, &one)
		_ = json.NewEncoder(w).Encode(f.answer(one))
		return
	}
	var many []rpcRequest
	_ = json.Unmarshal(raw, &many)
	out := make([]any, len(many))
	for i := range many {
		out[i] = f.answer(many[i])
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeNode) answer(q rpcRequest) any {
	res, revert := f.handle(q)
	m := map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": res}
	if revert != "" {
		delete(m, "result")
		e := map[string]any{"code": 3, "message": "execution reverted"}
		for _, a := range allABIs {
			if x, ok := a.Errors[revert]; ok {
				e["data"] = hexutil.Encode(x.ID[:4])
			}
		}
		m["error"] = e
	}
	return m
}

func (f *fakeNode) handle(q rpcRequest) (any, string) {
	var call struct {
		From  common.Address `json:"from"`
		Data  hexutil.Bytes  `json:"data"`
		Input hexutil.Bytes  `json:"input"`
	}
	if len(q.Params) > 0 {
		_ = json.Unmarshal(q.Params[0], &call)
	}
	if len(call.Input) > 0 {
		call.Data = call.Input
	}
	switch q.Method {
	case "eth_chainId":
		return "0x38", ""
	case "eth_getBlockByNumber":
		h := &types.Header{Number: big.NewInt(100), Difficulty: new(big.Int), Time: uint64(time.Now().Add(-f.age).Unix())} //nolint:gosec // test
		return h, ""
	case "eth_gasPrice":
		return (*hexutil.Big)(big.NewInt(cmp.Or(f.gasPrice, 1e9))), ""
	case "eth_getCode":
		if f.code {
			return "0x00", ""
		}
		return "0x", ""
	case "eth_getBalance":
		return (*hexutil.Big)(f.balance), ""
	case "eth_getTransactionCount":
		return "0x1", ""
	case "eth_estimateGas":
		if e := f.refuse[call.From]; e != "" {
			return nil, e
		}
		return hexutil.Uint64(f.estimate), ""
	case "eth_sendRawTransaction":
		var b hexutil.Bytes
		_ = json.Unmarshal(q.Params[0], &b)
		tx := new(types.Transaction)
		_ = tx.UnmarshalBinary(b)
		f.sent = append(f.sent, tx)
		return tx.Hash(), ""
	case "eth_getTransactionReceipt":
		var h common.Hash
		_ = json.Unmarshal(q.Params[0], &h)
		rc := &types.Receipt{Status: 1, TxHash: h, GasUsed: 21000, Logs: []*types.Log{}, BlockNumber: big.NewInt(100), EffectiveGasPrice: big.NewInt(1)}
		if f.failTx {
			rc.Status = 0
		}
		return rc, ""
	case "eth_call":
		if len(call.Data) >= 4 {
			if fn := f.views[string(call.Data[:4])]; fn != nil {
				m := f.abis[string(call.Data[:4])]
				in, _ := m.Inputs.Unpack(call.Data[4:])
				b, err := m.Outputs.Pack(fn(in)...)
				if err != nil {
					panic(m.Name + ": " + err.Error())
				}
				return hexutil.Bytes(b), ""
			}
		}
		if e := f.refuse[call.From]; e != "" {
			return nil, e
		}
		return "0x", ""
	}
	return nil, "unknown method"
}

func testRunner(t *testing.T, url string) *Runner {
	c, err := ethclient.Dial(url)
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	op, err := crypto.GenerateKey()
	require.NoError(t, err)
	st, err := openStore(t.TempDir(), addr(1))
	require.NoError(t, err)
	hub := &Hub{c: c, key: key, Self: crypto.PubkeyToAddress(key.PublicKey), chainID: big.NewInt(56), RemoteChainID: 56,
		sets: map[common.Hash]SetData{}, infos: map[uint32]Token{0: {Symbol: "STEEM", Decimals: 18}}}
	return &Runner{
		log: quiet{}, hub: hub, store: st, view: &View{ActiveHash: common.Hash{1}}, remote: NewRemote(56, addr(1)),
		cfg: Config{Turn: 20 * time.Second, BridgeKey: key, OperatorKey: op}, operator: crypto.PubkeyToAddress(op.PublicKey),
		openWithdraw: map[uint64]Withdrawal{}, openActions: map[uint64]Action{}, nextAction: 1, nextWithdrawal: 1,
		done: map[string]common.Hash{}, retry: map[string]backoff{}, logged: map[string]time.Time{}, suspects: suspicions{},
		unpaid: map[common.Address]unpaid{}, agreedAt: time.Now(), blockAt: time.Now().Add(time.Hour),
	}
}

func newTrack() *track {
	return &track{minter: addr(9), returns: map[uint64]Return{}, deliver: map[uint64]Delivery{}, doubt: map[uint64]Delivery{}}
}

// H-1: a payout may not use up the bridge key, whatever the recipient does.
func TestPayoutGasIsBounded(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	f.estimate = 900_000
	require.NoError(t, r.hub.PayOut(context.Background(), addr(9), 1))
	require.Len(t, f.sent, 1)
	require.EqualValues(t, payGas, f.sent[0].Gas(), "never more than the ceiling")

	f.estimate = payGas + 1
	require.ErrorContains(t, r.hub.PayOut(context.Background(), addr(9), 1), "more than")
	f.estimate, f.balance = 100_000, new(big.Int).Sub(bridgeKeyReserve, big.NewInt(1))
	require.ErrorIs(t, r.hub.PayOut(context.Background(), addr(9), 1), errReserve)
	require.Len(t, f.sent, 1, "nothing else was sent")
}

func TestFailedPayoutsStop(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	f.estimate, f.failTx = 200_000, true
	f.view(hubABI, "returnState", func([]any) []any {
		return []any{ReturnState{To: addr(3), FinalizedAt: 1, FinalizedBy: r.hub.Self, Amount: big.NewInt(1)}}
	})
	r.view.Active = SetData{Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	r.shareView(r.view, nil)
	r.expectPayouts(addr(9), 1)
	l := newPayLoop(context.Background(), r)
	key := "pay " + addr(9).Hex() + " 1"
	for range 20 { // as often as it's allowed to, over many hours
		_ = l.pass()
		if b := l.retry[key]; time.Until(b.until) < 2*time.Hour {
			b.until = time.Time{}
			l.retry[key] = b
		}
	}
	require.Len(t, f.sent, maxTries, "after that, once a day")
	require.Contains(t, r.unpaid[addr(9)], uint64(1), "and it isn't given up")
}

// L-7: a large but possible update fits into one transaction.
func TestGasLimit(t *testing.T) {
	for _, c := range []struct{ estimate, want uint64 }{{100_000, 400_000}, {12_000_000, maxTxGas}, {maxTxGas, maxTxGas}} {
		got, err := gasLimit(c.estimate, 250_000, maxTxGas)
		require.NoError(t, err)
		require.Equal(t, c.want, got)
	}
	_, err := gasLimit(maxTxGas+1, 0, maxTxGas)
	require.Error(t, err)
}

// M-12: a node that is behind accuses nobody, and one odd reading proves nothing.
func TestAlarmNeedsThreeReadings(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	known := false
	real5 := Delivery{Id: big.NewInt(5), To: addr(2), Messenger: addr(3), BlockNumber: 1, Amount: big.NewInt(1)}
	f.view(hubABI, "withdrawal", func([]any) []any {
		if known {
			return []any{Withdrawal{To: addr(2), Amount: big.NewInt(1), BridgeFee: new(big.Int), Fee: new(big.Int)}}
		}
		return []any{Withdrawal{Amount: new(big.Int), BridgeFee: new(big.Int), Fee: new(big.Int)}}
	})
	ctx, tr, none := context.Background(), newTrack(), &agreed{}

	r.age = time.Minute // behind: no verdict, but not forgotten either
	for range 5 {
		require.NoError(t, r.checkHealth(ctx, tr, &agreed{Recent: []Delivery{real5}}))
	}
	require.Empty(t, r.store.alarm())
	r.age = time.Second
	require.NoError(t, r.checkHealth(ctx, tr, none)) // the page moved on, the doubt stays
	require.NoError(t, r.checkHealth(ctx, tr, none))
	require.Empty(t, r.store.alarm())
	known = true // the node caught up
	require.NoError(t, r.checkHealth(ctx, tr, none))
	require.Empty(t, r.store.alarm())
	require.Empty(t, tr.doubt)
	require.Empty(t, r.suspects)

	known = false
	require.NoError(t, r.checkHealth(ctx, tr, &agreed{Recent: []Delivery{real5}}))
	require.NoError(t, r.checkHealth(ctx, tr, none))
	require.Empty(t, r.store.alarm())
	require.NoError(t, r.checkHealth(ctx, tr, none))
	require.Contains(t, r.store.alarm(), "never requested")
}

func TestStaleNodeDoesNothing(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	zero := new(big.Int)
	for m, v := range map[string]any{"paused": false, "retired": false, "minter": addr(9), "pausedAt": uint64(0)} {
		f.constant(hubABI, m, v)
	}
	f.constant(setsABI, "activeHash", [32]byte{1})
	f.constant(setsABI, "pendingHash", [32]byte{})
	f.constant(setsABI, "getSet", SetData{})
	f.constant(custodyABI, "lastId", zero)
	f.constant(tokensABI, "listed", []listedToken{})
	for _, m := range []string{"count", "pauseNonce", "lifted"} {
		f.constant(votesABI, m, zero)
	}
	f.age = 5 * time.Minute
	at := time.Now()
	require.ErrorContains(t, r.pass(context.Background(), &at), "behind")
}

// M-13: many votes and transfers are read in few requests, and dull votes rarely.
func TestReadsAreBatched(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	now := uint64(time.Now().Unix()) //nolint:gosec // test
	calls := 0
	f.view(votesABI, "action", func(in []any) []any {
		calls++
		a := Action{Kind: KindSetCap, CreatedAt: now, Value: in[0].(*big.Int)}
		if in[0].(*big.Int).Uint64() == 700 {
			a.Kind = KindPause
		}
		return []any{a}
	})
	f.view(hubABI, "withdrawal", func(in []any) []any {
		return []any{Withdrawal{Amount: in[0].(*big.Int), BridgeFee: new(big.Int), Fee: new(big.Int)}}
	})
	r.view.Actions, r.view.LastID = 1000, 1000
	require.NoError(t, r.readActions(context.Background()))
	require.Len(t, r.openActions, 1000)
	require.EqualValues(t, 432, r.openActions[432].Value.Int64())
	require.Less(t, f.requests, 20)
	calls = 0
	require.NoError(t, r.readActions(context.Background()))
	require.Equal(t, 1, calls, "only the pause")

	f.requests = 0
	require.NoError(t, r.readWithdrawals(context.Background()))
	require.Len(t, r.openWithdraw, 1000)
	require.EqualValues(t, 999, r.openWithdraw[999].Amount.Int64())
	require.Less(t, f.requests, 20)
}

// M-6: a delegation later in the same block doesn't block a set update.
func TestCheckWeights(t *testing.T) {
	stakes := func(a, b int64) []Stake { return []Stake{{addr(1), big.NewInt(a)}, {addr(2), big.NewInt(b)}} }
	set := func(a, b int64) SetData {
		s, w, err := Weights(stakes(a, b))
		require.NoError(t, err)
		return SetData{Signers: s, Weights: w}
	}
	require.NoError(t, checkWeights(set(5000, 5000), stakes(5000, 5000)))
	require.NoError(t, checkWeights(set(5000, 5000), stakes(5050, 4950)))
	require.Error(t, checkWeights(set(5000, 5000), stakes(5060, 4940)))
	require.Error(t, checkWeights(set(5000, 5000), append(stakes(5000, 5000), Stake{addr(3), big.NewInt(1)})))
}

// H-4, M-1: what counts as trouble, and when to vote for a pause again.
func TestPauseDecisions(t *testing.T) {
	now := time.Now()
	at := func(ago time.Duration) uint64 { return uint64(now.Add(-ago).Unix()) } //nolint:gosec // test
	mine, theirs := common.Hash{1}, common.Hash{2}
	known := func(h common.Hash) (bool, error) { return h == mine, nil }

	a, q, err := strangeSet(&bnbView{SetHash: mine}, known)
	require.NoError(t, err)
	require.False(t, a || q)
	a, q, _ = strangeSet(&bnbView{SetHash: mine, Next: nextSet{Hash: theirs, ReadyAt: 1}}, known)
	require.False(t, a)
	require.True(t, q)
	a, _, _ = strangeSet(&bnbView{SetHash: theirs}, known)
	require.True(t, a)
	_, _, err = strangeSet(&bnbView{}, func(common.Hash) (bool, error) { return false, errors.New("node down") })
	require.Error(t, err)

	first := Action{Kind: KindPause, CreatedAt: at(3 * time.Hour), PassedAt: at(3 * time.Hour), Carried: true}
	p1 := first.nonce(4)
	paused := &View{Paused: true, PauseNonce: p1}
	require.True(t, strangeUnpause(paused, &bnbView{LastPause: p1}))
	require.False(t, strangeUnpause(paused, &bnbView{LastPause: p1, Paused: true}))
	require.False(t, strangeUnpause(paused, &bnbView{}), "the pause just hasn't arrived")
	require.False(t, strangeUnpause(&View{Paused: true, PauseNonce: p1, Lifted: p1}, &bnbView{LastPause: p1}), "voted for")

	none := map[uint64]Action{}
	require.True(t, pauseWanted(&View{}, nil, false, none, now))
	require.False(t, pauseWanted(paused, nil, false, none, now), "BNB can't be read")
	require.False(t, pauseWanted(paused, &bnbView{Paused: true, LastPause: p1}, false, none, now))
	require.True(t, pauseWanted(paused, &bnbView{Paused: true, LastPause: p1}, true, none, now), "a foreign set waits there")
	require.True(t, pauseWanted(paused, &bnbView{LastPause: p1}, false, map[uint64]Action{4: first}, now), "BNB runs again")

	second := Action{Kind: KindPause, CreatedAt: at(time.Minute), PassedAt: at(time.Minute)}
	require.False(t, pauseWanted(paused, &bnbView{LastPause: p1}, false, map[uint64]Action{5: second}, now), "one is on its way")
	second.CreatedAt = at(49 * time.Hour)
	require.True(t, pauseWanted(paused, &bnbView{LastPause: p1 >> 32 << 31}, false, map[uint64]Action{5: second}, now), "too old for BNB")
}

func TestSuspicions(t *testing.T) {
	s, later := suspicions{}, time.Now().Add(time.Hour)
	a, b := map[string]problem{"a": {Why: "why a"}}, map[string]problem{"a": {Why: "why a"}, "b": {Why: "why b"}}
	require.Empty(t, s.look(a, later))
	require.Empty(t, s.look(b, later))
	require.Equal(t, "why a", s.look(b, later), "b was seen only twice")
	require.Empty(t, s.look(nil, later))
	stuck := time.Now()
	require.Empty(t, s.look(a, later))

	// Nothing newer has come in since the first sight: the own node may be stuck.
	for range 10 {
		require.Empty(t, s.look(b, stuck))
	}
	require.Equal(t, "why a", s.look(b, later))
}

func TestActionTimes(t *testing.T) {
	now := time.Now()
	at := func(ago time.Duration) uint64 { return uint64(now.Add(-ago).Unix()) } //nolint:gosec // test
	day := 24 * time.Hour
	require.True(t, finished(Action{Kind: KindPause, CreatedAt: at(25 * time.Hour)}))
	require.False(t, finished(Action{Kind: KindSetCap, CreatedAt: at(25 * time.Hour)}))
	require.True(t, finished(Action{Kind: KindSetCap, CreatedAt: at(8 * day)}))
	require.False(t, finished(Action{Kind: KindUpgradeRemote, CreatedAt: at(20 * day), PassedAt: at(19 * day)}))
	require.True(t, finished(Action{Kind: KindUpgradeRemote, CreatedAt: at(24 * day), PassedAt: at(19 * day)}))
	require.True(t, tooOldForRemote(Action{Kind: KindPause, CreatedAt: at(49 * time.Hour)}, now))
	require.False(t, tooOldForRemote(Action{Kind: KindUpgradeRemote, CreatedAt: at(49 * time.Hour)}, now))
	require.True(t, tooOldForRemote(Action{Kind: KindUpgradeRemote, CreatedAt: at(15 * day)}, now))

	a := Action{CreatedAt: 1_800_000_000}
	require.EqualValues(t, 77, numberOf(a.nonce(77)))
	require.Equal(t, unix(1_800_000_000), timeOf(a.nonce(77)))
	require.Greater(t, Action{CreatedAt: 1_800_000_001}.nonce(1), a.nonce(4_000_000))
	require.NotEqual(t, actionGroup(KindPause, common.Address{}), actionGroup(KindUnpause, common.Address{}))
}

// loop is a messenger over two providers, a and b.
func testLoop(t *testing.T, r *Runner, a, b string) *messengerLoop {
	require.NoError(t, r.remote.Load([]RPC{{Provider: "a", Url: a, Active: true}, {Provider: "b", Url: b, Active: true}}))
	v := *r.view
	v.Minter = addr(9)
	return &messengerLoop{Runner: r, ctx: context.Background(), v: &v, items: map[string]*messengerItem{}, wait: map[string]backoff{},
		last: map[common.Address]lastTx{}, messengers: map[common.Address]MessengerInfo{}, queue: map[string]queueEntry{}}
}

func pauseReady(f *fakeNode, set SetData) {
	f.constant(minterABI, "setHash", [32]byte(SetHash(set.set())))
	f.estimate = 300_000
}

// L-15: one provider can't hold a pause back, neither by lying nor by failing, and
// the daily budget doesn't either.
func TestOneProviderCantStopAPause(t *testing.T) {
	for name, down := range map[string]bool{"lying": false, "down": true} {
		t.Run(name, func(t *testing.T) {
			f, url := newFake(t)
			r := testRunner(t, url)
			r.cfg.MessengerMaxCost = big.NewInt(1)
			set := SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
			pauseReady(f, set)
			r.hub.sets[SetHash(set.set())] = set
			other := url
			if down {
				other = "http://127.0.0.1:1"
			}
			l := testLoop(t, r, url, other)
			var mu sync.Mutex
			asked := 0
			j := job{key: "pause", urgent: true,
				needed: func(context.Context, *ethclient.Client) (bool, common.Address, error) {
					mu.Lock()
					defer mu.Unlock()
					asked++
					return down || asked != 1, common.Address{}, nil
				},
				pack: func() ([]byte, error) { return []byte{1, 2, 3, 4}, nil }}
			err := l.tryJob(MessengerInfo{Status: messengerListed}, j)
			require.NoError(t, err)
			require.NotEmpty(t, f.sent, "the pause was sent")
		})
	}
}

// H-4: with the messenger list on BNB emptied, a set member still carries the pause.
func TestMemberCarriesAPause(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	set := SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	pauseReady(f, set)
	r.hub.sets[SetHash(set.set())] = set
	l := testLoop(t, r, url, url)
	f.refuse[r.operator] = "OnlyMessenger"
	j := job{key: "pause", urgent: true,
		needed: func(context.Context, *ethclient.Client) (bool, common.Address, error) {
			return true, common.Address{}, nil
		},
		pack: func() ([]byte, error) { return []byte{1, 2, 3, 4}, nil }}
	require.NoError(t, l.tryJob(MessengerInfo{Status: messengerListed}, j))
	who, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), f.sent[0])
	require.NoError(t, err)
	require.Equal(t, r.hub.Self, who)

	// Any other job stays with the messenger.
	f.sent, j.urgent, j.self, j.key = nil, false, true, "x"
	require.Error(t, l.tryJob(MessengerInfo{Status: messengerListed}, j))
	require.Empty(t, f.sent)
}

// After a theft emptied BNB's list, the messenger notices and starts over.
func TestMessengerNoticesItIsGone(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	me := MessengerInfo{Status: messengerListed}
	for _, c := range []struct {
		listed, want bool
	}{{true, false}, {false, false}, {true, false}, {false, false}, {false, true}} {
		f.constant(minterABI, "isMessenger", c.listed)
		l.listedAt = time.Time{}
		gone, err := l.gone(me)
		require.NoError(t, err)
		require.Equal(t, c.want, gone)
	}
	gone, err := l.gone(me)
	require.NoError(t, err)
	require.False(t, gone, "not every two seconds")
}

// A messenger that just joined takes turns at once, not after the next minute.
func TestNewMessengerCountsAtOnce(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	f.constant(hubABI, "messengerMinBalance", big.NewInt(1))
	l.messengers[addr(7)] = MessengerInfo{Status: messengerListed}
	require.NoError(t, l.refreshBalances())
	require.Equal(t, []common.Address{addr(7)}, l.eligible())
	asked := f.requests
	require.NoError(t, l.refreshBalances())
	require.Equal(t, asked, f.requests, "nothing changed")
	l.messengers[addr(8)] = MessengerInfo{Status: messengerListed}
	l.messengers[addr(9)] = MessengerInfo{Status: messengerPending}
	require.NoError(t, l.refreshBalances())
	require.ElementsMatch(t, []common.Address{addr(7), addr(8)}, l.eligible())
}

// Who carries what: the job list, without a node.
func TestJobs(t *testing.T) {
	_, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	l.v.Active = SetData{Nonce: 3, Signers: []common.Address{r.hub.Self, addr(7)}, Weights: []uint16{5000, 5000}}
	l.v.Paused, l.v.PausedAt = true, uint64(time.Now().Add(-30*time.Minute).Unix()) //nolint:gosec // test
	f2, url2 := newFake(t)
	f2.constant(custodyABI, "capOf", big.NewInt(100))
	c, err := ethclient.Dial(url2)
	require.NoError(t, err)
	r.hub.c = c
	at := func(ago time.Duration) uint64 { return uint64(time.Now().Add(-ago).Unix()) } //nolint:gosec // test
	passed := func(kind uint8, target common.Address, value int64, ago time.Duration) Action {
		return Action{Kind: kind, Target: target, CreatedAt: at(ago), PassedAt: at(ago), Value: big.NewInt(value)}
	}
	s := messengerView{actions: map[uint64]Action{
		1: passed(KindPause, common.Address{}, 0, 49*time.Hour), // too old for BNB
		2: passed(KindPause, common.Address{}, 0, time.Minute),
		3: passed(KindSetCap, assetTarget(0), 200, time.Hour),      // a raise the pause ended
		4: passed(KindSetCap, assetTarget(0), 50, time.Hour),       // lowering always works
		5: passed(KindRemoveMessenger, r.operator, 0, time.Minute), // my own removal
		6: passed(KindRemoveMessenger, addr(20), 0, time.Minute),   // somebody else's
		7: passed(KindUpgradeRemote, addr(21), 0, 15*24*time.Hour), // too old
	}, tokens: map[uint32]TokenRow{}}
	keys := func(me MessengerInfo, alarmed bool) []string {
		// Reading the queue on BNB isn't part of this test.
		for n, a := range s.actions {
			l.queue[l.v.Minter.Hex()+" "+bigU(a.nonce(n)).String()] = queueEntry{readAt: time.Now()}
		}
		jobs, err := l.jobs(me, s, alarmed)
		require.NoError(t, err)
		var out []string
		for _, j := range jobs {
			out = append(out, j.key[len("action "+l.v.Minter.Hex()+" "):])
		}
		return out
	}
	require.Equal(t, []string{"2"}, keys(MessengerInfo{}, false), "no messenger: only the pause")
	require.Equal(t, []string{"2", "5"}, keys(MessengerInfo{Status: messengerLeaving}, false), "L-8: and its own removal")
	l.cfg.Messenger = true
	require.Equal(t, []string{"2"}, keys(MessengerInfo{Status: messengerListed}, true), "an alarm stops everything else")
	require.Equal(t, []string{"2", "4", "5", "6"}, keys(MessengerInfo{Status: messengerListed}, false))

	// Without another messenger a member acts at once, otherwise it lets them go first.
	jobs, err := l.jobs(MessengerInfo{}, s, false)
	require.NoError(t, err)
	require.False(t, time.Now().Before(jobs[0].since))
	l.messengers[addr(8)] = MessengerInfo{Status: messengerListed}
	jobs, err = l.jobs(MessengerInfo{}, s, false)
	require.NoError(t, err)
	wait := jobs[0].since.Sub(unix(s.actions[2].PassedAt))
	require.GreaterOrEqual(t, wait, l.cfg.Turn)
	require.LessOrEqual(t, wait, 4*l.cfg.Turn)
}

// A queued set is applied after its wait, but only one SteemVM made.
func TestApplySetJob(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	f.constant(setsABI, "getSet", SetData{})
	r.hub.sets[common.Hash{1}] = SetData{Nonce: 2}
	past, soon := uint64(time.Now().Add(-time.Minute).Unix()), uint64(time.Now().Add(time.Minute).Unix()) //nolint:gosec // test
	j, err := l.applySetJob(nextSet{Hash: [32]byte{1}, Nonce: 2, ReadyAt: past})
	require.NoError(t, err)
	require.NotNil(t, j)
	j, err = l.applySetJob(nextSet{Hash: [32]byte{1}, Nonce: 2, ReadyAt: soon})
	require.NoError(t, err)
	require.Nil(t, j)
	j, err = l.applySetJob(nextSet{Hash: [32]byte{7}, Nonce: 2, ReadyAt: past})
	require.NoError(t, err)
	require.Nil(t, j)
}

// The snapshot's tuple has to match the contract field by field.
func TestReadRemote(t *testing.T) {
	f, url := newFake(t)
	c, err := ethclient.Dial(url)
	require.NoError(t, err)
	want := minterSnapshot{SetNonce: 4, SetBlock: 90, SetCarrier: addr(1), SetHash: [32]byte{4},
		NextSet: nextSet{Hash: [32]byte{5}, Nonce: 5, ReadyAt: 77, Carrier: addr(2), Level: 3}, Paused: true, PausedAt: 66, LastPause: big.NewInt(1 << 40),
		NextUpgrade: minterUpgrade{big.NewInt(1<<41 | 3), addr(3), 88, addr(4)}, Assets: []assetState{{1, addr(5), big.NewInt(6)}},
		Returned: []Return{ret(1, 9)}, Deliveries: []Delivery{{big.NewInt(3), 1, addr(6), addr(7), 8, big.NewInt(9)}}}
	f.constant(minterABI, "snapshot", want)
	s, err := readRemote(context.Background(), c, addr(9), cursors{}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 100, s.Finalized)
	require.Equal(t, want.NextSet, s.Next)
	require.EqualValues(t, 1<<40, s.LastPause)
	require.Equal(t, nextUpgrade{Nonce: 1<<41 | 3, Target: addr(3), Code: addr(4), ReadyAt: 88}, s.Upgrade)
	require.True(t, s.Paused)
	a := &agreed{States: []*remoteState{s, s}}
	require.Equal(t, common.Hash{4}, a.view().SetHash)
	other := *s
	other.Paused = false
	require.Nil(t, (&agreed{States: []*remoteState{s, &other}}).view())
}

// Validators vote only for code this release knows, unless they insist. A vote for
// the code in use stops an upgrade.
func TestCheckCode(t *testing.T) {
	f, url := newFake(t)
	hub := testRunner(t, url).hub
	cfg := Config{RPCs: []RPC{{Provider: "a", Url: url, Active: true}, {Provider: "b", Url: url + "/", Active: true}}, RPCChainID: 56}
	p := part{name: "minter", addr: addr(9), remote: true}
	check := func(code common.Address, unpublished bool) error {
		return checkCode(context.Background(), cfg, hub, p, code, unpublished, io.Discard)
	}
	require.ErrorContains(t, check(addr(7), false), "can't check", "not a proxy")
	f.constant(proxyABI, "currentCode", addr(5))
	f.constant(proxyABI, "acceptsCode", false)
	require.NoError(t, check(addr(5), false), "cancelling")
	require.ErrorContains(t, check(addr(7), true), "take the code at")
	f.constant(proxyABI, "acceptsCode", true)
	f.code = true
	require.ErrorContains(t, check(addr(7), false), "Update the oracle first")
	require.NoError(t, check(addr(7), true))
	b, err := hub.c.CodeAt(context.Background(), addr(7), nil)
	require.NoError(t, err)
	old := publishedCode["minter"]
	publishedCode["minter"] = sha256.Sum256(b)
	defer func() { publishedCode["minter"] = old }()
	require.NoError(t, check(addr(7), false))

	require.Len(t, publishedCode, 9)
	for name, h := range publishedCode {
		require.NotEqual(t, common.Hash{}, h, name)
	}
}

// New code waiting on BNB is fine only if SteemVM's validators passed exactly that vote.
func TestStrangeUpgrade(t *testing.T) {
	a := Action{Kind: KindUpgradeRemote, Target: addr(1), CreatedAt: 1_800_000_000, PassedAt: 1_800_000_050, Value: new(big.Int).SetBytes(addr(2).Bytes())}
	b := &bnbView{Upgrade: nextUpgrade{Nonce: a.nonce(5), Target: addr(1), Code: addr(2), ReadyAt: 1_800_200_000}}
	is := func(vote Action) bool {
		s, err := strangeUpgrade(b, func(n uint64) (Action, error) {
			require.EqualValues(t, 5, n)
			return vote, nil
		})
		require.NoError(t, err)
		return s
	}
	require.False(t, is(a))
	for name, change := range map[string]func(*Action){
		"not passed":     func(x *Action) { x.PassedAt = 0 },
		"other contract": func(x *Action) { x.Target = addr(3) },
		"other code":     func(x *Action) { x.Value = new(big.Int).SetBytes(addr(3).Bytes()) },
		"other vote":     func(x *Action) { x.Kind = KindSetCap },
		"other time":     func(x *Action) { x.CreatedAt++ },
	} {
		x := a
		change(&x)
		require.True(t, is(x), name)
	}
	_, err := strangeUpgrade(b, func(uint64) (Action, error) { return Action{}, errors.New("node down") })
	require.Error(t, err)
	b.Upgrade = nextUpgrade{}
	s, err := strangeUpgrade(b, nil)
	require.NoError(t, err)
	require.False(t, s, "nothing waits")
}

func TestLimitsAndPrices(t *testing.T) {
	v, err := ParseLimitOf("none", 6)
	require.NoError(t, err)
	require.Equal(t, "none", LimitOf(v, 6))
	v, err = ParseLimitOf("2.5", 6)
	require.NoError(t, err)
	require.Equal(t, "2.5", LimitOf(v, 6))

	v, err = feedValue("STEEM/USD_External")
	require.NoError(t, err)
	require.Equal(t, "STEEM/USD_External", feedName(common.BigToHash(v)))
	v, err = feedValue("none")
	require.NoError(t, err)
	require.Equal(t, "none", feedName(common.BigToHash(v)))
	_, err = feedValue("a name that is longer than thirty-two bytes")
	require.Error(t, err)

	args, on := withoutFlag([]string{"7", "--unpublished"}, "--unpublished")
	require.True(t, on)
	require.Equal(t, []string{"7"}, args)
}

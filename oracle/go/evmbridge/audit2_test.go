package evmbridge

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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

// The second internal audit (contracts/evm-bridge/audits/2026-12-24-internal): its
// proofs for the oracle, turned around. Each test fails if the problem comes back.

// loud keeps what the oracle tells its operator.
type loud struct {
	mu   sync.Mutex
	errs []string
}

func (l *loud) Info(string, ...any) {}
func (l *loud) Error(m string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, m+" "+fmt.Sprint(kv...))
}

// hooked answers some JSON-RPC methods itself and passes the rest to a fakeNode.
type hooked struct {
	*fakeNode
	hook func(q rpcRequest) (result any, rpcErr string, mine bool)
	pre  func()
}

func (h *hooked) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.pre != nil {
		h.pre()
	}
	b := new(bytes.Buffer)
	_, _ = b.ReadFrom(r.Body)
	var one rpcRequest
	if json.Unmarshal(b.Bytes(), &one) == nil && h.hook != nil {
		h.fakeNode.mu.Lock()
		res, e, mine := h.hook(one)
		h.fakeNode.mu.Unlock()
		if mine {
			m := map[string]any{"jsonrpc": "2.0", "id": one.ID, "result": res}
			if e != "" {
				delete(m, "result")
				m["error"] = map[string]any{"code": -32000, "message": e}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m)
			return
		}
	}
	r.Body = http.NoBody
	r2 := httptest.NewRequest(http.MethodPost, "/", b)
	h.fakeNode.ServeHTTP(w, r2)
}

func newHooked(t *testing.T) (*hooked, string) {
	f, _ := newFake(t)
	h := &hooked{fakeNode: f}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv.URL
}

// loadOrdered gives the validator's first, second, … provider the given addresses.
func loadOrdered(t *testing.T, r *Remote, urls ...string) {
	names := []string{"bnbchain", "publicnode", "drpc", "sentio", "ankr", "nodereal"}[:len(urls)]
	var list []RPC
	for _, n := range names {
		list = append(list, RPC{Provider: n, Url: "http://127.0.0.1:1", Active: true})
	}
	require.NoError(t, r.Load(list))
	at := map[string]string{}
	for i, n := range r.Names() {
		at[n] = urls[i]
	}
	for i := range list {
		list[i].Url = at[list[i].Provider]
	}
	require.NoError(t, r.Load(list))
}

func emptySnapshot() minterSnapshot {
	return minterSnapshot{SetNonce: 1, SetBlock: 1, SetHash: [32]byte{1}, LastPause: new(big.Int), NextUpgrade: minterUpgrade{Nonce: new(big.Int)},
		Assets: []assetState{{0, addr(50), new(big.Int)}}}
}

// robbed is BNB after a theft: a foreign validator set, a delivery nobody asked for,
// and a million more tokens than are locked. It also has a normal return.
func robbed() minterSnapshot {
	s := emptySnapshot()
	s.SetNonce, s.SetHash = 2, [32]byte{0xee}
	loot := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e18))
	s.Assets[0].Amount = loot
	s.Deliveries = []Delivery{{big.NewInt(999), 0, addr(66), addr(67), 50, loot}}
	s.Returned = []Return{ret(1, 9)}
	return s
}

func paged(f *fakeNode, s minterSnapshot) {
	f.view(minterABI, "snapshot", func(in []any) []any {
		x := s
		if from := in[0].(*big.Int).Uint64(); from > uint64(len(s.Returned)) {
			x.Returned = nil
		}
		if from := in[1].(*big.Int).Uint64(); from >= uint64(len(s.Deliveries)) {
			x.Deliveries = nil
		}
		return []any{x}
	})
}

// svmSide is SteemVM's view: set 1 is known, nothing was requested, nothing is locked.
func svmSide(t *testing.T, r *Runner, f *fakeNode) {
	r.view.Minter, r.hub.Custody, r.hub.Sets, r.hub.Tokens = addr(9), addr(10), addr(11), addr(12)
	r.hub.sets[common.Hash{1}] = SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	r.view.ActiveHash = common.Hash{1}
	r.view.Active = r.hub.sets[common.Hash{1}]
	r.tokens = map[uint32]TokenRow{0: {Info: Token{ChainId: 81630, Symbol: "STEEM", Decimals: 18}, RemoteToken: addr(50), Listed: true, Open: true}}
	f.constant(custodyABI, "locked", new(big.Int))
	f.constant(setsABI, "getSet", SetData{})
	f.view(hubABI, "withdrawal", func([]any) []any {
		return []any{Withdrawal{Amount: new(big.Int), BridgeFee: new(big.Int), Fee: new(big.Int)}}
	})
}

// bomb serves a JSON answer that is tiny on the wire and huge once unpacked.
func bomb(t *testing.T, size int) (string, *int) {
	var z bytes.Buffer
	g, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
	_, _ = g.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x`))
	zeros := bytes.Repeat([]byte("0"), 1<<20)
	for range size >> 20 {
		_, _ = g.Write(zeros)
	}
	_, _ = g.Write([]byte(`"}`))
	_ = g.Close()
	wire := z.Len()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(z.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &wire
}

// honest is a BNB node with one account state: it mines a transaction only with the
// right nonce and enough money for it.
func honestBNB(t *testing.T, set SetData) (*hooked, string, func() int) {
	h, url := newHooked(t)
	pauseReady(h.fakeNode, set)
	h.balance = big.NewInt(1e16) // 0.01 BNB, twice what a messenger needs
	mined := map[common.Hash]bool{}
	h.hook = func(q rpcRequest) (any, string, bool) {
		switch q.Method {
		case "eth_sendRawTransaction":
			var b hexutil.Bytes
			_ = json.Unmarshal(q.Params[0], &b)
			tx := new(types.Transaction)
			_ = tx.UnmarshalBinary(b)
			if tx.Cost().Cmp(h.balance) > 0 {
				return nil, "insufficient funds for gas * price + value", true
			}
			if tx.Nonce() == 1 {
				mined[tx.Hash()] = true
			}
			return tx.Hash(), "", true // with a nonce from the future it just waits
		case "eth_getTransactionReceipt":
			var x common.Hash
			_ = json.Unmarshal(q.Params[0], &x)
			if !mined[x] {
				return nil, "", true
			}
		}
		return nil, "", false
	}
	return h, url, func() int { h.mu.Lock(); defer h.mu.Unlock(); return len(mined) }
}

// screen shows what a terminal would: carriage return, cursor up, clear line.
func screen(s string) string {
	lines, row, col := []string{""}, 0, 0
	put := func(c byte) {
		for len(lines[row]) <= col {
			lines[row] += " "
		}
		b := []byte(lines[row])
		b[col] = c
		lines[row] = string(b)
		col++
	}
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\n':
			row, col = row+1, 0
			if row == len(lines) {
				lines = append(lines, "")
			}
		case s[i] == '\r':
			col = 0
		case strings.HasPrefix(s[i:], "\x1b[2K"):
			lines[row] = ""
			i += 3
		case strings.HasPrefix(s[i:], "\x1b[A"):
			row = max(0, row-1)
			i += 2
		case strings.HasPrefix(s[i:], "\x1b[8m"): // hidden from here on
			return strings.Join(lines, "\n")
		default:
			put(s[i])
		}
	}
	return strings.Join(lines, "\n")
}

func ago(d time.Duration) uint64 { return uint64(time.Now().Add(-d).Unix()) } //nolint:gosec // test

// H-9: one provider that's stuck, behind, or refuses everything doesn't switch the alarm
// off, and doesn't stop returns from being confirmed.
func TestOneProviderCantBlindTheOracle(t *testing.T) {
	refusing := func(q rpcRequest) (any, string, bool) { return nil, "execution reverted", q.Method == "eth_call" }
	for name, bad := range map[string]func(h *hooked){
		"none":     func(h *hooked) { paged(h.fakeNode, robbed()) },
		"behind":   func(h *hooked) { paged(h.fakeNode, emptySnapshot()) },
		"stuck":    func(h *hooked) { paged(h.fakeNode, emptySnapshot()); h.age = time.Hour },
		"refusing": func(h *hooked) { h.hook = refusing },
	} {
		t.Run(name, func(t *testing.T) {
			f, url := newFake(t)
			r := testRunner(t, url)
			svmSide(t, r, f)
			h, urlA := newHooked(t)
			bad(h)
			b, urlB := newFake(t)
			paged(b, robbed())
			c, urlC := newFake(t)
			paged(c, robbed())
			loadOrdered(t, r.remote, urlA, urlB, urlC)
			for range readings {
				require.Empty(t, r.store.alarm())
				require.NoError(t, r.readBNB(context.Background()))
				if name == "none" {
					require.Zero(t, c.requests, "two that agree are enough")
				}
			}
			require.NotEmpty(t, r.store.alarm())

			// A return is taken in too, on a bridge that wasn't robbed.
			require.NoError(t, r.store.update(func(s *savedState) { s.Alarm = "" }))
			good := emptySnapshot()
			good.Returned = []Return{ret(1, 9)}
			paged(b, good)
			paged(c, good)
			if name == "none" {
				paged(h.fakeNode, good)
			}
			r.tracks = nil
			require.NoError(t, r.readBNB(context.Background()))
			require.Len(t, r.trackFor(addr(9)).returns, 1)
		})
	}
}

// H-9: while nobody agrees, the operator hears about it.
func TestDisagreementIsLogged(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	log := &loud{}
	r.log = log
	a, urlA := newFake(t)
	paged(a, robbed())
	b, urlB := newFake(t)
	paged(b, emptySnapshot())
	loadOrdered(t, r.remote, urlA, urlB)
	require.NoError(t, r.readBNB(context.Background()))
	require.Empty(t, log.errs, "not at once")
	r.agreedAt = time.Now().Add(-2 * time.Minute)
	require.NoError(t, r.readBNB(context.Background()))
	require.Len(t, log.errs, 1)
	require.Contains(t, log.errs[0], "couldn't notice a theft")
}

// H-8: payouts that never get a receipt neither hold up the loop that watches BNB nor
// are they tried for ever, and their recipient is left alone after three.
func TestPayoutsWithoutAReceipt(t *testing.T) {
	h, url := newHooked(t)
	r := testRunner(t, url)
	svmSide(t, r, h.fakeNode)
	h.estimate = 200_000
	mined := false
	h.hook = func(q rpcRequest) (any, string, bool) {
		if q.Method == "eth_getTransactionCount" && mined {
			return "0x2", "", string(q.Params[1]) == `"latest"`
		}
		return nil, "", q.Method == "eth_getTransactionReceipt"
	}
	mined = true
	start := time.Now()
	require.ErrorIs(t, r.hub.PayOut(context.Background(), addr(9), 1), errNoResult)
	require.Less(t, time.Since(start), 15*time.Second, "it doesn't wait the full 45 seconds")

	// The rest without waiting: every payout ends like that.
	r.shareView(r.view, nil)
	h.view(hubABI, "returnState", func([]any) []any {
		return []any{ReturnState{To: addr(3), FinalizedAt: 1, FinalizedBy: r.hub.Self, Amount: big.NewInt(1e18)}}
	})
	l := newPayLoop(context.Background(), r)
	l.bad[addr(3)] = maxTries
	for n := range uint64(50) {
		r.expectPayouts(addr(9), n+1)
	}
	h.sent = nil
	require.NoError(t, l.pass())
	require.Empty(t, h.sent, "SteemVM lost three payouts to that address already")
	require.Len(t, l.retry, 50)
	require.Len(t, r.unpaid[addr(9)], 50, "they aren't forgotten")
	for n := range uint64(50) {
		require.True(t, r.settledReturn(addr(9), n+1), "nothing is left to confirm")
	}
}

// H-8: any number of returns that can't be paid doesn't keep an honest one behind them
// from being paid, and those to a system account aren't even tried.
func TestHopelessReturnsDontBlockOthers(t *testing.T) {
	const poison = 2*manyOpen + 50
	for _, system := range []bool{true, false} {
		h, url := newHooked(t)
		r := testRunner(t, url)
		svmSide(t, r, h.fakeNode)
		r.shareView(r.view, nil)
		if system {
			r.cfg.Unpayable = func(a common.Address) bool { return a == addr(3) }
		}
		h.estimate = 200_000
		h.view(hubABI, "returnState", func(in []any) []any {
			to := addr(3)
			if in[1].(*big.Int).Uint64() > poison {
				to = addr(4)
			}
			return []any{ReturnState{Asset: AssetSBD, To: to, FinalizedAt: 1, FinalizedBy: r.hub.Self, Amount: big.NewInt(1e17)}}
		})
		tried, paid := 0, false
		h.hook = func(q rpcRequest) (any, string, bool) {
			if q.Method != "eth_estimateGas" {
				return nil, "", false
			}
			var c struct{ Data, Input hexutil.Bytes }
			_ = json.Unmarshal(q.Params[0], &c)
			in, err := hubABI.Methods["payOut"].Inputs.Unpack(append(c.Data, c.Input...)[4:])
			if err != nil {
				return nil, "", false
			}
			if in[1].(*big.Int).Uint64() <= poison {
				tried++
				return nil, "execution reverted", true
			}
			paid = true
			return nil, "", false
		}
		for n := range uint64(poison + 1) {
			r.expectPayouts(addr(9), n+1)
		}
		l := newPayLoop(context.Background(), r)
		passes := 0
		for !paid && passes < 1000 {
			passes++
			_ = l.pass()
		}
		require.True(t, paid)
		require.NotContains(t, r.unpaid[addr(9)], uint64(poison+1))
		if system {
			require.Zero(t, tried)
			require.LessOrEqual(t, passes, 3)
		} else {
			require.LessOrEqual(t, tried, maxTries*poison)
		}
		l.page = 0
	}
}

// L-33 and SPEC 7: the alarm doesn't wait for payouts, which no longer run in that loop,
// and nothing but pauses and validator sets touches the reserve.
func TestReserveIsKept(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	ctx := context.Background()
	f.constant(hubABI, "returnState", ReturnState{Amount: new(big.Int)})
	f.estimate, f.balance = 200_000, new(big.Int).Sub(bridgeKeyReserve, big.NewInt(1))
	r.tokens = map[uint32]TokenRow{0: {}}
	tr := newTrack()
	tr.returns[1] = ret(1, 1)
	r.tracks = []*track{tr}
	r.expectPayouts(tr.minter, 1)
	require.ErrorIs(t, r.confirmReturns(ctx), errReserve)
	require.ErrorIs(t, r.hub.PayOut(ctx, addr(9), 1), errReserve)
	require.ErrorIs(t, r.hub.Send(ctx, &feesABI, addr(8), "reportFee", big.NewInt(1)), errReserve)
	require.Empty(t, f.sent)
	require.NoError(t, SignAction(ctx, r.hub, r.cfg.BridgeKey, r.view.Domain, 1, Action{Kind: KindPause, Value: new(big.Int)}))
	require.Len(t, f.sent, 1)
	require.GreaterOrEqual(t, f.sent[0].Gas(), uint64(1_500_000), "L-21: the last signature also ends every raise")
}

// Between two duties the oracle looks at BNB again if it's time.
func TestDutiesDontHoldTheAlarmUp(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	r.cfg.Interval, r.cfg.RemoteInterval = time.Millisecond, time.Millisecond
	self := r.view.Active
	h1 := SetHash(self.set())
	r.hub.sets[h1] = self
	for m, v := range map[string]any{"paused": false, "retired": false, "minter": addr(9), "pausedAt": uint64(0)} {
		f.constant(hubABI, m, v)
	}
	f.constant(setsABI, "activeHash", [32]byte(h1))
	f.constant(setsABI, "pendingHash", [32]byte{})
	f.constant(setsABI, "keyOf", r.hub.Self)
	f.constant(custodyABI, "lastId", new(big.Int))
	f.constant(tokensABI, "listed", []listedToken{})
	for _, m := range []string{"count", "pauseNonce", "lifted"} {
		f.constant(votesABI, m, new(big.Int))
	}
	b, urlB := newFake(t)
	paged(b, robbed())
	loadOrdered(t, r.remote, urlB, urlB+"/")
	at := time.Time{}
	require.NoError(t, r.pass(context.Background(), &at))
	require.Contains(t, r.suspects, "set "+common.Hash{0xee}.Hex())
	require.GreaterOrEqual(t, r.suspects["set "+common.Hash{0xee}.Hex()].times, 2, "more than one look in one pass")
}

// M-21: whoever stole a bridge key can empty it, and takes everything sent there. The
// operator address then hands the bridge key's vote in.
func TestEmptiedBridgeKeyStillVotes(t *testing.T) {
	h, url := newHooked(t)
	r := testRunner(t, url)
	svmSide(t, r, h.fakeNode)
	h.estimate = 200_000
	h.constant(votesABI, "count", big.NewInt(1))
	h.hook = func(q rpcRequest) (any, string, bool) {
		var a common.Address
		if q.Method == "eth_getBalance" {
			_ = json.Unmarshal(q.Params[0], &a)
		}
		return "0x0", "", a == r.hub.Self
	}
	r.openActions[1] = Action{Kind: KindPause, CreatedAt: ago(time.Minute), Value: new(big.Int)}
	require.NoError(t, r.store.update(func(s *savedState) { s.Alarm = "x" }))
	require.NoError(t, r.votePause(context.Background()))
	require.Len(t, h.sent, 1)
	tx := h.sent[0]
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), tx)
	require.NoError(t, err)
	require.Equal(t, r.operator, from)
	require.Zero(t, tx.Value().Sign())
	in, err := hubABI.Methods["signAction"].Inputs.Unpack(tx.Data()[4:])
	require.NoError(t, err)
	require.Equal(t, hubABI.Methods["signAction"].ID, tx.Data()[:4])
	sig := *abi.ConvertType(in[1], new(Sig)).(*Sig)
	raw := append(append(sig.R[:], sig.S[:]...), sig.V-27)
	key, err := crypto.SigToPub(Digest(r.view.Domain, r.openActions[1].hash(1)).Bytes(), raw)
	require.NoError(t, err)
	require.Equal(t, r.hub.Self, crypto.PubkeyToAddress(*key), "the vote is the bridge key's")
}

// L-32: an alarmed oracle also signs a pause that has passed, until it's on BNB: the
// weights there may be others.
func TestAlarmedOracleAddsItsSignature(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	p := Action{Kind: KindPause, CreatedAt: ago(time.Hour), PassedAt: ago(time.Hour), Value: new(big.Int)}
	r.view.Active = SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{2500}}
	r.view.Paused, r.view.PauseNonce = true, p.nonce(5)
	r.openActions[5] = p
	set := common.Hash{8}
	r.hub.sets[set] = SetData{Nonce: 2}
	r.shareBNB(r.view.Minter, &bnbView{SetHash: set}) // BNB still runs
	f.estimate = 100_000
	for range 3 {
		require.NoError(t, r.votePause(context.Background()))
	}
	require.Len(t, f.sent, 1, "once")
	p.Carried = true
	r.openActions[5], r.done = p, map[string]common.Hash{}
	r.shareBNB(r.view.Minter, &bnbView{SetHash: set, Paused: true, LastPause: p.nonce(5)})
	require.NoError(t, r.votePause(context.Background()))
	require.Len(t, f.sent, 1, "both sides stand still")
}

// M-22: a provider's answer can't fill the memory.
func TestAnswersAreLimited(t *testing.T) {
	_, good := newFake(t)
	r := NewRemote(56, addr(1))
	url, wire := bomb(t, 256<<20)
	require.Less(t, *wire, 1<<20)
	loadOrdered(t, r, url, good, good+"/")
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := r.GasPrice(context.Background())
	require.NoError(t, err)
	_, err = r.Balance(context.Background(), addr(1))
	require.NoError(t, err)
	runtime.ReadMemStats(&after)
	require.Less(t, after.Sys-min(after.Sys, before.Sys), uint64(100<<20))

	// A provider whose answer makes the code panic is one that failed.
	_, err = onTwoOrOne(context.Background(), r, true, func(context.Context, *ethclient.Client) (int, error) { panic("odd answer") })
	require.ErrorContains(t, err, "odd answer")
}

// L-37: one provider can't hold a pause back with a wrong nonce, price, gas or refusal.
func TestOneProviderCantHoldAPauseBack(t *testing.T) {
	for name, lie := range map[string]func(q rpcRequest) (any, string, bool){
		"nothing":   func(rpcRequest) (any, string, bool) { return nil, "", false },
		"nonce":     func(q rpcRequest) (any, string, bool) { return "0xf4240", "", q.Method == "eth_getTransactionCount" },
		"gas price": func(q rpcRequest) (any, string, bool) { return "0x38d7ea4c68000", "", q.Method == "eth_gasPrice" },
		"gas":       func(q rpcRequest) (any, string, bool) { return "0xffffffffffff", "", q.Method == "eth_estimateGas" },
		"refusal": func(q rpcRequest) (any, string, bool) {
			return nil, "execution reverted", q.Method == "eth_estimateGas" || q.Method == "eth_sendRawTransaction"
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, svm := newFake(t)
			r := testRunner(t, svm)
			r.cfg.Turn = 6 * time.Second
			set := SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
			r.hub.sets[SetHash(set.set())] = set
			l := testLoop(t, r, svm, svm+"/")
			_, urlGood, mined := honestBNB(t, set)
			_, urlGood2, mined2 := honestBNB(t, set)
			liar, urlLiar := newHooked(t)
			pauseReady(liar.fakeNode, set)
			liar.balance = big.NewInt(1e16)
			liar.hook = func(q rpcRequest) (any, string, bool) {
				if q.Method == "eth_getTransactionReceipt" {
					return nil, "", true
				}
				return lie(q)
			}
			loadOrdered(t, l.remote, urlLiar, urlGood, urlGood2)
			j := job{key: "pause", urgent: true,
				needed: func(context.Context, *ethclient.Client) (bool, common.Address, error) {
					return true, common.Address{}, nil
				},
				pack: func() ([]byte, error) { return []byte{1, 2, 3, 4}, nil }}
			require.NoError(t, l.tryJob(MessengerInfo{Status: messengerListed}, j))
			require.Positive(t, mined()+mined2())
		})
	}
}

// M-23: an alarm the operator has cleared stays cleared, over restarts too, until
// something new happens.
func TestClearedAlarmStaysCleared(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	x := robbed()
	x.SetNonce, x.SetHash = 1, [32]byte{1} // the validator set is ours again
	x.Returned, x.Paused = nil, true
	r.view.Paused, r.view.PauseNonce, x.LastPause = true, 5, big.NewInt(5)
	b, urlB := newFake(t)
	paged(b, x)
	loadOrdered(t, r.remote, urlB, urlB+"/")
	ctx := context.Background()
	dir := filepath.Dir(r.store.path)
	read := func(times int) {
		for range times {
			require.NoError(t, r.readBNB(ctx))
		}
	}
	read(readings)
	require.NotEmpty(t, r.store.alarm())
	read(1) // during the alarm everything that's wrong is written down
	was, err := ClearAlarm(dir, addr(1))
	require.NoError(t, err)
	require.Len(t, was, 2, "the delivery and the missing backing")
	require.Empty(t, r.store.alarmNow(), "the running oracle goes on")
	for range 3 {
		read(2 * readings)
		require.NoError(t, r.confirmDeliveries(ctx))
		require.NoError(t, r.save(ctx))
		require.Empty(t, r.store.alarm())
		st, err := openStore(dir, addr(1))
		require.NoError(t, err)
		r.store, r.tracks, r.suspects = st, nil, suspicions{} // a restart
	}

	x.Assets[0].Amount = new(big.Int).Add(x.Assets[0].Amount, big.NewInt(1))
	paged(b, x)
	read(readings)
	require.Contains(t, r.store.alarm(), "more STEEM was minted", "one unit more is missing")
	_, err = ClearAlarm(dir, addr(1))
	require.NoError(t, err)
	require.Empty(t, r.store.alarmNow())
	x.Deliveries = append(x.Deliveries, Delivery{big.NewInt(1000), 0, addr(66), addr(67), 51, big.NewInt(1)})
	paged(b, x)
	read(readings)
	require.Contains(t, r.store.alarm(), "transfer 1000", "or another delivery nobody asked for")
}

// M-23, M-24: stolen keys can be replaced during an alarm, as long as the bridge is
// paused: the new key is registered, and the set with it is signed with the old one.
func TestKeysAreReplacedDuringAnAlarm(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	f.estimate = 200_000
	oldKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	oldSelf := crypto.PubkeyToAddress(oldKey.PublicKey)
	oldHub := testRunner(t, url).hub
	oldHub.key, oldHub.Self, oldHub.Addr = oldKey, oldSelf, r.hub.Addr
	next := SetData{Nonce: 2, Height: 90, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}, Operators: []common.Address{r.operator}}
	now := SetData{Nonce: 1, Signers: []common.Address{oldSelf}, Weights: []uint16{TotalWeight}, Operators: []common.Address{r.operator}}
	h1, h2 := SetHash(now.set()), SetHash(next.set())
	r.hub.sets[h1], r.hub.sets[h2] = now, next
	paused := true
	f.view(hubABI, "paused", func([]any) []any { return []any{paused} })
	for m, v := range map[string]any{"retired": false, "minter": addr(9), "pausedAt": ago(time.Minute)} {
		f.constant(hubABI, m, v)
	}
	f.constant(setsABI, "activeHash", [32]byte(h1))
	f.constant(setsABI, "pendingHash", [32]byte(h2))
	f.constant(setsABI, "getSet", next)
	f.constant(custodyABI, "lastId", new(big.Int))
	f.constant(tokensABI, "listed", []listedToken{})
	f.constant(setsABI, "stakesNow", []common.Address{r.operator}, []*big.Int{big.NewInt(1e18)})
	f.constant(setsABI, "keyOf", r.hub.Self)
	for _, m := range []string{"count", "pauseNonce", "lifted"} {
		f.constant(votesABI, m, new(big.Int))
	}
	require.NoError(t, r.store.update(func(s *savedState) { s.Alarm = "x" }))
	at := time.Now().Add(time.Hour)
	ctx := context.Background()

	require.NoError(t, r.pass(ctx, &at))
	require.Empty(t, f.sent, "without the old key it can't sign for the old set")
	r.old = oldHub
	require.NoError(t, r.pass(ctx, &at))
	require.Len(t, f.sent, 1)
	who, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), f.sent[0])
	require.NoError(t, err)
	require.Equal(t, oldSelf, who)
	in, err := hubABI.Methods["signSet"].Inputs.Unpack(f.sent[0].Data()[4:])
	require.NoError(t, err)
	raw, _ := json.Marshal(in[1])
	var sig Sig
	require.NoError(t, json.Unmarshal(raw, &sig))
	_, weight := collectSigs(now, Digest(r.view.Domain, HashSet(next.set())), []common.Address{oldSelf}, []Sig{sig}, Threshold)
	require.Equal(t, TotalWeight, int(weight))

	f.sent = nil
	f.constant(setsABI, "keyOf", addr(77))
	f.constant(setsABI, "keyNonce", big.NewInt(1))
	require.NoError(t, r.pass(ctx, &at))
	require.Len(t, f.sent, 1)
	require.Equal(t, setsABI.Methods["registerBridgeKey"].ID, f.sent[0].Data()[:4])
	who, _ = types.Sender(types.LatestSignerForChainID(big.NewInt(56)), f.sent[0])
	require.Equal(t, r.hub.Self, who, "only ever the new one")

	f.sent, paused = nil, false
	require.NoError(t, r.store.update(func(s *savedState) { s.Alarm = "x" }))
	r.retry["pause"] = backoff{until: time.Now().Add(time.Hour)}
	require.NoError(t, r.pass(ctx, &at))
	require.Empty(t, f.sent, "but not before it's paused")
}

// M-24: changing the key keeps the one that's still in the set.
func TestNewBridgeKey(t *testing.T) {
	dir := t.TempDir()
	k1, _, err := BridgeKey("", dir)
	require.NoError(t, err)
	old, err := PreviousBridgeKey("", dir)
	require.NoError(t, err)
	require.Nil(t, old)
	a2, err := NewBridgeKey(dir, false)
	require.NoError(t, err)
	k2, made, err := BridgeKey("", dir)
	require.NoError(t, err)
	require.False(t, made)
	require.Equal(t, a2, crypto.PubkeyToAddress(k2.PublicKey))
	old, err = PreviousBridgeKey("", dir)
	require.NoError(t, err)
	require.True(t, old.Equal(k1))
	_, err = NewBridgeKey(dir, true)
	require.NoError(t, err)
	old, _ = PreviousBridgeKey("", dir)
	require.True(t, old.Equal(k1), "still the first one")
	_, err = PreviousBridgeKey("0xsecretish", dir)
	require.ErrorContains(t, err, "ORACLE_BRIDGE_KEY_OLD")
	require.NotContains(t, err.Error(), "secretish")

	// L-43: a damaged file is never replaced silently, and none is left half written.
	require.NoError(t, os.WriteFile(filepath.Join(dir, keyFile), nil, 0o600))
	_, _, err = BridgeKey("", dir)
	require.ErrorContains(t, err, "doesn't hold a valid")
	left, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	require.Empty(t, left)
}

// M-25: names in votes can't change what the operator sees, and approving asks first.
func TestVotesShowWhatTheyAre(t *testing.T) {
	f, url := newFake(t)
	h := testRunner(t, url).hub
	h.Votes, h.Rpcs = addr(20), addr(21)
	evil := RPC{Provider: "x\n", Url: "https://evil.example/\r\x1b[2K   1  set-min-usd $5" + strings.Repeat(" ", 45) + "weight  6100  open\x1b[8m"}
	f.constant(rpcsABI, "get", evil)
	f.constant(votesABI, "action", Action{Kind: KindAddRPC, CreatedAt: ago(0), Value: big.NewInt(7)})
	f.constant(hubABI, "signaturesOf", []common.Address{}, []Sig{}, uint64(0))
	var out bytes.Buffer
	require.NoError(t, listActions(context.Background(), h, &View{Actions: 1}, false, &out))
	require.Contains(t, screen(out.String()), "add-rpc x")
	require.Contains(t, screen(out.String()), "evil.example")
	require.Equal(t, 1, strings.Count(out.String(), "\n"))
	for _, c := range strings.TrimSpace(out.String()) {
		require.True(t, c >= ' ' && c <= '~', "%q", c)
	}
	h.infos[3] = Token{Symbol: "\r\x1b[2Kpause\x1b[8m", Name: "x", Cap: big.NewInt(1), DailyLimit: big.NewInt(1), MinAmount: big.NewInt(1)}
	require.Contains(t, screen(describe(context.Background(), h, Action{Kind: KindAddToken, Target: assetTarget(3)})), "add-token")

	require.True(t, confirmed(strings.NewReader("yes\n"), io.Discard, ""))
	require.False(t, confirmed(strings.NewReader("\n"), io.Discard, ""))
	require.False(t, confirmed(nil, io.Discard, ""), "nobody there to ask")
}

// M-26: one provider isn't its own second witness, however often it repeats itself.
func TestOneProviderIsOneWitness(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	f.estimate = 200_000
	pause := Action{Kind: KindPause, Value: new(big.Int), CreatedAt: ago(0), PassedAt: ago(0)}
	r.openActions = map[uint64]Action{7: pause}
	run := func(liars, times int) int {
		f.sent, r.done, r.retry, r.tracks = nil, map[string]common.Hash{}, map[string]backoff{}, nil
		var urls []string
		for i := range 3 {
			s := emptySnapshot()
			for range times {
				if i < liars {
					s.Actions = append(s.Actions, struct {
						Nonce       *big.Int
						Messenger   common.Address
						BlockNumber uint64
						ActionHash  [32]byte
					}{bigU(pause.nonce(7)), addr(5), 1, pause.hash(7)})
				}
			}
			n, u := newFake(t)
			paged(n, s)
			urls = append(urls, u)
		}
		loadOrdered(t, r.remote, urls...)
		require.NoError(t, r.readBNB(context.Background()))
		require.NoError(t, r.confirmActions(context.Background()))
		return len(f.sent)
	}
	require.Zero(t, run(1, 1))
	require.Zero(t, run(1, 2))
	require.Equal(t, 1, run(2, 1), "two providers are two witnesses")
}

// L-38: a provider that passes requests on to another one, or serves another chain,
// doesn't count, and nobody can work out which providers a validator asks first.
func TestProvidersAreWhoTheySay(t *testing.T) {
	b, urlB := newFake(t)
	paged(b, emptySnapshot())
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, urlB, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	other, urlC := newHooked(t)
	paged(other.fakeNode, emptySnapshot())
	other.hook = func(q rpcRequest) (any, string, bool) { return "0x61", "", q.Method == "eth_chainId" }
	for _, bad := range []string{redirect.URL, urlC} {
		r := NewRemote(56, addr(1))
		loadOrdered(t, r, bad, urlB)
		_, _, err := r.snapshot(context.Background(), addr(9), cursors{Return: 1}, nil)
		require.ErrorContains(t, err, "only 1 of 2")
	}
	r := NewRemote(56, addr(1))
	require.ErrorContains(t, r.Load([]RPC{{Provider: "publicnode", Url: "https://a.example", Active: true},
		{Provider: "publicnode\u200b", Url: "https://b.example", Active: true}}), "have 1")
	require.ErrorContains(t, r.Load([]RPC{{Provider: "one", Url: "https://a.example/1", Active: true},
		{Provider: "two", Url: "https://a.example/2", Active: true}}), "have 1")

	k1, _ := crypto.GenerateKey()
	require.NotEqual(t, crypto.PubkeyToAddress(k1.PublicKey), orderOf(k1))
}

// L-39: one provider's price moves nobody's report.
func TestOneProviderCantSetTheFee(t *testing.T) {
	var urls []string
	var nodes []*fakeNode
	for i := range 3 {
		f, url := newFake(t)
		usd := int64(800_00000000)
		if i == 0 {
			usd = 1 // the liar
		}
		f.constant(feedABI, "decimals", uint8(8))
		f.constant(feedABI, "latestRoundData", big.NewInt(1), big.NewInt(usd), new(big.Int), big.NewInt(time.Now().Unix()), big.NewInt(1))
		f.gasPrice = 50_000_000
		urls, nodes = append(urls, url), append(nodes, f)
	}
	svm, svmURL := newFake(t)
	svm.constant(priceABI, "getPrice", big.NewInt(4e16), new(big.Int), big.NewInt(time.Now().Unix()))
	weights := []uint16{770, 770, 770, 770, 769, 769, 769, 769, 769, 769, 769, 769, 768}
	for i := range 6 {
		r := testRunner(t, svmURL)
		r.remote = NewRemote(56, addr(2000+int64(i)))
		require.NoError(t, r.remote.Load([]RPC{{Provider: "publicnode", Url: urls[0], Active: true}, {Provider: "drpc", Url: urls[1], Active: true}, {Provider: "bnbchain", Url: urls[2], Active: true}}))
		fee, err := (&feeLoop{Runner: r, ctx: context.Background()}).estimate(weights)
		require.NoError(t, err)
		require.Positive(t, fee.Cmp(new(big.Int).Mul(feeRound, big.NewInt(400))))
	}
	_, err := middle([]float64{800, 0.1})
	require.Error(t, err, "of two, nobody knows which one is right")
	p, err := middle([]float64{801, 800})
	require.NoError(t, err)
	require.EqualValues(t, 800, p)
	nodes[0].gasPrice = 1e15
	r := NewRemote(56, addr(1))
	loadOrdered(t, r, urls[0], urls[1])
	_, err = r.GasPrice(context.Background())
	require.Error(t, err)
}

// L-40: with slow providers a messenger notices that its turn is over before it sends.
func TestSlowMessengerLetsTheNextOneSend(t *testing.T) {
	f, svm := newFake(t)
	r := testRunner(t, svm)
	r.cfg.Turn = 3 * time.Second
	set := SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	r.hub.sets[SetHash(set.set())] = set
	l := testLoop(t, r, svm, svm+"/")
	f.constant(hubABI, "messengerMinBalance", big.NewInt(1))
	slow, slowURL := newHooked(t)
	pauseReady(slow.fakeNode, set)
	slow.pre = func() { time.Sleep(500 * time.Millisecond) }
	loadOrdered(t, l.remote, slowURL, slowURL+"/")
	other := addr(7)
	l.messengers = map[common.Address]MessengerInfo{r.operator: {Status: messengerListed}, other: {Status: messengerListed}}
	l.balances = map[common.Address]*big.Int{r.operator: big.NewInt(1), other: big.NewInt(1)}
	key := ""
	for i := 0; key == ""; i++ { // an item where this messenger goes first
		if k := fmt.Sprint("deliver ", i); rank([]common.Address{r.operator, other}, k)[0] == r.operator {
			key = k
		}
	}
	err := l.tryJob(MessengerInfo{Status: messengerListed}, job{key: key, since: time.Now().Add(-time.Second),
		needed: func(ctx context.Context, c *ethclient.Client) (bool, common.Address, error) {
			_, err := c.HeaderByNumber(ctx, nil)
			return true, common.Address{}, err
		},
		pack: func() ([]byte, error) { return []byte{1, 2, 3, 4}, nil }})
	require.ErrorIs(t, err, errTurn)
	require.Empty(t, slow.sent)
}

// M-20: transfers can't use up what validator sets and votes need, one whose own fee
// covers the gas doesn't count at all, and the other jobs go on.
func TestBudgets(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	r.cfg.Messenger, r.cfg.MessengerMaxCost = true, big.NewInt(1e16)
	set := SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	pauseReady(f, set)
	r.hub.sets[SetHash(set.set())] = set
	second, url2 := newFake(t)
	pauseReady(second, set)
	l := testLoop(t, r, url, url2)
	l.balances = map[common.Address]*big.Int{r.operator: big.NewInt(1e18)}
	l.messengers[r.operator] = MessengerInfo{Status: messengerListed}
	require.NoError(t, r.store.spend(forTransfers, big.NewInt(1e16)))
	try := func(key string, fee *big.Int) error {
		f.sent = nil
		return l.tryJob(l.messengers[r.operator], job{key: key, what: key, since: time.Now().Add(-time.Second), fee: fee,
			needed: func(context.Context, *ethclient.Client) (bool, common.Address, error) {
				return true, common.Address{}, nil
			},
			pack: func() ([]byte, error) { return []byte{1, 2, 3, 4}, nil }})
	}
	steem := func(n float64) *big.Int {
		v, _ := new(big.Float).Mul(big.NewFloat(n), big.NewFloat(1e18)).Int(nil)
		return v
	}
	require.ErrorIs(t, try("deliver 1", steem(100)), errBudget, "without a price nobody knows what the fee covers")
	require.NoError(t, try("set 0x1", nil))
	require.Len(t, f.sent, 1)

	l.coin = 20_000 // 375,000 gas at 1.15 gwei is 0.00043 BNB, or 8.6 STEEM
	require.ErrorIs(t, try("deliver 2", steem(8)), errBudget)
	require.NoError(t, try("deliver 3", steem(9)))
	require.Len(t, f.sent, 1)
	require.Equal(t, big.NewInt(1e16), r.store.s.spent(forTransfers), "it paid for itself")
	f.failTx = true
	second.failTx = true
	require.Error(t, try("deliver 4", steem(9)))
	require.Positive(t, r.store.s.spent(forTransfers).Cmp(big.NewInt(1e16)), "a failed one is never paid back")

	// One that's mined after the wait counts as well.
	f.failTx, second.failTx = false, false
	l.wait["debts"] = backoff{}
	before := r.store.s.spent(forOthers)
	l.debts = []debt{{[]common.Hash{{1}, {2}}, forOthers, time.Now()}}
	l.settleDebts()
	require.Empty(t, l.debts)
	require.Equal(t, big.NewInt(21000), new(big.Int).Sub(r.store.s.spent(forOthers), before), "once")
}

// L-41: a node that never answers is an error, not silence.
func TestHangingNode(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer srv.Close()
	defer close(stop)
	key, _ := crypto.GenerateKey()
	start := time.Now()
	_, err := OpenHub(context.Background(), srv.URL, addr(1), key)
	require.Error(t, err)
	require.Less(t, time.Since(start), nodeTimeout+5*time.Second)
}

// L-42: an API key in an address stays out of the log.
func TestNoAPIKeyInTheLog(t *testing.T) {
	list, err := ParseRPCs("a=http://127.0.0.1:1/v2/MY-API-KEY,b=http://me:MY-API-KEY@127.0.0.1:1/?k=MY-API-KEY")
	require.NoError(t, err)
	r := testRunner(t, "http://127.0.0.1:1")
	require.NoError(t, r.remote.Load(list))
	var said []string
	r.remote.onWarn = func(_, _ string, err error) { said = append(said, err.Error()) }
	_, _, err = r.remote.snapshot(context.Background(), addr(9), cursors{}, nil)
	require.Error(t, err)
	said = append(said, err.Error())
	require.ErrorContains(t, r.remote.Send(context.Background(), types.NewTx(&types.LegacyTx{})), "127.0.0.1")
	require.Contains(t, strings.Join(said, " "), "127.0.0.1:1")
	require.NotContains(t, strings.Join(said, " "), "MY-API-KEY")
	require.NotContains(t, checkRPC(context.Background(), 56, "http://127.0.0.1:1/v2/MY-API-KEY").Error(), "MY-API-KEY")
	require.Equal(t, `a\x1b[2K\nb "q"`, remoteError{errors.New("a\x1b[2K\nb \"q\"")}.Error())
}

// L-44: a node that's stuck for half a minute accuses nobody.
func TestStuckNodeAccusesNobody(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	good := emptySnapshot() // an honest delivery of a transfer made after this node stopped
	good.Deliveries = []Delivery{{big.NewInt(12), 0, addr(3), addr(4), 90, big.NewInt(1e18)}}
	good.Assets[0].Amount = big.NewInt(1e18)
	b, urlB := newFake(t)
	paged(b, good)
	loadOrdered(t, r.remote, urlB, urlB+"/")
	r.blockAt = time.Now().Add(-18 * time.Second)
	for range 5 {
		require.NoError(t, r.readBNB(context.Background()))
	}
	require.Empty(t, r.store.alarm())
	r.blockAt = time.Now().Add(time.Second) // it goes on, and still doesn't know the transfer
	require.NoError(t, r.readBNB(context.Background()))
	require.NotEmpty(t, r.store.alarm())
}

// H-6: a set that lists a validator under another key of its own is signed; one that
// lists a stranger's isn't.
func TestSetMadeDuringAKeyChange(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	f.estimate = 100_000
	ops := []common.Address{addr(1), addr(2)}
	f.constant(setsABI, "stakesNow", ops, []*big.Int{big.NewInt(6000), big.NewInt(4000)})
	f.view(setsABI, "keyOf", func(in []any) []any {
		return []any{map[common.Address]common.Address{addr(1): r.hub.Self, addr(2): addr(12)}[in[0].(common.Address)]}
	})
	f.view(setsABI, "operatorOfKey", func(in []any) []any {
		return []any{map[common.Address]common.Address{r.hub.Self: addr(1), addr(12): addr(2), addr(13): addr(2)}[in[0].(common.Address)]}
	})
	made := func(second common.Address) SetData {
		signers, weights, err := Weights([]Stake{{r.hub.Self, big.NewInt(6000)}, {second, big.NewInt(4000)}})
		require.NoError(t, err)
		s := SetData{Nonce: 2, Height: 90, Signers: signers, Weights: weights}
		for _, x := range signers {
			if x == r.hub.Self {
				s.Operators = append(s.Operators, addr(1))
			} else {
				s.Operators = append(s.Operators, addr(2))
			}
		}
		return s
	}
	r.view.Active = SetData{Nonce: 1, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	for i, c := range []struct {
		key  common.Address
		sent int
	}{{addr(12), 1}, {addr(13), 2}, {addr(14), 2}} {
		r.view.PendingHash, r.view.Pending = common.Hash{byte(i + 2)}, made(c.key)
		err := r.signSet(context.Background())
		require.Equal(t, i == 2, err != nil)
		require.Len(t, f.sent, c.sent)
	}
}

// L-29, M-27: what a pause or a newer vote has ended isn't put into effect any more, and
// I-19: nor announced.
func TestEndedVotesStayEnded(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	l := testLoop(t, r, url, url)
	l.cfg.Messenger = true
	old, next := addr(4), addr(3)
	up := Action{Kind: KindUpgradeRemote, Target: addr(9), CreatedAt: ago(50 * time.Hour), PassedAt: ago(49 * time.Hour), Carried: true,
		Value: new(big.Int).SetBytes(next.Bytes())}
	f.constant(votesABI, "action", up)
	f.constant(setsABI, "getSet", SetData{})
	bnb := &bnbView{SetHash: l.v.ActiveHash, Upgrade: nextUpgrade{Nonce: up.nonce(5), Target: addr(9), Code: next, ReadyAt: ago(time.Minute)}}
	applies := func(actions map[uint64]Action) bool {
		jobs, err := l.jobs(MessengerInfo{Status: messengerListed}, messengerView{actions: actions, bnb: bnb, bnbOf: l.v.Minter}, false)
		require.NoError(t, err)
		for _, j := range jobs {
			if strings.HasPrefix(j.key, "apply upgrade") {
				return true
			}
		}
		return false
	}
	require.True(t, applies(nil))
	l.v.Paused, l.v.PausedAt = true, ago(30*time.Second)
	require.False(t, applies(nil), "a pause that isn't on BNB yet")
	l.v.Paused, l.v.PausedAt = false, 0
	cancel := Action{Kind: KindUpgradeRemote, Target: addr(9), CreatedAt: ago(time.Minute), Value: new(big.Int).SetBytes(old.Bytes())}
	require.True(t, applies(map[uint64]Action{6: cancel}), "one that hasn't passed ends nothing")
	cancel.PassedAt = ago(30 * time.Second)
	require.False(t, applies(map[uint64]Action{6: cancel}))

	// A raise that waits on BNB is ended by a pause on SteemVM too, before BNB has it.
	raise := Action{Kind: KindSetCap, CreatedAt: ago(50 * time.Hour), PassedAt: ago(49 * time.Hour), Carried: true, Value: big.NewInt(5)}
	f.constant(minterABI, "queued", raise.Kind, raise.Target, raise.PassedAt, ago(time.Minute), raise.Value)
	f.constant(minterABI, "pausedAt", uint64(0))
	raises := func() bool {
		jobs, err := l.jobs(MessengerInfo{Status: messengerListed}, messengerView{actions: map[uint64]Action{7: raise}}, false)
		require.NoError(t, err)
		return slices.ContainsFunc(jobs, func(j job) bool { return strings.HasPrefix(j.key, "apply ") })
	}
	require.True(t, raises())
	l.v.PausedAt = ago(time.Minute)
	require.False(t, raises())

	// Votes a thief may have passed before the pause.
	r.view.Active = SetData{Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}}
	l.v.Active = r.view.Active
	r.cfg.Turn, l.cfg.Turn = time.Hour, time.Hour
	f.estimate = 100_000
	for _, kind := range []uint8{KindAddRPC, KindSetBridgeFee, KindMessengerBalance} {
		a := map[uint64]Action{8: {Kind: kind, CreatedAt: ago(20 * time.Minute), PassedAt: ago(15 * time.Minute), Value: big.NewInt(1)}}
		f.sent, l.v.PausedAt = nil, ago(10*time.Minute)
		require.NoError(t, l.applyVotes(messengerView{actions: a}))
		require.Empty(t, f.sent, KindName(kind))
		l.v.PausedAt = ago(30 * time.Minute)
		require.NoError(t, l.applyVotes(messengerView{actions: a}))
		require.Len(t, f.sent, 1, KindName(kind))
	}

	log := &loud{}
	r.log = log
	f.constant(votesABI, "upgradeDelay", big.NewInt(48*3600))
	f.constant(proxyABI, "currentCode", common.BigToAddress(big.NewInt(6)))
	r.openActions = map[uint64]Action{5: {Kind: KindUpgradeLocal, Target: addr(1), CreatedAt: ago(time.Hour), PassedAt: ago(time.Hour), Value: big.NewInt(7)}}
	stop := Action{Kind: KindUpgradeLocal, Target: addr(1), CreatedAt: ago(time.Minute), PassedAt: ago(time.Minute), Value: big.NewInt(6)}
	r.openActions[6] = stop
	r.announceUpgrades(context.Background())
	require.Empty(t, log.errs)
	delete(r.openActions, 6)
	r.announceUpgrades(context.Background())
	require.Len(t, log.errs, 1)
}

// L-30: one provider can't keep anyone from approving or cancelling an upgrade on BNB.
func TestOneProviderCantBlockApprovals(t *testing.T) {
	good, url := newFake(t)
	bad, badURL := newFake(t)
	for _, f := range []*fakeNode{good, bad} {
		f.constant(proxyABI, "currentCode", addr(5))
		f.constant(proxyABI, "acceptsCode", true)
	}
	good.code = true // the bad one says there's no code
	hub := testRunner(t, url).hub
	for range 12 {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		cfg := Config{BridgeKey: k, RPCs: []RPC{{Provider: "a", Url: url, Active: true}, {Provider: "b", Url: url + "/", Active: true},
			{Provider: "bad", Url: badURL, Active: true}}, RPCChainID: 56}
		require.NoError(t, checkCode(context.Background(), cfg, hub, part{name: "minter", addr: addr(9), remote: true}, addr(7), true, io.Discard))
	}
}

// Unpaid returns outlive a restart without holding the cursor back.
func TestUnpaidReturnsAreRemembered(t *testing.T) {
	_, url := newFake(t)
	r := testRunner(t, url)
	r.view.Minter = addr(9)
	tr := r.trackFor(addr(9))
	tr.cur.Return = 700
	for n := uint64(600); n < 700; n++ {
		tr.returns[n] = ret(1, 1)
		r.expectPayouts(addr(9), n)
		r.noteReturn(addr(9), n, n != 600) // one stays unpaid
	}
	r.tokens = map[uint32]TokenRow{}
	require.NoError(t, r.confirmReturns(context.Background()))
	require.Empty(t, tr.returns)
	require.NoError(t, r.save(context.Background()))
	st, err := openStore(filepath.Dir(r.store.path), addr(1))
	require.NoError(t, err)
	require.EqualValues(t, 700, st.s.Minters[addr(9).Hex()].Return)
	require.Equal(t, map[string][]uint64{addr(9).Hex(): {600}}, st.s.Unpaid)
}

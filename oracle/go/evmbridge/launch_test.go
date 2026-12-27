package evmbridge

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// firstSet lists validators by their operator addresses, as at the launch.
func firstSet(r *Runner) SetData {
	return SetData{Nonce: 1, Signers: []common.Address{r.operator, addr(7)}, Weights: []uint16{6000, 4000}, Operators: []common.Address{r.operator, addr(7)}}
}

// signerIn recovers who signed what a transaction hands in.
func signerIn(t *testing.T, tx *types.Transaction, method string, digest common.Hash) common.Address {
	require.Equal(t, hubABI.Methods[method].ID, tx.Data()[:4])
	in, err := hubABI.Methods[method].Inputs.Unpack(tx.Data()[4:])
	require.NoError(t, err)
	sig := *abi.ConvertType(in[1], new(Sig)).(*Sig)
	key, err := crypto.SigToPub(digest.Bytes(), append(append(sig.R[:], sig.S[:]...), sig.V-27))
	require.NoError(t, err)
	return crypto.PubkeyToAddress(*key)
}

// The first set knows validators by their operator addresses. The bridge key sends for
// them once it's registered, and the operator key signs.
func TestFirstSetListsTheOperatorAddress(t *testing.T) {
	_, url := newFake(t)
	r := testRunner(t, url)
	r.view.Active = firstSet(r)
	require.Equal(t, common.Address{}, r.self(r.view), "the hub doesn't know the bridge key yet")
	r.registered.Store(true)
	require.Equal(t, r.operator, r.self(r.view))
	h := r.voter(r.view)
	require.Equal(t, r.operator, h.addr)
	require.Same(t, r.cfg.OperatorKey, h.key)
	require.Same(t, r.hub, h.hub, "sent by the bridge key, so price votes aren't disturbed")
	require.Equal(t, []signer{h.signer}, r.signers(r.view))

	// While the next set is on its way both count.
	r.view.Pending = SetData{Nonce: 2, Signers: []common.Address{r.hub.Self, addr(8)}, Weights: []uint16{6000, 4000}, Operators: []common.Address{r.operator, addr(7)}}
	require.Equal(t, []signer{h.signer, signerOf(r.cfg.BridgeKey)}, r.signers(r.view))
	r.view.Active, r.view.Pending = r.view.Pending, SetData{}
	require.Equal(t, r.hub.Self, r.self(r.view))
	require.Equal(t, []signer{signerOf(r.cfg.BridgeKey)}, r.signers(r.view))

	// An operator address that is in the set only as somebody else's key isn't this validator.
	r.view.Active = SetData{Nonce: 1, Signers: []common.Address{r.operator}, Weights: []uint16{TotalWeight}, Operators: []common.Address{addr(9)}}
	require.Nil(t, r.voter(r.view))
	require.Equal(t, common.Address{}, r.self(r.view))
}

// Transfers and pauses get both signatures during the change, each once.
func TestBothKeysSignDuringTheChange(t *testing.T) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	f.estimate = 200_000
	r.registered.Store(true)
	r.view.Active = firstSet(r)
	r.view.Pending = SetData{Nonce: 2, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}, Operators: []common.Address{r.operator}}
	ctx := context.Background()
	r.openWithdraw[4] = Withdrawal{Asset: 0, To: addr(3), Amount: big.NewInt(5)}
	require.NoError(t, r.signWithdrawals(ctx))
	require.Len(t, f.sent, 1)
	in, err := hubABI.Methods["signWithdrawals"].Inputs.Unpack(f.sent[0].Data()[4:])
	require.NoError(t, err)
	sigs := *abi.ConvertType(in[1], new([]Sig)).(*[]Sig)
	digest := Digest(r.view.Domain, HashDeliver(big.NewInt(4), 0, addr(3), big.NewInt(5)))
	for _, set := range []SetData{r.view.Active, r.view.Pending} {
		_, weight := collectSigs(set, digest, []common.Address{r.operator, r.hub.Self}, sigs, TotalWeight)
		require.Equal(t, int(set.Weights[0]), int(weight))
	}
	require.NoError(t, r.signWithdrawals(ctx))
	require.Len(t, f.sent, 1, "once")

	f.sent = nil
	p := Action{Kind: KindPause, CreatedAt: ago(time.Minute), Value: new(big.Int)}
	r.openActions[1] = p
	require.NoError(t, r.store.update(func(s *savedState) { s.Alarm = "x" }))
	require.NoError(t, r.votePause(ctx))
	require.Len(t, f.sent, 2)
	d := Digest(r.view.Domain, p.hash(1))
	require.Equal(t, r.operator, signerIn(t, f.sent[0], "signAction", d), "the one that counts now goes first")
	require.Equal(t, r.hub.Self, signerIn(t, f.sent[1], "signAction", d))
	require.NoError(t, r.votePause(ctx))
	require.Len(t, f.sent, 2, "once")
}

// A new bridge key gets 1 STEEM from the operator address, once.
func TestBridgeKeyGetsItsFirstSteem(t *testing.T) {
	h, url := newHooked(t)
	r := testRunner(t, url)
	svmSide(t, r, h.fakeNode)
	h.estimate = 50_000
	h.constant(setsABI, "keyOf", common.Address{})
	h.constant(setsABI, "keyNonce", new(big.Int))
	have := map[common.Address]*big.Int{r.operator: big.NewInt(1_100_000_000_000_000_000)}
	h.hook = func(q rpcRequest) (any, string, bool) {
		var a common.Address
		if q.Method != "eth_getBalance" {
			return nil, "", false
		}
		_ = json.Unmarshal(q.Params[0], &a)
		if have[a] == nil {
			return "0x0", "", true
		}
		return "0x" + have[a].Text(16), "", true
	}
	ctx := context.Background()
	require.ErrorContains(t, r.ensureRegistered(ctx), "has only 1.1")
	require.Empty(t, h.sent, "the operator address keeps something for price votes")

	have[r.operator] = big.NewInt(1_300_000_000_000_000_000)
	delete(r.retry, "register")
	require.NoError(t, r.ensureRegistered(ctx))
	require.Len(t, h.sent, 2)
	from, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), h.sent[0])
	require.NoError(t, err)
	require.Equal(t, r.operator, from)
	require.Equal(t, r.hub.Self, *h.sent[0].To())
	require.Equal(t, firstGas, h.sent[0].Value())
	require.Equal(t, setsABI.Methods["registerBridgeKey"].ID, h.sent[1].Data()[:4])
	require.True(t, r.registered.Load())

	// Somebody emptied it: that takes the operator's decision.
	st, err := openStore(t.TempDir(), addr(1))
	require.NoError(t, err)
	require.False(t, st.funded(r.hub.Self))
	require.True(t, r.store.funded(r.hub.Self))
	delete(r.retry, "register")
	require.ErrorContains(t, r.ensureRegistered(ctx), "it got its first STEEM already")
	require.Len(t, h.sent, 2)
}

// opening is a new bridge as this validator's oracle sees it, with BNB's side in order.
func opening(t *testing.T) (*Runner, *fakeNode) {
	f, url := newFake(t)
	r := testRunner(t, url)
	svmSide(t, r, f)
	f.estimate = 200_000
	r.registered.Store(true)
	r.view.Active = firstSet(r)
	r.view.Paused, r.view.PausedAt = true, ago(time.Minute)
	r.cfg.AutoOpen = true
	r.cfg.Published = map[uint64]Deployment{56: {Hub: r.hub.Addr}}
	r.checked = true // the creations; their check has its own tests
	state := &remoteState{SetHash: common.Hash{1}, Assets: []assetState{{0, addr(50), new(big.Int)}}}
	tr := r.trackFor(r.view.Minter)
	tr.last = &agreed{Set: state, States: []*remoteState{state, state}}
	f.constant(tokensABI, "wrappedAt", addr(50))
	f.constant(hubABI, "unpauseDelay", big.NewInt(172_800))
	f.constant(votesABI, "isOpen", true)
	return r, f
}

// votesOn lets the fake hub hold what's proposed and signed.
func votesOn(f *fakeNode, actions *[]Action, who *[]common.Address) {
	f.view(votesABI, "count", func([]any) []any { return []any{big.NewInt(int64(len(*actions)))} })
	f.view(votesABI, "action", func(in []any) []any { return []any{(*actions)[in[0].(*big.Int).Uint64()-1]} })
	f.view(hubABI, "signaturesOf", func([]any) []any { return []any{*who, make([]Sig, len(*who)), uint64(0)} })
}

func TestOracleVotesToOpenANewBridge(t *testing.T) {
	r, f := opening(t)
	ctx := context.Background()
	actions, who := []Action{{Kind: KindUnpause, CreatedAt: ago(time.Second), Value: new(big.Int)}}, []common.Address{addr(7)}
	votesOn(f, &actions, &who)
	r.view.Actions = 1
	require.NoError(t, r.openBridge(ctx))
	require.Len(t, f.sent, 1, "it signs the vote that's open")
	require.Equal(t, r.operator, signerIn(t, f.sent[0], "signAction", Digest(r.view.Domain, actions[0].hash(1))))
	require.NoError(t, r.openBridge(ctx))
	require.Len(t, f.sent, 1, "not at every pass")

	who = append(who, r.operator)
	delete(r.retry, "open")
	require.NoError(t, r.openBridge(ctx))
	require.Len(t, f.sent, 1, "it voted already")

	// The next set lists the bridge key: its vote is needed again, with that key.
	r.view.Active = SetData{Nonce: 2, Signers: []common.Address{r.hub.Self}, Weights: []uint16{TotalWeight}, Operators: []common.Address{r.operator}}
	delete(r.retry, "open")
	require.NoError(t, r.openBridge(ctx))
	require.Len(t, f.sent, 2)
	require.Equal(t, r.hub.Self, signerIn(t, f.sent[1], "signAction", Digest(r.view.Domain, actions[0].hash(1))))
}

func TestOracleDoesntOpenWhatItShouldnt(t *testing.T) {
	for name, change := range map[string]func(r *Runner, tr *track){
		"paused by a vote":             func(r *Runner, _ *track) { r.view.PauseNonce = 5 },
		"open already":                 func(r *Runner, _ *track) { r.view.Paused = false },
		"switched off":                 func(r *Runner, _ *track) { r.cfg.AutoOpen = false },
		"another hub":                  func(r *Runner, _ *track) { r.cfg.Published = map[uint64]Deployment{56: {Hub: addr(99)}} },
		"another chain":                func(r *Runner, _ *track) { r.cfg.Published = map[uint64]Deployment{57: {Hub: r.hub.Addr}} },
		"no key yet":                   func(r *Runner, _ *track) { r.registered.Store(false) },
		"BNB not read":                 func(_ *Runner, tr *track) { tr.last = nil },
		"BNB is paused":                func(_ *Runner, tr *track) { tr.last.Set.Paused = true },
		"BNB was paused":               func(_ *Runner, tr *track) { tr.last.Set.LastPause = 3 },
		"BNB has another set":          func(_ *Runner, tr *track) { tr.last.Set.SetHash = common.Hash{0xee} },
		"BNB has another token":        func(_ *Runner, tr *track) { tr.last.Set.Assets[0].Token = addr(51) },
		"a contract isn't as released": func(r *Runner, _ *track) { r.checked = false }, // nothing is listed, so nothing can be checked
	} {
		t.Run(name, func(t *testing.T) {
			r, f := opening(t)
			actions, who := []Action{}, []common.Address{}
			votesOn(f, &actions, &who)
			for m, v := range map[string]any{"minter": r.view.Minter} {
				f.constant(hubABI, m, v)
			}
			f.constant(tokensABI, "remoteVault", addr(13))
			change(r, r.trackFor(r.view.Minter))
			_ = r.openBridge(context.Background())
			require.Empty(t, f.sent)
		})
	}
}

// The hub comes from the release, for the chain the validator's node is on.
func TestPublishedHub(t *testing.T) {
	_, url := newFake(t)
	m, err := readPublished([]byte(`{"56":{"hub":"0x00000000000000000000000000000000000000aa","created":{"hub":"0x` + strings.Repeat("01", 32) + `"},"nodes":["https://x.example"]}}`))
	require.NoError(t, err)
	c, err := Config{NodeEVM: url, Published: m}.resolved(context.Background())
	require.NoError(t, err)
	require.Equal(t, common.HexToAddress("0xaa"), c.Hub)
	c, err = Config{NodeEVM: url, Published: m, Hub: addr(3)}.resolved(context.Background())
	require.NoError(t, err)
	require.Equal(t, addr(3), c.Hub, "a test network's own hub goes first")
	_, err = Config{NodeEVM: url}.resolved(context.Background())
	require.ErrorIs(t, err, errNoBridge)

	for _, bad := range []string{`{"x":{"hub":"0x00000000000000000000000000000000000000aa"}}`, `{"56":{}}`, `[]`} {
		_, err := readPublished([]byte(bad))
		require.Error(t, err)
	}
	_, err = PublishedBridges()
	require.NoError(t, err)

	// Nobody asked for the bridge and there is none: that's no error and no loop.
	done := make(chan struct{})
	go func() { RunForever(context.Background(), Config{NodeEVM: url, Optional: true}, quiet{}); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("it still tries")
	}
}

// Several chains have a USDC, so one from BNB always shows its chain. A symbol is still printed safely.
func TestTokensFromBNBShowTheirChain(t *testing.T) {
	for _, c := range []struct {
		chain        uint64
		token        string
		symbol, want string
	}{
		{56, "0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d", "USDC", "bnb.USDC"},
		{56, "0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c", "WBNB", "wBNB"},
		{97, "0xae13d989daC2f0dEbFf460aC112a837C89BAa7cd", "WBNB", "wBNB"},
		{56, "0x01", "WBNB", "bnb.WBNB"}, // only calls itself WBNB
		{81630, "0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c", "STEEM", "STEEM"},
		{56, "0x01", "a\x1b[2K", `bnb.a\x1b[2K`},
	} {
		if got := (Token{ChainId: c.chain, Token: common.HexToAddress(c.token), Symbol: c.symbol}).Label(); got != c.want {
			t.Errorf("chain %d, %q: %q instead of %q", c.chain, c.symbol, got, c.want)
		}
	}
}

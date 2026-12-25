// Package realchain runs the compiled bridge contracts on the real SteemVM app: the real staking (0x800), price (0x902)
// and SBD (0x901) precompiles, not the mocks of contracts/evm-bridge/test. Those don't show the chain's own limits: 20
// precompile calls and 2^24 gas for each transaction, and no payments to module accounts.
//
// It needs contracts/evm-bridge/out: run ./forge.sh build there first (or set EVM_BRIDGE_OUT). Without it the tests are
// skipped. It's a package of its own because package app and evmbridge's tests both define the flag "update".
package realchain

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/evm/x/vm/statedb"
	evmtypes "github.com/cosmos/evm/x/vm/types"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"steemvm/app"
	"steemvm/oracle/go/evmbridge"
	datatypes "steemvm/x/oracle/data/types"
)

const txCap = 1 << 24 // EIP-7825, in force on SteemVM

var maxAmount = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

var (
	govAddr    = common.HexToAddress("0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2")
	sbdAddr    = common.HexToAddress("0x0000000000000000000000000000000000000901")
	pricesAddr = common.HexToAddress("0x0000000000000000000000000000000000000902")
	oneToken   = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
)

func whole(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), oneToken) }

type rtVal struct {
	op, bridge *ecdsa.PrivateKey
	opA, brA   common.Address
}

type rig struct {
	t    *testing.T
	a    *app.App
	ctx  sdk.Context
	ab   map[string]abi.ABI
	hub  common.Address
	sets common.Address
	custody, tokens, fees, rpcs, votes,
	minter, vault common.Address
	vals     []rtVal
	deployer common.Address
}

var sharedApp *app.App

func theApp(t *testing.T) *app.App {
	if sharedApp != nil {
		return sharedApp
	}
	opts := make(simtestutil.AppOptionsMap, 0)
	opts[flags.FlagHome] = t.TempDir()
	a := app.New(log.NewNopLogger(), dbm.NewMemDB(), true, opts, baseapp.SetChainID("realchain-1"))
	pub := cmttypes.NewMockPV().PrivKey.PubKey()
	set := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(pub, 1)})
	k, _ := crypto.GenerateKey()
	acc := authtypes.NewBaseAccountWithAddress(crypto.PubkeyToAddress(k.PublicKey).Bytes())
	gen, err := simtestutil.GenesisStateWithValSet(a.AppCodec(), a.DefaultGenesis(), set, []authtypes.GenesisAccount{acc})
	require.NoError(t, err)
	patch := func(module string, f func(m map[string]any)) {
		var m map[string]any
		require.NoError(t, json.Unmarshal(gen[module], &m))
		f(m)
		gen[module], err = json.Marshal(m)
		require.NoError(t, err)
	}
	unit := func(base, disp string) map[string]any {
		return map[string]any{"base": base, "display": disp, "name": disp, "symbol": disp, "denom_units": []any{
			map[string]any{"denom": base, "exponent": 0}, map[string]any{"denom": disp, "exponent": 18}}}
	}
	patch("bank", func(m map[string]any) { m["denom_metadata"] = []any{unit("asteem", "steem"), unit("asbd", "sbd")} })
	patch("evm", func(m map[string]any) {
		m["params"].(map[string]any)["active_static_precompiles"] = []any{app.StakingPrecompileAddress, "0x0000000000000000000000000000000000000900", strings.ToLower(pricesAddr.Hex())}
	})
	state, err := json.Marshal(gen)
	require.NoError(t, err)
	_, err = a.InitChain(&abci.RequestInitChain{ChainId: "realchain-1", ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state, Time: time.Unix(1_800_000_000, 0)})
	require.NoError(t, err)
	_, err = a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 1, Time: time.Unix(1_800_000_000, 0), ProposerAddress: set.Validators[0].Address})
	require.NoError(t, err)
	_, err = a.Commit()
	require.NoError(t, err)
	sharedApp = a
	return a
}

func (r *rig) artifact(name string) (abi.ABI, []byte) {
	dir := os.Getenv("EVM_BRIDGE_OUT")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "..", "contracts", "evm-bridge", "out")
	}
	b, err := os.ReadFile(filepath.Join(dir, name+".sol", name+".json"))
	if os.IsNotExist(err) {
		r.t.Skip("contracts/evm-bridge/out is missing: run ./forge.sh build there")
	}
	require.NoError(r.t, err)
	var raw struct {
		ABI      abi.ABI `json:"abi"`
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
	}
	require.NoError(r.t, json.Unmarshal(b, &raw))
	return raw.ABI, common.FromHex(raw.Bytecode.Object)
}

func newRig(t *testing.T, stakes []int64, details string) *rig {
	r := newRigUnstarted(t, stakes, details)
	r.must(r.vals[0].brA, r.hub, nil, "hub", "start")
	r.vote(r.vals, evmbridge.KindUnpause) // a new bridge is closed
	return r
}

// vote proposes a pause, or the first unpause, and everybody in `by` signs until it's in effect.
func (r *rig) vote(by []rtVal, kind uint8) {
	r.must(by[0].brA, r.votes, nil, "votes", "propose", kind, common.Address{}, new(big.Int))
	n := view[*big.Int](r, r.votes, "votes", "count")
	d := view[[32]byte](r, r.hub, "hub", "actionDigest", n)
	for _, v := range by {
		if kind == evmbridge.KindPause && view[bool](r, r.hub, "hub", "paused") {
			break
		}
		s, err := evmbridge.SignDigest(v.bridge, d)
		require.NoError(r.t, err)
		r.must(v.brA, r.hub, nil, "hub", "signAction", n, s)
	}
	if kind == evmbridge.KindUnpause {
		r.must(by[0].brA, r.hub, nil, "hub", "applyVote", n) // at once with 90% of the weight, or after 48 hours
	}
	require.Equal(r.t, kind == evmbridge.KindPause, view[bool](r, r.hub, "hub", "paused"))
}

func newRigUnstarted(t *testing.T, stakes []int64, details string) *rig {
	(&rig{t: t}).artifact("BridgeProxy") // skips the test if the contracts aren't built
	a := theApp(t)
	vals, err := a.StakingKeeper.GetAllValidators(a.NewNextBlockContext(cmtproto.Header{Height: 2}))
	require.NoError(t, err)
	proposer, err := vals[0].GetConsAddr()
	require.NoError(t, err)
	ctx, _ := a.NewNextBlockContext(cmtproto.Header{Height: 700_000, ChainID: "realchain-1", Time: time.Unix(1_800_000_000, 0), ProposerAddress: proposer}).CacheContext()
	fee := a.FeeMarketKeeper.GetParams(ctx)
	fee.MinGasMultiplier = sdkmath.LegacyZeroDec() // otherwise GasUsed is never below half the limit
	require.NoError(t, a.FeeMarketKeeper.SetParams(ctx, fee))
	r := &rig{t: t, a: a, ctx: ctx, ab: map[string]abi.ABI{}, deployer: common.HexToAddress("0xdE9107E40000000000000000000000000000dE91")}
	for _, s := range stakes {
		r.addVal(s, details)
	}
	r.endBlock()
	r.deploy()
	for _, v := range r.vals {
		r.register(v)
	}
	r.endBlock()
	return r
}

func (r *rig) fund(a common.Address, steem int64) {
	c := sdk.NewCoins(sdk.NewCoin("asteem", sdkmath.NewIntFromBigInt(whole(steem))))
	require.NoError(r.t, r.a.BankKeeper.MintCoins(r.ctx, "steembridge", c))
	require.NoError(r.t, r.a.BankKeeper.SendCoinsFromModuleToAccount(r.ctx, "steembridge", a.Bytes(), c))
}

func newID() (*ecdsa.PrivateKey, common.Address) {
	k, _ := crypto.GenerateKey()
	return k, crypto.PubkeyToAddress(k.PublicKey)
}

// addVal creates a validator through x/staking's own message server.
func (r *rig) addVal(stake int64, details string) rtVal {
	var v rtVal
	v.op, v.opA = newID()
	v.bridge, v.brA = newID()
	r.fund(v.opA, stake+10)
	d := stakingtypes.Description{Moniker: fmt.Sprintf("val%d", len(r.vals)), Details: details}
	if details != "" { // the longest texts x/staking allows
		d.Identity, d.Website, d.SecurityContact = strings.Repeat("i", 3000), strings.Repeat("w", 140), strings.Repeat("s", 140)
	}
	amount := sdkmath.NewIntFromBigInt(whole(stake))
	if stake == 0 {
		amount = sdkmath.OneInt() // 1 asteem is enough for a validator that isn't bonded
	}
	msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(v.opA.Bytes()).String(), ed25519.GenPrivKey().PubKey(),
		sdk.NewCoin("asteem", amount), d,
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)), sdkmath.OneInt())
	require.NoError(r.t, err)
	_, err = stakingkeeper.NewMsgServerImpl(r.a.StakingKeeper).CreateValidator(r.ctx, msg)
	require.NoError(r.t, err)
	r.vals = append(r.vals, v)
	return v
}

func (r *rig) endBlock() {
	_, err := r.a.StakingKeeper.EndBlocker(r.ctx)
	require.NoError(r.t, err)
	r.wait(6 * time.Second)
}

func (r *rig) wait(d time.Duration) {
	r.ctx = r.ctx.WithBlockTime(r.ctx.BlockTime().Add(d)).WithBlockHeight(r.ctx.BlockHeight() + int64(d/(6*time.Second)))
}

// tx runs one EVM transaction as a block would.
func (r *rig) tx(from common.Address, to *common.Address, value *big.Int, data []byte, commit bool) (*evmtypes.MsgEthereumTxResponse, error) {
	if value == nil {
		value = new(big.Int)
	}
	return r.txGas(from, to, value, data, commit, txCap)
}

func (r *rig) txGas(from common.Address, to *common.Address, value *big.Int, data []byte, commit bool, limit uint64) (*evmtypes.MsgEthereumTxResponse, error) {
	// Like the ante handler's BuildEvmExecutionCtx: a fresh gas meter, and store access costs no Cosmos gas.
	ctx, write := r.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()).WithKVGasConfig(storetypes.GasConfig{}).WithTransientKVGasConfig(storetypes.GasConfig{}).CacheContext()
	nonce, _ := r.a.AuthKeeper.GetSequence(ctx, from.Bytes())
	msg := core.Message{From: from, To: to, Nonce: nonce, Value: value, GasLimit: limit, GasPrice: new(big.Int), GasTipCap: new(big.Int), GasFeeCap: new(big.Int), Data: data}
	res, err := r.a.EVMKeeper.ApplyMessage(ctx, statedb.New(ctx, r.a.EVMKeeper, statedb.NewEmptyTxConfig()), msg, nil, commit, false, false)
	if err == nil && !res.Failed() && commit {
		write()
	}
	return res, err
}

// need is the smallest gas limit a call works with, even above the cap, or 0 if none does. It is a little more than the
// gas used, because of refunds and the 1/64 kept back at each call.
func (r *rig) need(from, to common.Address, contract, method string, args ...any) uint64 {
	data, err := r.ab[contract].Pack(method, args...)
	require.NoError(r.t, err)
	works := func(limit uint64) bool {
		res, err := r.txGas(from, &to, new(big.Int), data, false, limit)
		return err == nil && !res.Failed()
	}
	lo, hi := uint64(20_000), uint64(1<<28)
	if !works(hi) {
		return 0
	}
	for hi-lo > 2000 {
		if mid := (lo + hi) / 2; works(mid) {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi
}

func (r *rig) call(from, to common.Address, value *big.Int, contract, method string, args ...any) (*evmtypes.MsgEthereumTxResponse, error) {
	data, err := r.ab[contract].Pack(method, args...)
	require.NoError(r.t, err)
	return r.tx(from, &to, value, data, true)
}

func (r *rig) why(res *evmtypes.MsgEthereumTxResponse) string {
	if !res.Failed() {
		return "ok"
	}
	if len(res.Ret) >= 4 {
		for _, a := range r.ab {
			for _, e := range a.Errors {
				if [4]byte(e.ID[:4]) == [4]byte(res.Ret[:4]) {
					return e.Name
				}
			}
		}
		if s, err := abi.UnpackRevert(res.Ret); err == nil {
			return s
		}
	}
	return res.VmError
}

func (r *rig) must(from, to common.Address, value *big.Int, contract, method string, args ...any) *evmtypes.MsgEthereumTxResponse {
	r.t.Helper()
	res, err := r.call(from, to, value, contract, method, args...)
	require.NoError(r.t, err)
	require.False(r.t, res.Failed(), "%s: %s", method, r.why(res))
	return res
}

func view[T any](r *rig, to common.Address, contract, method string, args ...any) T {
	r.t.Helper()
	data, err := r.ab[contract].Pack(method, args...)
	require.NoError(r.t, err)
	res, err := r.tx(common.Address{1}, &to, nil, data, false)
	require.NoError(r.t, err)
	require.False(r.t, res.Failed(), "%s: %s", method, r.why(res))
	out, err := r.ab[contract].Unpack(method, res.Ret)
	require.NoError(r.t, err)
	return *abi.ConvertType(out[0], new(T)).(*T)
}

func (r *rig) create(name string, args ...any) common.Address {
	a, code := r.artifact(name)
	in, err := a.Pack("", args...)
	require.NoError(r.t, err)
	nonce, _ := r.a.AuthKeeper.GetSequence(r.ctx, r.deployer.Bytes())
	res, err := r.tx(r.deployer, nil, nil, append(code, in...), true)
	require.NoError(r.t, err)
	require.False(r.t, res.Failed(), "%s: %s", name, r.why(res))
	return crypto.CreateAddress(r.deployer, nonce)
}

// deploy follows tool/main.go, with mainnet's waits.
func (r *rig) deploy() {
	r.fund(r.deployer, 1)
	files := map[string]string{"custody": "SvmBridgeCustody", "tokens": "SvmBridgeTokens", "fees": "SvmBridgeFees", "sets": "SvmBridgeSets",
		"rpcs": "SvmBridgeRpcs", "votes": "SvmBridgeVotes", "hub": "SvmBridgeHub"}
	order := []string{"custody", "tokens", "fees", "sets", "rpcs", "votes", "hub"}
	code := map[string]common.Address{}
	for _, n := range order {
		r.ab[n], _ = r.artifact(files[n])
		code[n] = r.create(files[n])
	}
	n, err := r.a.AuthKeeper.GetSequence(r.ctx, r.deployer.Bytes())
	require.NoError(r.t, err)
	for i, a := range []*common.Address{&r.custody, &r.tokens, &r.fees, &r.sets, &r.rpcs, &r.votes, &r.hub} {
		*a = crypto.CreateAddress(r.deployer, n+uint64(i))
	}
	r.minter, r.vault = common.HexToAddress("0x1111111111111111111111111111111111111111"), common.HexToAddress("0x2222222222222222222222222222222222222222")
	proxy := func(name string, upgrader common.Address, args ...any) {
		in, err := r.ab[name].Pack("init", args...)
		require.NoError(r.t, err)
		r.create("BridgeProxy", code[name], upgrader, govAddr, in)
	}
	list := []evmbridge.Token{
		{ChainId: app.EVMChainID, Decimals: 18, Name: "STEEM", Symbol: "STEEM", Cap: maxAmount, DailyLimit: maxAmount, MinAmount: whole(1)},
		{ChainId: app.EVMChainID, Token: sbdAddr, Decimals: 18, Name: "Steem Backed Dollars", Symbol: "SBD", Cap: maxAmount, DailyLimit: maxAmount, MinAmount: big.NewInt(1e17)},
	}
	type rule struct {
		Feed [32]byte
		Rate *big.Int
	}
	feed := func(s string) (b [32]byte) { copy(b[:], s); return }
	limits := []*big.Int{maxAmount, maxAmount}
	delay := big.NewInt(48 * 3600)
	proxy("custody", r.hub, r.hub, govAddr, delay, []common.Address{{}, sbdAddr}, limits, limits)
	proxy("tokens", r.hub, r.hub, r.custody, uint64(56), r.vault, list, []rule{{feed("STEEM/USD_External"), whole(1)}, {feed("SBD/USD_External"), whole(1)}}, whole(5))
	proxy("fees", r.hub, r.hub, common.HexToAddress("0x3d99EEeC9AdffE404d99369507F760291Ff4Aa7B"), big.NewInt(10), big.NewInt(4e17))
	proxy("sets", r.hub, r.hub, big.NewInt(14400))
	proxy("rpcs", r.hub, r.hub, []evmbridge.RPC{{Provider: "a", Url: "https://a.example", Active: true}, {Provider: "b", Url: "https://b.example", Active: true}, {Provider: "c", Url: "https://c.example", Active: true}})
	proxy("votes", r.hub, r.hub, r.custody, r.sets, r.rpcs, r.tokens, delay, delay)
	proxy("hub", common.Address{}, struct {
		Custody, Sets, Rpcs, Tokens, FeeBook, Votes, Gov common.Address
		RemoteChainId                                    uint64
		Minter                                           common.Address
		UnpauseDelay, SetInterval, MessengerMinBalance   *big.Int
	}{r.custody, r.sets, r.rpcs, r.tokens, r.fees, r.votes, govAddr, 56, r.minter, delay, big.NewInt(24 * 3600), big.NewInt(5e15)})
}

func (r *rig) register(v rtVal) {
	d := evmbridge.Digest(evmbridge.HubDomain(app.EVMChainID, r.hub), evmbridge.HashRegister(v.opA, v.brA, new(big.Int)))
	s, err := evmbridge.SignDigest(v.op, d)
	require.NoError(r.t, err)
	r.must(v.brA, r.sets, nil, "sets", "registerBridgeKey", v.opA, s.V, s.R, s.S)
}

func (r *rig) active() evmbridge.SetData {
	return view[evmbridge.SetData](r, r.sets, "sets", "getSet", view[[32]byte](r, r.sets, "sets", "activeHash"))
}

// updateSet does a whole set update, signed and confirmed by the validators in `by`.
func (r *rig) updateSet(by []rtVal) (started uint64) {
	res := r.must(by[0].brA, r.hub, nil, "hub", "startSetUpdate")
	pending := view[[32]byte](r, r.sets, "sets", "pendingHash")
	set := view[evmbridge.SetData](r, r.sets, "sets", "getSet", pending)
	d := evmbridge.Digest(evmbridge.MinterDomain(56, r.minter), evmbridge.HashSet(evmbridge.ValidatorSet{Nonce: set.Nonce, Signers: set.Signers, Weights: set.Weights}))
	for _, v := range by {
		s, err := evmbridge.SignDigest(v.bridge, d)
		require.NoError(r.t, err)
		r.must(v.brA, r.hub, nil, "hub", "signSet", pending, s)
	}
	for _, v := range by {
		if view[[32]byte](r, r.sets, "sets", "activeHash") == pending {
			break
		}
		r.must(v.brA, r.hub, nil, "hub", "confirmSetUpdate", pending, by[0].opA)
	}
	require.Equal(r.t, pending, view[[32]byte](r, r.sets, "sets", "activeHash"))
	return res.GasUsed
}

func (r *rig) leave(v rtVal, stake int64) {
	_, err := stakingkeeper.NewMsgServerImpl(r.a.StakingKeeper).Undelegate(r.ctx, stakingtypes.NewMsgUndelegate(
		sdk.AccAddress(v.opA.Bytes()).String(), sdk.ValAddress(v.opA.Bytes()).String(), sdk.NewCoin("asteem", sdkmath.NewIntFromBigInt(whole(stake)))))
	require.NoError(r.t, err)
}

var mainnetLike = []int64{24000, 23000, 21000, 18000, 14000}

func (r *rig) price(pair, usd string) {
	require.NoError(r.t, r.a.OracleDataKeeper.ExchangeRate.Set(r.ctx, pair, datatypes.ExchangeRate{Pair: pair,
		Rate: sdkmath.LegacyMustNewDecFromStr(usd), UpdateEpoch: 1, UpdateTime: r.ctx.BlockTime().Unix()}))
}

// wrapper is a contract that calls 0x902 `n` times without data, then forwards call data 32.. with its value to the
// address in the first word.
func (r *rig) wrapper(n byte) common.Address {
	run := []byte{
		0x60, n, // PUSH1 n
		0x5b,                                                 // loop:
		0x5f, 0x5f, 0x5f, 0x5f, 0x61, 0x09, 0x02, 0x5a, 0xfa, // STATICCALL(gas, 0x902, 0, 0, 0, 0)
		0x50,                         // POP
		0x60, 0x01, 0x90, 0x03, 0x80, // n = n - 1; DUP1
		0x60, 0x02, 0x57, // JUMPI loop
		0x50,
		0x60, 0x20, 0x36, 0x03, 0x80, // len = calldatasize - 32, twice
		0x60, 0x20, 0x5f, 0x37, // CALLDATACOPY(0, 32, len)
		0x5f, 0x5f, 0x91, 0x5f, 0x34, 0x5f, 0x35, 0x5a, 0xf1, // CALL(gas, calldata[0], value, 0, len, 0, 0)
		0x3d, 0x5f, 0x5f, 0x3e, // RETURNDATACOPY
		0x60, 0x00, 0x57, // placeholder, patched below
	}
	run = run[:len(run)-3]
	ok := byte(len(run) + 6)
	run = append(run, 0x60, ok, 0x57, 0x3d, 0x5f, 0xfd, 0x5b, 0x3d, 0x5f, 0xf3)
	deploy := append([]byte{0x60, byte(len(run)), 0x80, 0x60, 0x09, 0x5f, 0x39, 0x5f, 0xf3}, run...)
	nonce, _ := r.a.AuthKeeper.GetSequence(r.ctx, r.deployer.Bytes())
	res, err := r.tx(r.deployer, nil, nil, deploy, true)
	require.NoError(r.t, err)
	require.False(r.t, res.Failed(), r.why(res))
	return crypto.CreateAddress(r.deployer, nonce)
}

// H-7 of the second audit: SteemVM refuses more than 20 precompile calls in one transaction, and every member of the
// set that isn't bonded any more used to cost one. An outsider could stop every set update by leaving with 20 validators.
func TestSetUpdateAfterManyMembersLeft(t *testing.T) {
	require.EqualValues(t, 20, evmtypes.MaxPrecompileCalls)
	for _, leavers := range []int{8, 20, 40} {
		t.Run(fmt.Sprint(leavers), func(t *testing.T) {
			r := newRig(t, mainnetLike, "")
			honest := slices.Clone(r.vals)
			var others []rtVal
			for range leavers {
				others = append(others, r.addVal(30, "")) // enough for a few points of weight each
			}
			r.endBlock()
			r.wait(49 * time.Hour)
			r.updateSet(honest)
			require.GreaterOrEqual(t, len(r.active().Signers), len(honest)+leavers)
			for _, v := range others {
				r.leave(v, 30)
			}
			r.endBlock()
			r.wait(49 * time.Hour)
			need := r.need(honest[0].brA, r.hub, "hub", "startSetUpdate")
			r.updateSet(honest)
			for _, op := range r.active().Operators {
				require.False(t, slices.ContainsFunc(others, func(v rtVal) bool { return v.opA == op }), "a validator that left is still in the set")
			}
			t.Logf("%d members left at once: startSetUpdate needs %d gas, %.1f%% of the cap", leavers, need, float64(need)/txCap*100)
		})
	}
}

// L-16: using up the precompile calls makes the price read fail. The $5 minimum then has to refuse the transfer.
func TestDollarMinimumCantBeSkipped(t *testing.T) {
	r := newRig(t, mainnetLike, "")
	r.price("STEEM/USD_External", "0.0394")
	user := common.HexToAddress("0xA11ce00000000000000000000000000000000001")
	r.fund(user, 1000)
	require.Equal(t, 1, view[*big.Int](r, r.tokens, "tokens", "minimumOf", uint32(0)).Cmp(whole(126)))
	through := func(n byte, amount *big.Int) string {
		fee := big.NewInt(4e17)
		out, err := r.ab["hub"].Pack("bridgeOut", uint32(0), user, amount, fee)
		require.NoError(t, err)
		w := r.wrapper(n)
		res, err := r.tx(user, &w, new(big.Int).Add(amount, fee), append(common.LeftPadBytes(r.hub[:], 32), out...), true)
		require.NoError(t, err)
		return r.why(res)
	}
	require.Equal(t, "TooSmall", through(1, whole(1)))
	require.Equal(t, "TooSmall", through(19, whole(1)))
	require.Equal(t, "NoPrice", through(20, whole(1)))
	require.Equal(t, "ok", through(19, whole(200)))
	require.EqualValues(t, 1, view[*big.Int](r, r.custody, "custody", "lastId").Uint64())
}

// H-8: SteemVM credits balances when a transaction ends, and refuses module accounts there. The payout fails as a whole,
// after a simulation that says it works. That's why oracles skip these recipients.
func TestModuleAccountsCantBePaid(t *testing.T) {
	r := newRig(t, mainnetLike, "")
	r.price("STEEM/USD_External", "0.0394")
	user := common.HexToAddress("0xA11ce00000000000000000000000000000000001")
	r.fund(user, 1000)
	r.must(user, r.hub, new(big.Int).Add(whole(500), big.NewInt(4e17)), "hub", "bridgeOut", uint32(0), user, whole(500), big.NewInt(4e17))
	to, n := common.BytesToAddress(authtypes.NewModuleAddress("fee_collector")), big.NewInt(1)
	for _, v := range r.vals {
		if view[evmbridge.ReturnState](r, r.hub, "hub", "returnState", r.minter, n).FinalizedAt == 0 {
			r.must(v.brA, r.hub, nil, "hub", "confirmReturns", []evmbridge.ReturnFact{{Minter: r.minter, Number: n, Sender: user, To: to, Amount: whole(1)}})
		}
	}
	data, _ := r.ab["hub"].Pack("payOut", r.minter, n)
	sim, err := r.tx(r.vals[0].brA, &r.hub, nil, data, false)
	require.NoError(t, err)
	require.False(t, sim.Failed())
	_, err = r.tx(r.vals[0].brA, &r.hub, nil, data, true)
	require.ErrorContains(t, err, "not allowed to receive funds")
	require.False(t, view[evmbridge.ReturnState](r, r.hub, "hub", "returnState", r.minter, n).Paid)
}

// M-18: everything fits in a transaction with every validator slot of the chain taken, and with the longest possible
// descriptions, which the staking precompile reads too.
func TestGasWithManyValidators(t *testing.T) {
	const roomy = txCap / 8 * 7
	for _, long := range []string{"", strings.Repeat("d", 280)} {
		for _, n := range []int{13, 50, 100} {
			t.Run(fmt.Sprintf("%d validators, long descriptions %t", n, long != ""), func(t *testing.T) {
				// Four big ones, so few signatures are needed. The app's own first validator is bonded too, so n-2 of
				// ours start and one joins.
				var stakes []int64
				for i := range n - 2 {
					stakes = append(stakes, 200)
					if i < 4 {
						stakes[i] = 20000
					}
				}
				r := newRigUnstarted(t, stakes, long)
				honest := slices.Clone(r.vals[:4])
				first := honest[0].brA
				show := func(what string, need uint64) {
					t.Logf("%3d validators  %-15s needs %9d gas, %5.1f%% of the cap", n, what, need, float64(need)/txCap*100)
					require.NotZero(t, need, what)
					require.Less(t, need, uint64(roomy), what)
				}
				show("start", r.need(first, r.hub, "hub", "start"))
				r.must(first, r.hub, nil, "hub", "start")
				r.addVal(1500, long)
				r.endBlock()
				r.wait(49 * time.Hour)
				show("startSetUpdate", r.need(first, r.hub, "hub", "startSetUpdate"))
				r.updateSet(honest)
				require.Len(t, r.active().Signers, min(n, 50))
				for i, v := range honest {
					if i == 3 {
						show("reportFee", r.need(v.brA, r.fees, "fees", "reportFee", big.NewInt(5e17)))
					}
					r.must(v.brA, r.fees, nil, "fees", "reportFee", big.NewInt(4e17+int64(i)))
				}
				r.vote(honest, evmbridge.KindUnpause)
				show("propose pause", r.need(first, r.votes, "votes", "propose", evmbridge.KindPause, common.Address{}, new(big.Int)))
				show("the same, op", r.need(honest[0].opA, r.votes, "votes", "propose", evmbridge.KindPause, common.Address{}, new(big.Int)))
				r.vote(honest, evmbridge.KindPause)
			})
		}
	}
}

// M-19, still open: the staking precompile reads every validator record of the chain, also those that never were bonded.
// This measures how many it takes. The chain itself will provide the list in v0.0.9b.
func TestUnbondedValidatorsMakeSetUpdatesDearer(t *testing.T) {
	r := newRig(t, mainnetLike, "")
	r.addVal(1500, "")
	r.endBlock()
	r.wait(49 * time.Hour)
	who := r.vals[0].brA
	before := r.need(who, r.hub, "hub", "startSetUpdate")
	const more = 400
	for range more {
		r.addVal(0, strings.Repeat("d", 280))
	}
	r.endBlock()
	after := r.need(who, r.hub, "hub", "startSetUpdate")
	each := (after - before) / more
	t.Logf("%d gas, and %d more for each unbonded validator with long descriptions: room for about %d", before, each, (txCap-before)/each)
	require.Less(t, after, uint64(txCap))
}

// Command bridgetool deploys the bridge contracts to both chains and, on a
// testnet, makes the keys and sends test transfers.
//
//	bridgetool keys   <dir>                      make testnet keys and the node plan
//	bridgetool deploy <dir>                      custody and hub on SteemVM
//	bridgetool minter <dir>                      start the hub, then the contract on the other chain
//	bridgetool out    <dir> <steem|sbd> <amount> <fee>
//	bridgetool back   <dir> <steem|sbd> <amount>
//	bridgetool gas    <dir> <validator> <amount> [back]
//	bridgetool stake  <dir> <validator> <amount> give a validator more stake
//	bridgetool attack <dir>                      strangers call everything they shouldn't
//	bridgetool drill  <dir>                      a thief with 75% of the keys mints until stopped
//	bridgetool show   <dir>
//
// <dir> holds config.json, keys.json and deploy.json. The deployer's key comes
// from TESTNET_DEPLOYER_KEY and is never printed. The deployer keeps no rights.
package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"steemvm/oracle/go/evmbridge"
)

// Config describes one deployment.
type Config struct {
	LocalRPC      string    `json:"local_rpc"`
	RemoteRPC     string    `json:"remote_rpc"`
	RemoteChainID uint64    `json:"remote_chain_id"`
	Contracts     string    `json:"contracts"` // forge's out directory
	Caps          [2]string `json:"caps"`
	DailyLimits   [2]string `json:"daily_limits"`
	MinAmounts    [2]string `json:"min_amounts"`
	RaiseDelay    int64     `json:"raise_delay"` // seconds
	UnpauseDelay  int64     `json:"unpause_delay"`
	MigrateDelay  int64     `json:"migrate_delay"`
	SetInterval   int64     `json:"set_interval"`
	JailGrace     int64     `json:"jail_grace_blocks"`
	RelayerMin    string    `json:"relayer_min_balance"`
	RelayReward   string    `json:"relay_reward"`
	Rewards       string    `json:"rewards"`
	RPCs          []struct {
		Provider string `json:"provider"`
		URL      string `json:"url"`
	} `json:"rpcs"`
	Stakes []string `json:"stakes"` // testnet only
}

type keys struct {
	Validators []validatorKeys `json:"validators"`
	User       string          `json:"user"`
	Stranger   string          `json:"stranger"`
}

type validatorKeys struct {
	Name     string         `json:"name"`
	Operator string         `json:"operator"`
	Bridge   string         `json:"bridge"`
	Address  common.Address `json:"address"`
	NodeID   string         `json:"node_id"`
}

type deployment struct {
	Hub          common.Address    `json:"hub"`
	Custody      common.Address    `json:"custody"`
	Minter       common.Address    `json:"minter"`
	Tokens       [2]common.Address `json:"tokens"`
	RemoteNonce  uint64            `json:"remote_nonce"`
	Transactions []string          `json:"transactions"`
}

var (
	ctx     = context.Background()
	staking = common.HexToAddress("0x0000000000000000000000000000000000000800")
	sbd     = common.HexToAddress("0x0000000000000000000000000000000000000901")
	gov     = common.HexToAddress("0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2")
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: bridgetool <keys|deploy|minter|out|back|gas|stake|again|attack|drill|show> <dir> …")
	}
	sdk.GetConfig().SetBech32PrefixForAccount("steem", "steempub")
	cmd, dir, args := args[0], args[1], args[2:]
	var c Config
	if err := load(dir, "config.json", &c); err != nil {
		return err
	}
	t := &tool{dir: dir, cfg: c}
	need := map[string]int{"out": 3, "back": 2, "gas": 2, "stake": 2, "again": 1}[cmd]
	if len(args) < need {
		return fmt.Errorf("%s needs %d more argument(s)", cmd, need)
	}
	if cmd == "keys" {
		return t.makeKeys()
	}
	if err := t.open(); err != nil {
		return err
	}
	switch cmd {
	case "deploy":
		return t.deploy()
	case "minter":
		return t.minter()
	case "out":
		return t.out(args[0], args[1], args[2])
	case "back":
		return t.back(args[0], args[1])
	case "gas":
		return t.gas(args[0], args[1], len(args) > 2)
	case "stake":
		return t.stake(args[0], args[1])
	case "again":
		return t.again(args[0])
	case "attack":
		return t.attack()
	case "drill":
		return t.drill()
	case "show":
		return t.show()
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func load(dir, name string, v any) error {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func save(dir, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o600)
}

func units(s string) *big.Int {
	v, err := evmbridge.ParseUnits(s)
	if err != nil {
		panic(err)
	}
	return v
}

// ------------------------------------------------------------------ keys

func newKey() (string, common.Address) {
	k, err := crypto.GenerateKey()
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(crypto.FromECDSA(k)), crypto.PubkeyToAddress(k.PublicKey)
}

func bech(a common.Address) string { return sdk.AccAddress(a[:]).String() }

// makeKeys writes each validator's keys and node identity, and the plan for
// `steemvmd in-place-testnet`.
func (t *tool) makeKeys() error {
	if _, err := os.Stat(filepath.Join(t.dir, "keys.json")); err == nil {
		return errors.New("keys.json exists already")
	}
	deployer, err := deployerKey()
	if err != nil {
		return err
	}
	type val struct {
		Moniker string `json:"moniker"`
		Address string `json:"address"`
		PubKey  string `json:"pubkey"`
		Stake   string `json:"stake"`
	}
	type acc struct {
		Address string `json:"address"`
		Coins   string `json:"coins"`
	}
	plan := struct {
		Validators []val `json:"validators"`
		Accounts   []acc `json:"accounts"`
	}{}
	coins := func(steem, sbd string) string {
		if sbd == "0" {
			return units(steem).String() + "asteem"
		}
		return units(sbd).String() + "asbd," + units(steem).String() + "asteem"
	}
	var k keys
	var peers []string
	for i, stake := range t.cfg.Stakes {
		name := fmt.Sprintf("bridgeval%d", i+1)
		home := filepath.Join(t.dir, fmt.Sprintf("node%d", i+1))
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
		pv := privval.GenFilePV(filepath.Join(home, "priv_validator_key.json"), filepath.Join(home, "priv_validator_state.json"))
		pv.Save()
		nk, err := p2p.LoadOrGenNodeKey(filepath.Join(home, "node_key.json"))
		if err != nil {
			return err
		}
		pub, err := pv.GetPubKey()
		if err != nil {
			return err
		}
		v := validatorKeys{Name: name, NodeID: string(nk.ID())}
		var bridge common.Address
		v.Operator, v.Address = newKey()
		v.Bridge, bridge = newKey()
		k.Validators = append(k.Validators, v)
		peers = append(peers, fmt.Sprintf("%s@node%d:26656", v.NodeID, i+1))
		plan.Validators = append(plan.Validators, val{name, bech(v.Address), base64.StdEncoding.EncodeToString(pub.Bytes()), units(stake).String()})
		plan.Accounts = append(plan.Accounts, acc{bech(v.Address), coins("1000", "0")}, acc{bech(bridge), coins("10", "0")})
		env := fmt.Sprintf("ORACLE_PRIVATE_KEY=%s\nORACLE_BRIDGE_KEY=%s\nORACLE_NODE_EVM_RPC=http://node%d:8545\n", v.Operator, v.Bridge, i+1)
		if err := os.WriteFile(filepath.Join(t.dir, fmt.Sprintf("oracle%d.env", i+1)), []byte(env), 0o600); err != nil {
			return err
		}
	}
	var user common.Address
	k.User, user = newKey()
	stranger := common.Address{}
	k.Stranger, stranger = newKey()
	plan.Accounts = append(plan.Accounts, acc{bech(user), coins("100000", "1000")}, acc{bech(stranger), coins("1000", "10")},
		acc{bech(crypto.PubkeyToAddress(deployer.PublicKey)), coins("100000", "0")})
	if err := save(t.dir, "plan.json", plan); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(t.dir, "peers"), []byte(strings.Join(peers, ",")), 0o600); err != nil {
		return err
	}
	fmt.Println("operator of the first validator:", sdk.MustBech32ifyAddressBytes("steemvaloper", k.Validators[0].Address[:]))
	if err := os.WriteFile(filepath.Join(t.dir, "valoper1"), []byte(sdk.MustBech32ifyAddressBytes("steemvaloper", k.Validators[0].Address[:])), 0o600); err != nil {
		return err
	}
	return save(t.dir, "keys.json", k)
}

func deployerKey() (*ecdsa.PrivateKey, error) {
	k, err := crypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(os.Getenv("TESTNET_DEPLOYER_KEY")), "0x"))
	if err != nil {
		return nil, errors.New("TESTNET_DEPLOYER_KEY is missing or not a private key")
	}
	return k, nil
}

// ---------------------------------------------------------------- transactions

type chain struct {
	c    *ethclient.Client
	id   *big.Int
	name string
}

func dial(name, url string) (chain, error) {
	c, err := ethclient.Dial(url)
	if err != nil {
		return chain{}, err
	}
	id, err := c.ChainID(ctx)
	return chain{c, id, name}, err
}

func (c chain) send(key *ecdsa.PrivateKey, to *common.Address, value *big.Int, data []byte) (*types.Receipt, error) {
	from := crypto.PubkeyToAddress(key.PublicKey)
	gas, err := c.c.EstimateGas(ctx, ethereum.CallMsg{From: from, To: to, Value: value, Data: data})
	if err != nil {
		return nil, reason(err)
	}
	price, err := c.c.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}
	price.Mul(price, big.NewInt(5)).Div(price, big.NewInt(4))
	nonce, err := c.c.PendingNonceAt(ctx, from)
	if err != nil {
		return nil, err
	}
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(c.id), &types.LegacyTx{
		Nonce: nonce, GasPrice: price, Gas: gas + gas/5, To: to, Value: value, Data: data,
	})
	if err != nil {
		return nil, err
	}
	if err := c.c.SendTransaction(ctx, tx); err != nil {
		return nil, err
	}
	for i := 0; i < 180; i++ {
		if r, err := c.c.TransactionReceipt(ctx, tx.Hash()); err == nil {
			if r.Status != 1 {
				return r, fmt.Errorf("%s: transaction %s failed", c.name, tx.Hash())
			}
			fmt.Printf("%s tx %s, block %s, gas %d\n", c.name, tx.Hash(), r.BlockNumber, r.GasUsed)
			return r, nil
		}
		time.Sleep(time.Second)
	}
	return nil, fmt.Errorf("%s: transaction %s not mined", c.name, tx.Hash())
}

func reason(err error) error {
	if de, ok := err.(interface{ ErrorData() any }); ok && de.ErrorData() != nil {
		return fmt.Errorf("%w (%s)", err, evmbridge.ErrorName(err))
	}
	return err
}

type tool struct {
	dir           string
	cfg           Config
	keys          keys
	dep           deployment
	local, remote chain
}

func (t *tool) open() error {
	if err := load(t.dir, "keys.json", &t.keys); err != nil {
		return err
	}
	if err := load(t.dir, "deploy.json", &t.dep); err != nil && !os.IsNotExist(err) {
		return err
	}
	var err error
	if t.local, err = dial("steemvm", t.cfg.LocalRPC); err != nil {
		return err
	}
	if t.remote, err = dial("remote", t.cfg.RemoteRPC); err != nil {
		return err
	}
	if t.local.id.Uint64() == 81630 || t.remote.id.Uint64() != t.cfg.RemoteChainID {
		return fmt.Errorf("wrong chains: %s and %s", t.local.id, t.remote.id)
	}
	return nil
}

type artifact struct {
	ABI      abi.ABI
	Bytecode []byte
}

func (t *tool) artifact(file, name string) (artifact, error) {
	b, err := os.ReadFile(filepath.Join(t.cfg.Contracts, file+".sol", name+".json"))
	if err != nil {
		return artifact{}, err
	}
	var raw struct {
		ABI      abi.ABI `json:"abi"`
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return artifact{}, err
	}
	return artifact{raw.ABI, common.FromHex(raw.Bytecode.Object)}, nil
}

func (t *tool) create(c chain, key *ecdsa.PrivateKey, name string, want common.Address, args ...any) error {
	a, err := t.artifact(name, name)
	if err != nil {
		return err
	}
	in, err := a.ABI.Pack("", args...)
	if err != nil {
		return err
	}
	r, err := c.send(key, nil, nil, append(a.Bytecode, in...))
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if r.ContractAddress != want {
		return fmt.Errorf("%s landed at %s, expected %s", name, r.ContractAddress, want)
	}
	fmt.Printf("%s %s\n", name, want)
	t.dep.Transactions = append(t.dep.Transactions, fmt.Sprintf("%s %s", name, r.TxHash))
	return nil
}

// deploy puts custody and the hub on SteemVM. Each needs the other's address, and
// the hub needs the other chain's, so all are worked out first.
func (t *tool) deploy() error {
	if t.dep.Hub != (common.Address{}) {
		return errors.New("deploy.json exists: already deployed")
	}
	key, err := deployerKey()
	if err != nil {
		return err
	}
	me := crypto.PubkeyToAddress(key.PublicKey)
	n, err := t.local.c.PendingNonceAt(ctx, me)
	if err != nil {
		return err
	}
	if t.dep.RemoteNonce, err = t.remote.c.PendingNonceAt(ctx, me); err != nil {
		return err
	}
	t.dep.Custody, t.dep.Hub = crypto.CreateAddress(me, n), crypto.CreateAddress(me, n+1)
	t.dep.Minter = crypto.CreateAddress(me, t.dep.RemoteNonce)
	t.dep.Tokens = [2]common.Address{crypto.CreateAddress(t.dep.Minter, 1), crypto.CreateAddress(t.dep.Minter, 2)}
	pair := func(s [2]string) [2]*big.Int { return [2]*big.Int{units(s[0]), units(s[1])} }
	if err := t.create(t.local, key, "SvmBridgeCustody", t.dep.Custody, t.dep.Hub, gov, sbd,
		big.NewInt(t.cfg.RaiseDelay), pair(t.cfg.Caps), pair(t.cfg.DailyLimits)); err != nil {
		return err
	}
	type hubConfig struct {
		Custody, Gov    common.Address
		RemoteChainId   uint64 //nolint:revive,staticcheck // ABI name
		Minter          common.Address
		RemoteTokens    [2]common.Address
		MinAmounts      [2]*big.Int
		RaiseDelay      *big.Int
		UnpauseDelay    *big.Int
		SetInterval     *big.Int
		JailGraceBlocks *big.Int

		RelayerMinBalance *big.Int
		RelayReward       *big.Int
	}
	var rpcs []evmbridge.RPC
	for _, r := range t.cfg.RPCs {
		rpcs = append(rpcs, evmbridge.RPC{Provider: r.Provider, Url: r.URL, Active: true})
	}
	if err := t.create(t.local, key, "SvmBridgeHub", t.dep.Hub, hubConfig{
		Custody: t.dep.Custody, Gov: gov, RemoteChainId: t.cfg.RemoteChainID, Minter: t.dep.Minter,
		RemoteTokens: t.dep.Tokens, MinAmounts: pair(t.cfg.MinAmounts), RaiseDelay: big.NewInt(t.cfg.RaiseDelay),
		UnpauseDelay: big.NewInt(t.cfg.UnpauseDelay), SetInterval: big.NewInt(t.cfg.SetInterval),
		JailGraceBlocks: big.NewInt(t.cfg.JailGrace), RelayerMinBalance: units(t.cfg.RelayerMin), RelayReward: units(t.cfg.RelayReward),
	}, rpcs); err != nil {
		return err
	}
	return save(t.dir, "deploy.json", t.dep)
}

func key(hexKey string) *ecdsa.PrivateKey {
	k, err := crypto.HexToECDSA(hexKey)
	if err != nil {
		panic("bad key in keys.json")
	}
	return k
}

func (t *tool) hub(k *ecdsa.PrivateKey) (*evmbridge.Hub, error) {
	return evmbridge.OpenHub(ctx, t.cfg.LocalRPC, t.dep.Hub, k)
}

// minter starts the hub once enough stake has registered, then deploys the
// other chain's contract with exactly that validator set.
func (t *tool) minter() error {
	dk, err := deployerKey()
	if err != nil {
		return err
	}
	if n, err := t.remote.c.PendingNonceAt(ctx, crypto.PubkeyToAddress(dk.PublicKey)); err != nil || n != t.dep.RemoteNonce {
		return fmt.Errorf("the deployer's next nonce on the other chain is %d, the hub expects %d (%v)", n, t.dep.RemoteNonce, err)
	}
	bk := key(t.keys.Validators[0].Bridge)
	h, err := t.hub(bk)
	if err != nil {
		return err
	}
	hubABI := evmbridge.HubABI()
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	if v.Active.Nonce == 0 {
		data, _ := hubABI.Pack("start")
		if _, err := t.local.send(bk, &t.dep.Hub, nil, data); err != nil {
			return fmt.Errorf("start: %w", err)
		}
		if v, err = h.View(ctx); err != nil {
			return err
		}
	}
	type info struct{ Cap, DailyLimit, MinAmount *big.Int }
	var assets [2]info
	for i := range assets {
		assets[i] = info{units(t.cfg.Caps[i]), units(t.cfg.DailyLimits[i]), units(t.cfg.MinAmounts[i])}
	}
	if err := t.create(t.remote, dk, "BridgeMinter", t.dep.Minter,
		evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights},
		t.dep.Hub, t.dep.Custody, common.Address{}, [2]common.Address{}, assets,
		[3]*big.Int{big.NewInt(t.cfg.RaiseDelay), big.NewInt(t.cfg.UnpauseDelay), big.NewInt(t.cfg.MigrateDelay)}, []common.Address{}); err != nil {
		return err
	}
	data, _ := hubABI.Pack("fundRewards")
	if _, err := t.local.send(dk, &t.dep.Hub, units(t.cfg.Rewards), data); err != nil {
		return err
	}
	return save(t.dir, "deploy.json", t.dep)
}

// ------------------------------------------------------------------ transfers

func assetOf(s string) (uint8, error) {
	switch strings.ToLower(s) {
	case "steem":
		return 0, nil
	case "sbd":
		return 1, nil
	}
	return 0, fmt.Errorf("%q must be steem or sbd", s)
}

func (t *tool) out(asset, amount, fee string) error {
	a, err := assetOf(asset)
	if err != nil {
		return err
	}
	k := key(t.keys.User)
	me := crypto.PubkeyToAddress(k.PublicKey)
	value := units(fee)
	if a == 0 {
		value.Add(value, units(amount))
	} else {
		data, _ := evmbridge.TokenABI().Pack("approve", t.dep.Custody, units(amount))
		if _, err := t.local.send(k, &[]common.Address{sbd}[0], nil, data); err != nil {
			return err
		}
	}
	data, _ := evmbridge.HubABI().Pack("bridgeOut", a, me, units(amount), units(fee))
	_, err = t.local.send(k, &t.dep.Hub, value, data)
	return err
}

func (t *tool) back(asset, amount string) error {
	a, err := assetOf(asset)
	if err != nil {
		return err
	}
	k := key(t.keys.User)
	data, _ := evmbridge.MinterABI().Pack("returnTokens", a, units(amount), crypto.PubkeyToAddress(k.PublicKey))
	_, err = t.remote.send(k, &t.dep.Minter, nil, data)
	return err
}

func (t *tool) account(name string) (*ecdsa.PrivateKey, error) {
	if name == "user" {
		return key(t.keys.User), nil
	}
	if name == "stranger" {
		return key(t.keys.Stranger), nil
	}
	for _, v := range t.keys.Validators {
		if v.Name == name {
			return key(v.Operator), nil
		}
	}
	return nil, fmt.Errorf("no account %q", name)
}

// gas sends the other chain's gas coin from the deployer, or back to it.
func (t *tool) gas(name, amount string, back bool) error {
	dk, err := deployerKey()
	if err != nil {
		return err
	}
	k, err := t.account(name)
	if err != nil {
		return err
	}
	if back {
		dk, k = k, dk
	}
	to := crypto.PubkeyToAddress(k.PublicKey)
	_, err = t.remote.send(dk, &to, units(amount), nil)
	return err
}

const stakingABI = `[{"type":"function","name":"delegate","inputs":[{"name":"d","type":"address"},{"name":"v","type":"string"},{"name":"a","type":"uint256"}],"outputs":[{"type":"bool"}],"stateMutability":"nonpayable"}]`

func (t *tool) stake(name, amount string) error {
	for _, v := range t.keys.Validators {
		if v.Name != name {
			continue
		}
		a, _ := abi.JSON(strings.NewReader(stakingABI))
		k := key(t.keys.User)
		data, err := a.Pack("delegate", crypto.PubkeyToAddress(k.PublicKey), sdk.MustBech32ifyAddressBytes("steemvaloper", v.Address[:]), units(amount))
		if err != nil {
			return err
		}
		_, err = t.local.send(k, &staking, nil, data)
		return err
	}
	return fmt.Errorf("no validator %q", name)
}

// --------------------------------------------------------------------- checks

// attack calls every guarded function as a stranger and wants a refusal.
func (t *tool) attack() error {
	from := crypto.PubkeyToAddress(key(t.keys.Stranger).PublicKey)
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return err
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	set := evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights}
	one, sigs := big.NewInt(1), []evmbridge.Sig{}
	sig := evmbridge.Sig{V: 27}
	type call struct {
		c      chain
		a      abi.ABI
		to     common.Address
		method string
		args   []any
	}
	m, hu := evmbridge.MinterABI(), evmbridge.HubABI()
	custody, err := t.artifact("SvmBridgeCustody", "SvmBridgeCustody")
	if err != nil {
		return err
	}
	calls := []call{
		{t.remote, m, t.dep.Minter, "deliver", []any{big.NewInt(1 << 40), uint8(0), from, units("1"), set, sigs}},
		{t.remote, m, t.dep.Minter, "updateValidatorSet", []any{set, set, sigs}},
		{t.remote, m, t.dep.Minter, "queueSetting", []any{one, uint8(3), common.Address{}, units("1"), set, sigs}},
		{t.remote, m, t.dep.Minter, "migrate", []any{one, t.dep.Tokens[0], set, sigs}},
		{t.remote, m, t.dep.Minter, "applySetting", []any{one}},
		{t.remote, m, t.dep.Minter, "addRelayer", []any{big.NewInt(200), from, set, sigs}},
		{t.remote, m, t.dep.Minter, "removeRelayer", []any{big.NewInt(200), from, set, sigs}},
		{t.remote, m, t.dep.Minter, "pause", []any{big.NewInt(200), set, sigs}},
		{t.remote, m, t.dep.Minter, "unpause", []any{big.NewInt(200), set, sigs}},
		{t.remote, evmbridge.TokenABI(), t.dep.Tokens[0], "mint", []any{from, units("1")}},
		{t.remote, evmbridge.TokenABI(), t.dep.Tokens[0], "burn", []any{from, units("1")}},
		{t.remote, evmbridge.TokenABI(), t.dep.Tokens[0], "setMinter", []any{from}},
		{t.local, hu, t.dep.Hub, "signWithdrawals", []any{[]*big.Int{one}, []evmbridge.Sig{sig}}},
		{t.local, hu, t.dep.Hub, "signSet", []any{[32]byte(v.ActiveHash), sig}},
		{t.local, hu, t.dep.Hub, "signAction", []any{big.NewInt(int64(v.Actions) + 1), uint8(1), common.Address{}, new(big.Int), sig}},
		{t.local, hu, t.dep.Hub, "applyVote", []any{one}},
		{t.local, hu, t.dep.Hub, "describeRpc", []any{"x", "https://x.example"}},
		{t.local, hu, t.dep.Hub, "confirmReturns", []any{[]evmbridge.ReturnFact{{Minter: t.dep.Minter, Number: big.NewInt(1 << 40), Sender: from, To: from, Amount: units("1")}}}},
		{t.local, hu, t.dep.Hub, "confirmDeliveries", []any{[]evmbridge.CarriedFact{{Number: big.NewInt(int64(v.LastID)), Relayer: from}}}},
		{t.local, hu, t.dep.Hub, "confirmActions", []any{[]evmbridge.CarriedFact{{Number: big.NewInt(int64(v.Actions)), Relayer: from}}}},
		{t.local, hu, t.dep.Hub, "confirmSetUpdate", []any{[32]byte(v.ActiveHash), from}},
		{t.local, hu, t.dep.Hub, "startSetUpdate", nil},
		{t.local, hu, t.dep.Hub, "registerRelayer", []any{one, from}},
		{t.local, hu, t.dep.Hub, "leaveRelayer", nil},
		{t.local, hu, t.dep.Hub, "dropRelayer", []any{t.keys.Validators[0].Address}},
		{t.local, hu, t.dep.Hub, "claimFees", []any{t.keys.Validators[0].Address}},
		{t.local, hu, t.dep.Hub, "start", nil},
		{t.local, hu, t.dep.Hub, "retire", nil},
		{t.local, custody.ABI, t.dep.Custody, "release", []any{uint8(0), from, units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "payFee", []any{from, units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "setCap", []any{uint8(0), units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "setDailyLimit", []any{uint8(0), units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "setController", []any{from}},
	}
	bad := 0
	for _, c := range calls {
		data, err := c.a.Pack(c.method, c.args...)
		if err != nil {
			return fmt.Errorf("%s: %w", c.method, err)
		}
		_, err = c.c.c.CallContract(ctx, ethereum.CallMsg{From: from, To: &c.to, Data: data}, nil)
		name := evmbridge.ErrorName(err)
		if err == nil {
			bad++
			name = "ACCEPTED"
		} else if name == "" {
			bad++
			name = "unclear: " + err.Error()
		}
		fmt.Printf("%-8s %-20s %s\n", c.c.name, c.method, name)
	}
	if bad > 0 {
		return fmt.Errorf("%d call(s) not clearly refused", bad)
	}
	fmt.Println("every call refused:", len(calls))
	return nil
}

func (t *tool) show() error {
	b := func(c chain, a common.Address) string {
		v, err := c.c.BalanceAt(ctx, a, nil)
		if err != nil {
			return err.Error()
		}
		return evmbridge.Units(v)
	}
	erc := func(c chain, token, a common.Address) string {
		data, _ := evmbridge.TokenABI().Pack("balanceOf", a)
		out, err := c.c.CallContract(ctx, ethereum.CallMsg{To: &token, Data: data}, nil)
		if err != nil || len(out) == 0 {
			return "-"
		}
		return evmbridge.Units(new(big.Int).SetBytes(out))
	}
	u := crypto.PubkeyToAddress(key(t.keys.User).PublicKey)
	fmt.Printf("user     %s\n  SteemVM %s STEEM, %s SBD\n  remote  %s gas, %s wSTEEM, %s wSBD\n", u, b(t.local, u), erc(t.local, sbd, u),
		b(t.remote, u), erc(t.remote, t.dep.Tokens[0], u), erc(t.remote, t.dep.Tokens[1], u))
	fmt.Printf("custody  %s STEEM, %s SBD\n", b(t.local, t.dep.Custody), erc(t.local, sbd, t.dep.Custody))
	for _, v := range t.keys.Validators {
		fmt.Printf("%s %s  remote gas %s, bridge key %s STEEM\n", v.Name, v.Address, b(t.remote, v.Address), b(t.local, crypto.PubkeyToAddress(key(v.Bridge).PublicKey)))
	}
	return nil
}

// again sends a finished delivery a second time, from a listed relayer with
// the real signatures. The contract must refuse it. The gas is fixed so that
// the refused transaction lands on the chain.
func (t *tool) again(arg string) error {
	id, err := strconv.ParseUint(arg, 10, 64)
	if err != nil {
		return err
	}
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return err
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	w, err := h.Withdrawal(ctx, id)
	if err != nil {
		return err
	}
	n := new(big.Int).SetUint64(id)
	who, all, _, err := h.Signatures(ctx, evmbridge.Digest(v.Domain, evmbridge.HashDeliver(n, w.Asset, w.To, w.Amount)))
	if err != nil {
		return err
	}
	var sigs []evmbridge.Sig
	for i, signer := range v.Active.Signers {
		for j := range who {
			if who[j] == signer {
				all[j].Index = uint16(i) //nolint:gosec // small
				sigs = append(sigs, all[j])
			}
		}
	}
	data, err := evmbridge.MinterABI().Pack("deliver", n, w.Asset, w.To, w.Amount,
		evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights}, sigs)
	if err != nil {
		return err
	}
	k := key(t.keys.Validators[0].Operator)
	from := crypto.PubkeyToAddress(k.PublicKey)
	_, err = t.remote.c.CallContract(ctx, ethereum.CallMsg{From: from, To: &t.dep.Minter, Data: data}, nil)
	if err == nil {
		return fmt.Errorf("transfer %d would be ACCEPTED again", id)
	}
	fmt.Printf("%d signatures, answer: %s\n", len(sigs), evmbridge.ErrorName(err))
	price, err := t.remote.c.SuggestGasPrice(ctx)
	if err != nil {
		return err
	}
	nonce, err := t.remote.c.PendingNonceAt(ctx, from)
	if err != nil {
		return err
	}
	tx, err := types.SignNewTx(k, types.LatestSignerForChainID(t.remote.id), &types.LegacyTx{
		Nonce: nonce, GasPrice: price.Mul(price, big.NewInt(2)), Gas: 300_000, To: &t.dep.Minter, Data: data,
	})
	if err != nil {
		return err
	}
	if err := t.remote.c.SendTransaction(ctx, tx); err != nil {
		return err
	}
	for i := 0; i < 90; i++ {
		if r, err := t.remote.c.TransactionReceipt(ctx, tx.Hash()); err == nil {
			if r.Status == 1 {
				return fmt.Errorf("transfer %d was ACCEPTED again: %s", id, tx.Hash())
			}
			fmt.Printf("refused on chain: %s, gas %d\n", tx.Hash(), r.GasUsed)
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("transaction %s not mined", tx.Hash())
}

// drill plays a thief who has the bridge keys of four validators (over 7500
// weight) and the operator key of a listed relayer. It mints tokens nobody
// locked STEEM for, again and again, until the bridge stops it.
func (t *tool) drill() error {
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return err
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	thief := key(t.keys.Validators[0].Operator)
	to := crypto.PubkeyToAddress(key(t.keys.Stranger).PublicKey)
	start, stolen := time.Now(), new(big.Int)
	for i := int64(0); i < 200; i++ {
		id, amount := big.NewInt(1<<40+i), units("1000")
		digest := evmbridge.Digest(v.Domain, evmbridge.HashDeliver(id, 0, to, amount))
		var sigs []evmbridge.Sig
		for idx, signer := range v.Active.Signers {
			for _, val := range t.keys.Validators[:4] {
				if k := key(val.Bridge); crypto.PubkeyToAddress(k.PublicKey) == signer {
					s, err := evmbridge.SignDigest(k, digest)
					if err != nil {
						return err
					}
					s.Index = uint16(idx) //nolint:gosec // small
					sigs = append(sigs, s)
				}
			}
		}
		data, err := evmbridge.MinterABI().Pack("deliver", id, uint8(0), to, amount,
			evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights}, sigs)
		if err != nil {
			return err
		}
		if _, err := t.remote.send(thief, &t.dep.Minter, nil, data); err != nil {
			fmt.Printf("%4.0f s: refused: %v\n", time.Since(start).Seconds(), err)
			if evmbridge.ErrorName(errors.Unwrap(err)) == "IsPaused" || strings.Contains(err.Error(), "IsPaused") {
				break
			}
			time.Sleep(3 * time.Second)
			continue
		}
		stolen.Add(stolen, amount)
		fmt.Printf("%4.0f s: minted %s wSTEEM so far\n", time.Since(start).Seconds(), evmbridge.Units(stolen))
	}
	fmt.Printf("the thief got %s wSTEEM before the pause\n", evmbridge.Units(stolen))
	return nil
}

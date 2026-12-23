// Command bridgetool deploys the bridge contracts to both chains and, on a
// testnet, makes the keys and sends test transfers.
//
//	bridgetool keys   <dir>                      make testnet keys and the node plan
//	bridgetool deploy <dir>                      custody, token list and hub on SteemVM
//	bridgetool minter <dir>                      start the hub, then the contract on the other chain
//	bridgetool out    <dir> <symbol> <amount> <fee>  from SteemVM to the other chain
//	bridgetool back   <dir> <symbol> <amount>        from the other chain to SteemVM
//	bridgetool mock   <dir> <name> <symbol> <decimals> <amount>  a test token on the other chain, for the user
//	bridgetool replace <dir>                     deploy a contract that can replace the one on the other chain
//	bridgetool gas    <dir> <validator> <amount> [back]
//	bridgetool stake  <dir> <validator> <amount> give a validator more stake
//	bridgetool attack <dir>                      strangers call everything they shouldn't
//	bridgetool drill  <dir>                      a thief with 75% of the keys mints until stopped
//	bridgetool show   <dir>
//	bridgetool rename <node home>                make a stopped testnet node report the testnet's chain name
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
	dbm "github.com/cosmos/cosmos-db"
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
	LocalRPC      string `json:"local_rpc"`
	RemoteRPC     string `json:"remote_rpc"`
	RemoteChainID uint64 `json:"remote_chain_id"`
	Contracts     string `json:"contracts"` // forge's out directory
	Tokens        []struct {
		Token      common.Address `json:"token"` // on SteemVM; zero = STEEM
		Name       string         `json:"name"`
		Symbol     string         `json:"symbol"`
		Decimals   uint8          `json:"decimals"`
		Cap        string         `json:"cap"`
		DailyLimit string         `json:"daily_limit"`
		MinAmount  string         `json:"min_amount"`
	} `json:"tokens"`
	Gifts []struct { // testnet only: tokens the user gets from a holder on the copy
		Token  common.Address `json:"token"`
		From   common.Address `json:"from"`
		Amount string         `json:"amount"`
	} `json:"gifts"`
	RaiseDelay   int64  `json:"raise_delay"` // seconds
	UnpauseDelay int64  `json:"unpause_delay"`
	MigrateDelay int64  `json:"migrate_delay"`
	SetInterval  int64  `json:"set_interval"`
	JailGrace    int64  `json:"jail_grace_blocks"`
	RelayerMin   string `json:"relayer_min_balance"`
	RelayReward  string `json:"relay_reward"`
	Rewards      string `json:"rewards"`
	RPCs         []struct {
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
	Hub          common.Address   `json:"hub"`
	Custody      common.Address   `json:"custody"`
	TokenList    common.Address   `json:"token_list"`
	Minter       common.Address   `json:"minter"`
	Vault        common.Address   `json:"vault"`
	Tokens       []common.Address `json:"tokens"`
	RemoteNonce  uint64           `json:"remote_nonce"`
	Transactions []string         `json:"transactions"`
}

var (
	ctx     = context.Background()
	staking = common.HexToAddress("0x0000000000000000000000000000000000000800")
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
		return errors.New("usage: bridgetool <keys|deploy|minter|out|back|mock|replace|gas|stake|again|race|attack|drill|show> <dir> …")
	}
	sdk.GetConfig().SetBech32PrefixForAccount("steem", "steempub")
	cmd, dir, args := args[0], args[1], args[2:]
	if cmd == "rename" {
		return rename(dir)
	}
	var c Config
	if err := load(dir, "config.json", &c); err != nil {
		return err
	}
	t := &tool{dir: dir, cfg: c}
	need := map[string]int{"out": 3, "back": 2, "mock": 4, "gas": 2, "stake": 2, "again": 1, "race": 2}[cmd]
	if len(args) < need {
		return fmt.Errorf("%s needs %d more argument(s)", cmd, need)
	}
	if cmd == "keys" {
		return t.makeKeys()
	}
	if err := t.open(); err != nil {
		return err
	}
	if cmd != "deploy" && cmd != "minter" {
		if err := t.useCurrentMinter(); err != nil {
			return err
		}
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
	case "mock":
		return t.mock(args[0], args[1], args[2], args[3])
	case "replace":
		return t.replace()
	case "gas":
		return t.gas(args[0], args[1], len(args) > 2)
	case "stake":
		return t.stake(args[0], args[1])
	case "again":
		return t.again(args[0])
	case "race":
		return t.race(args[0], args[1] == "together")
	case "attack":
		return t.attack()
	case "drill":
		return t.drill()
	case "show":
		return t.show()
	}
	return fmt.Errorf("unknown command %q", cmd)
}

// rename drops the genesis record from a node's state database, so that the node
// reads its genesis file again. `in-place-testnet` renames the chain in the file and
// in the blocks but leaves mainnet's name in that record, and clients that ask the
// node for its chain name would sign for the wrong chain.
func rename(home string) error {
	var g struct {
		ChainID string `json:"chain_id"`
	}
	if err := load(filepath.Join(home, "config"), "genesis.json", &g); err != nil {
		return err
	}
	if !strings.Contains(g.ChainID, "-Testnet-") {
		return fmt.Errorf("%q isn't a testnet", g.ChainID)
	}
	db, err := dbm.NewGoLevelDB("state", filepath.Join(home, "data"), nil)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.DeleteSync([]byte("genesisDoc")); err != nil {
		return err
	}
	fmt.Println(home, "is", g.ChainID)
	return nil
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
	type gift struct {
		Token  common.Address `json:"token"`
		From   common.Address `json:"from"`
		To     common.Address `json:"to"`
		Amount string         `json:"amount"`
	}
	plan := struct {
		Validators []val  `json:"validators"`
		Accounts   []acc  `json:"accounts"`
		Tokens     []gift `json:"tokens"`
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
	for _, g := range t.cfg.Gifts {
		plan.Tokens = append(plan.Tokens, gift{g.Token, g.From, user, units(g.Amount).String()})
	}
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

// firstTokens is the list both chains start with.
func (t *tool) firstTokens() []evmbridge.Token {
	var out []evmbridge.Token
	for _, x := range t.cfg.Tokens {
		amount := func(s string) *big.Int {
			v, err := evmbridge.ParseUnitsOf(s, x.Decimals)
			if err != nil {
				panic(err)
			}
			return v
		}
		out = append(out, evmbridge.Token{
			ChainId: t.local.id.Uint64(), Token: x.Token, Decimals: x.Decimals, Name: x.Name, Symbol: x.Symbol,
			Cap: amount(x.Cap), DailyLimit: amount(x.DailyLimit), MinAmount: amount(x.MinAmount),
		})
	}
	return out
}

// deploy puts custody, the token list and the hub on SteemVM. Each needs the
// others' addresses, and the other chain's, so all are worked out first.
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
	t.dep.Custody, t.dep.TokenList, t.dep.Hub = crypto.CreateAddress(me, n), crypto.CreateAddress(me, n+1), crypto.CreateAddress(me, n+2)
	t.dep.Minter = crypto.CreateAddress(me, t.dep.RemoteNonce)
	t.dep.Vault = crypto.CreateAddress(t.dep.Minter, 1)
	first := t.firstTokens()
	var addrs []common.Address
	var caps, limits []*big.Int
	for _, x := range first {
		addrs, caps, limits = append(addrs, x.Token), append(caps, x.Cap), append(limits, x.DailyLimit)
	}
	if err := t.create(t.local, key, "SvmBridgeCustody", t.dep.Custody, t.dep.Hub, gov,
		big.NewInt(t.cfg.RaiseDelay), addrs, caps, limits); err != nil {
		return err
	}
	if err := t.create(t.local, key, "SvmBridgeTokens", t.dep.TokenList, t.dep.Hub, t.dep.Custody,
		t.cfg.RemoteChainID, t.dep.Minter, first); err != nil {
		return err
	}
	tokens := evmbridge.TokensABI()
	for i, x := range first {
		in, _ := tokens.Pack("wrappedAt", uint32(i)) //nolint:gosec // small
		out, err := t.local.c.CallContract(ctx, ethereum.CallMsg{To: &t.dep.TokenList, Data: in}, nil)
		if err != nil {
			return err
		}
		t.dep.Tokens = append(t.dep.Tokens, common.BytesToAddress(out))
		fmt.Printf("w%s will be %s\n", x.Symbol, t.dep.Tokens[i])
	}
	type hubConfig struct {
		Custody, Gov    common.Address
		RemoteChainId   uint64 //nolint:revive,staticcheck // ABI name
		Minter          common.Address
		Tokens          common.Address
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
		Tokens: t.dep.TokenList, RaiseDelay: big.NewInt(t.cfg.RaiseDelay),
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
	if err := t.create(t.remote, dk, "BridgeMinter", t.dep.Minter,
		evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights},
		t.dep.Hub, t.dep.Custody, t.local.id.Uint64(), common.Address{}, t.firstTokens(),
		[3]*big.Int{big.NewInt(t.cfg.RaiseDelay), big.NewInt(t.cfg.UnpauseDelay), big.NewInt(t.cfg.MigrateDelay)}); err != nil {
		return err
	}
	for _, a := range append([]common.Address{t.dep.Vault}, t.dep.Tokens...) {
		if code, err := t.remote.c.CodeAt(ctx, a, nil); err != nil || len(code) == 0 {
			return fmt.Errorf("nothing at %s, where SteemVM expects a contract (%v)", a, err)
		}
	}
	data, _ := hubABI.Pack("fundRewards")
	if _, err := t.local.send(dk, &t.dep.Hub, units(t.cfg.Rewards), data); err != nil {
		return err
	}
	return save(t.dir, "deploy.json", t.dep)
}

// ------------------------------------------------------------------ transfers

// replace deploys a successor for the current contract on the other chain. It does
// nothing until validators vote `bridge migrate <address>` and the wait is over.
func (t *tool) replace() error {
	dk, err := deployerKey()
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
	me := crypto.PubkeyToAddress(dk.PublicKey)
	n, err := t.remote.c.PendingNonceAt(ctx, me)
	if err != nil {
		return err
	}
	return t.create(t.remote, dk, "BridgeMinter", crypto.CreateAddress(me, n),
		evmbridge.ValidatorSet{Signers: []common.Address{}, Weights: []uint16{}},
		t.dep.Hub, t.dep.Custody, t.local.id.Uint64(), v.Minter, []evmbridge.Token{},
		[3]*big.Int{big.NewInt(t.cfg.RaiseDelay), big.NewInt(t.cfg.UnpauseDelay), big.NewInt(t.cfg.MigrateDelay)})
}

// useCurrentMinter follows a migration: deploy.json keeps the first contract, the
// hub knows the one in use.
func (t *tool) useCurrentMinter() error {
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return err
	}
	v, err := h.View(ctx)
	if err != nil {
		return err
	}
	t.dep.Minter = v.Minter
	return nil
}

// token finds a listed token by its symbol.
func (t *tool) token(symbol string) (uint32, evmbridge.TokenRow, error) {
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return 0, evmbridge.TokenRow{}, err
	}
	list, err := h.Listed(ctx)
	if err != nil {
		return 0, evmbridge.TokenRow{}, err
	}
	for id, x := range list {
		if strings.EqualFold(x.Info.Symbol, symbol) {
			return id, x, nil
		}
	}
	return 0, evmbridge.TokenRow{}, fmt.Errorf("%q isn't listed", symbol)
}

func (t *tool) out(symbol, amount, fee string) error {
	id, x, err := t.token(symbol)
	if err != nil {
		return err
	}
	v, err := evmbridge.ParseUnitsOf(amount, x.Info.Decimals)
	if err != nil {
		return err
	}
	k := key(t.keys.User)
	me := crypto.PubkeyToAddress(k.PublicKey)
	value := units(fee)
	if x.SvmToken == (common.Address{}) {
		value.Add(value, v)
	} else if x.Info.ChainId == t.local.id.Uint64() { // wrapped tokens need no approval
		data, _ := evmbridge.TokenABI().Pack("approve", t.dep.Custody, v)
		if _, err := t.local.send(k, &x.SvmToken, nil, data); err != nil {
			return err
		}
	}
	data, _ := evmbridge.HubABI().Pack("bridgeOut", id, me, v, units(fee))
	_, err = t.local.send(k, &t.dep.Hub, value, data)
	return err
}

func (t *tool) back(symbol, amount string) error {
	id, x, err := t.token(symbol)
	if err != nil {
		return err
	}
	v, err := evmbridge.ParseUnitsOf(amount, x.Info.Decimals)
	if err != nil {
		return err
	}
	k := key(t.keys.User)
	method := "returnTokens"
	if x.Info.ChainId == t.cfg.RemoteChainID {
		method = "depositTokens"
		data, _ := evmbridge.TokenABI().Pack("approve", t.dep.Vault, v)
		if _, err := t.remote.send(k, &x.RemoteToken, nil, data); err != nil {
			return err
		}
	}
	data, _ := evmbridge.MinterABI().Pack(method, id, v, crypto.PubkeyToAddress(k.PublicKey))
	_, err = t.remote.send(k, &t.dep.Minter, nil, data)
	return err
}

// mock deploys an ordinary token on the other chain, standing in for one like
// USDT, and gives the user some.
func (t *tool) mock(name, symbol, decimals, amount string) error {
	dk, err := deployerKey()
	if err != nil {
		return err
	}
	d, err := strconv.ParseUint(decimals, 10, 8)
	if err != nil {
		return err
	}
	v, err := evmbridge.ParseUnitsOf(amount, uint8(d))
	if err != nil {
		return err
	}
	a, err := t.artifact("Base.t", "MockToken")
	if err != nil {
		return err
	}
	in, err := a.ABI.Pack("", name, symbol, uint8(d))
	if err != nil {
		return err
	}
	r, err := t.remote.send(dk, nil, nil, append(a.Bytecode, in...))
	if err != nil {
		return err
	}
	data, _ := a.ABI.Pack("mint", crypto.PubkeyToAddress(key(t.keys.User).PublicKey), v)
	if _, err := t.remote.send(dk, &r.ContractAddress, nil, data); err != nil {
		return err
	}
	fmt.Printf("%s %s\n", symbol, r.ContractAddress)
	return nil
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
	fake := evmbridge.Token{ChainId: t.remote.id.Uint64(), Token: from, Decimals: 18, Name: "Fake", Symbol: "FAKE", Cap: units("1"), DailyLimit: units("1"), MinAmount: new(big.Int)}
	vault, tokens := evmbridge.VaultABI(), evmbridge.TokensABI()
	calls := []call{
		{t.remote, m, t.dep.Minter, "addToken", []any{one, uint32(9), fake, set, sigs}},
		{t.remote, m, t.dep.Minter, "adopt", nil},
		{t.remote, m, t.dep.Minter, "depositTokens", []any{uint32(2), units("100"), from}},
		{t.remote, vault, t.dep.Vault, "lock", []any{t.dep.Tokens[0], from, one}},
		{t.remote, vault, t.dep.Vault, "release", []any{t.dep.Tokens[0], from, one}},
		{t.remote, vault, t.dep.Vault, "createWrapped", []any{uint32(9), "x", "x", uint8(18)}},
		{t.remote, vault, t.dep.Vault, "setController", []any{from}},
		{t.local, tokens, t.dep.TokenList, "describe", []any{fake}},
		{t.local, tokens, t.dep.TokenList, "list", []any{uint32(9)}},
		{t.local, tokens, t.dep.TokenList, "setOpen", []any{uint32(2), false}},
		{t.local, tokens, t.dep.TokenList, "setMinAmount", []any{uint32(2), one}},
		{t.local, custody.ABI, t.dep.Custody, "addAsset", []any{uint32(9), from, true, one, one}},
		{t.remote, m, t.dep.Minter, "deliver", []any{big.NewInt(1 << 40), uint32(0), from, units("1"), set, sigs}},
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
		{t.local, custody.ABI, t.dep.Custody, "release", []any{uint32(0), from, units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "payFee", []any{from, units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "setCap", []any{uint32(0), units("1")}},
		{t.local, custody.ABI, t.dep.Custody, "setDailyLimit", []any{uint32(0), units("1")}},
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
	erc := func(c chain, token, a common.Address, d uint8) string {
		if token == (common.Address{}) {
			return b(c, a)
		}
		data, _ := evmbridge.TokenABI().Pack("balanceOf", a)
		out, err := c.c.CallContract(ctx, ethereum.CallMsg{To: &token, Data: data}, nil)
		if err != nil || len(out) == 0 {
			return "-"
		}
		return evmbridge.UnitsOf(new(big.Int).SetBytes(out), d)
	}
	h, err := t.hub(key(t.keys.Validators[0].Bridge))
	if err != nil {
		return err
	}
	list, err := h.Listed(ctx)
	if err != nil {
		return err
	}
	u := crypto.PubkeyToAddress(key(t.keys.User).PublicKey)
	fmt.Printf("user %s, other chain's gas %s\n", u, b(t.remote, u))
	fmt.Printf("%-8s %24s %24s %24s %24s\n", "token", "user on SteemVM", "user on the other", "custody", "vault")
	for id := range uint32(len(list) + 20) { //nolint:gosec // small
		x, ok := list[id]
		if !ok {
			continue
		}
		d := x.Info.Decimals
		fmt.Printf("%-8s %24s %24s %24s %24s\n", x.Info.Symbol, erc(t.local, x.SvmToken, u, d), erc(t.remote, x.RemoteToken, u, d),
			erc(t.local, x.SvmToken, t.dep.Custody, d), erc(t.remote, x.RemoteToken, t.dep.Vault, d))
	}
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
	data, weight, err := delivery(h, v, id)
	if err != nil {
		return err
	}
	k := key(t.keys.Validators[0].Operator)
	from := crypto.PubkeyToAddress(k.PublicKey)
	_, err = t.remote.c.CallContract(ctx, ethereum.CallMsg{From: from, To: &t.dep.Minter, Data: data}, nil)
	if err == nil {
		return fmt.Errorf("transfer %d would be ACCEPTED again", id)
	}
	fmt.Printf("%d weight of signatures, answer: %s\n", weight, evmbridge.ErrorName(err))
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

// delivery packs the call that delivers a transfer, with the signatures stored
// for it and their weight.
func delivery(h *evmbridge.Hub, v *evmbridge.View, id uint64) ([]byte, int, error) {
	w, err := h.Withdrawal(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	n := new(big.Int).SetUint64(id)
	who, all, _, err := h.Signatures(ctx, evmbridge.Digest(v.Domain, evmbridge.HashDeliver(n, w.Asset, w.To, w.Amount)))
	if err != nil {
		return nil, 0, err
	}
	var sigs []evmbridge.Sig
	weight := 0
	for i, signer := range v.Active.Signers {
		for j := range who {
			if who[j] == signer {
				all[j].Index = uint16(i) //nolint:gosec // small
				sigs = append(sigs, all[j])
				weight += int(v.Active.Weights[i])
			}
		}
	}
	data, err := evmbridge.MinterABI().Pack("deliver", n, w.Asset, w.To, w.Amount,
		evmbridge.ValidatorSet{Nonce: v.Active.Nonce, Signers: v.Active.Signers, Weights: v.Active.Weights}, sigs)
	return data, weight, err
}

// race makes two listed relayers deliver the same new transfer: together, or the
// second as soon as the first is in a block. Exactly one may succeed. The transfer
// pays no fee, so the relayers of the running oracles leave it alone.
func (t *tool) race(amount string, together bool) error {
	if err := t.out("steem", amount, "0"); err != nil {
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
	id := v.LastID
	var data []byte
	for i, weight := 0, 0; weight < 7500; i++ {
		if i == 60 {
			return fmt.Errorf("transfer %d has only %d weight of signatures", id, weight)
		}
		time.Sleep(2 * time.Second)
		if data, weight, err = delivery(h, v, id); err != nil {
			return err
		}
	}
	price, err := t.remote.c.SuggestGasPrice(ctx)
	if err != nil {
		return err
	}
	price.Mul(price, big.NewInt(2))
	var txs [2]*types.Transaction
	for i := range txs {
		k := key(t.keys.Validators[i].Operator)
		nonce, err := t.remote.c.PendingNonceAt(ctx, crypto.PubkeyToAddress(k.PublicKey))
		if err != nil {
			return err
		}
		if txs[i], err = types.SignNewTx(k, types.LatestSignerForChainID(t.remote.id), &types.LegacyTx{
			Nonce: nonce, GasPrice: price, Gas: 2_000_000, To: &t.dep.Minter, Data: data,
		}); err != nil {
			return err
		}
	}
	mined := func(tx *types.Transaction) (*types.Receipt, error) {
		for i := 0; i < 180; i++ {
			if r, err := t.remote.c.TransactionReceipt(ctx, tx.Hash()); err == nil {
				return r, nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		return nil, fmt.Errorf("transaction %s not mined", tx.Hash())
	}
	ok := 0
	for i, tx := range txs {
		if err := t.remote.c.SendTransaction(ctx, tx); err != nil {
			return err
		}
		if i == 0 && !together {
			if _, err := mined(tx); err != nil {
				return err
			}
		}
	}
	for i, tx := range txs {
		r, err := mined(tx)
		if err != nil {
			return err
		}
		ok += int(r.Status) //nolint:gosec // 0 or 1
		fmt.Printf("transfer %d, %s: %s, block %s, position %d, status %d, gas %d\n",
			id, t.keys.Validators[i].Name, tx.Hash(), r.BlockNumber, r.TransactionIndex, r.Status, r.GasUsed)
	}
	if final, err := t.remote.c.HeaderByNumber(ctx, big.NewInt(-3)); err == nil {
		fmt.Printf("newest final block: %s\n", final.Number)
	}
	if ok != 1 {
		return fmt.Errorf("%d of 2 deliveries succeeded, expected exactly 1", ok)
	}
	fmt.Println("exactly one delivery succeeded")
	return nil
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
		data, err := evmbridge.MinterABI().Pack("deliver", id, uint32(0), to, amount,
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

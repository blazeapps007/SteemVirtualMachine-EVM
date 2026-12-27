// Package evmbridge is the oracle's side of the SteemVM ↔ BNB Chain bridge
// (docs/evm-bridge/SPEC.md). It signs withdrawals and set updates, confirms
// what happened on BNB, pays returns out, and, when switched on, carries signed
// messages to BNB.
//
// It runs in its own goroutine with its own key and its own connection, so it
// can't delay or block price votes, Steem attestations or the svm.bank signer.
package evmbridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	shared "steemvm/oracle/evmbridge"
)

// Protocol constants; they mirror contracts/evm-bridge/src/lib/BridgeTypes.sol.
const (
	TotalWeight          = 10000
	Threshold            = 7500
	PauseThreshold       = 6700
	SlowSet              = 6667 // two thirds may replace the validator set on BNB, after 28 days
	StrongSet            = 9000 // a waiting set with this much behind it survives a pause
	FastUnpauseWeight    = 9000
	WeightTolerance      = 50
	AssetSTEEM           = uint32(0)
	AssetSBD             = uint32(1)
	AssetSHERPA          = uint32(2)
	KindPause            = uint8(1)
	KindUnpause          = uint8(2)
	KindSetCap           = uint8(3)
	KindSetDailyLimit    = uint8(4)
	KindSetMinAmount     = uint8(5)
	KindAddMessenger     = uint8(6)
	KindRemoveMessenger  = uint8(7)
	KindUpgradeRemote    = uint8(8) // target = the contract on BNB, value = its new code
	KindAddToken         = uint8(9)
	KindSetTokenOpen     = uint8(10)
	KindMessengerBalance = uint8(20)
	KindAddRPC           = uint8(22)
	KindRemoveRPC        = uint8(23)
	KindSetBridgeFee     = uint8(24)
	KindSetMinUSD        = uint8(25)
	KindSetPriceFeed     = uint8(26)
	KindSetPriceRate     = uint8(27)
	KindUpgradeLocal     = uint8(28) // target = the contract on SteemVM, value = its new code
)

// maxAmount as a cap or daily limit means there is none.
var maxAmount = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// Messenger states on the hub.
const (
	messengerNone uint8 = iota
	messengerPending
	messengerListed
	messengerLeaving
)

var kindNames = map[uint8]string{
	KindPause: "pause", KindUnpause: "unpause", KindSetCap: "set-cap", KindSetDailyLimit: "set-daily-limit",
	KindSetMinAmount: "set-min-amount", KindAddMessenger: "add-messenger", KindRemoveMessenger: "remove-messenger",
	KindAddToken: "add-token", KindSetTokenOpen: "set-token-open",
	KindUpgradeRemote: "upgrade-bnb", KindUpgradeLocal: "upgrade-steemvm", KindMessengerBalance: "set-messenger-min-balance",
	KindAddRPC: "add-rpc", KindRemoveRPC: "remove-rpc", KindSetBridgeFee: "set-bridge-fee",
	KindSetMinUSD: "set-min-usd", KindSetPriceFeed: "set-price-feed", KindSetPriceRate: "set-price-rate",
}

// KindName is the readable name of an action kind.
func KindName(k uint8) string {
	if n, ok := kindNames[k]; ok {
		return n
	}
	return fmt.Sprintf("kind-%d", k)
}

// remoteKind reports whether an action has to be carried to BNB.
func remoteKind(k uint8) bool { return k >= KindPause && k <= KindSetTokenOpen }

// The structs below have the exact field order of the contracts' tuples, which
// the ABI decoder needs.

type Sig struct {
	Index uint16
	V     uint8
	R     [32]byte
	S     [32]byte
}

type ValidatorSet struct {
	Nonce   uint64
	Signers []common.Address
	Weights []uint16
}

type SetData struct {
	Nonce     uint64
	Height    uint64
	CreatedAt uint64
	Signers   []common.Address
	Weights   []uint16
	Operators []common.Address
}

func (s SetData) set() ValidatorSet {
	return ValidatorSet{Nonce: s.Nonce, Signers: s.Signers, Weights: s.Weights}
}

func (s SetData) weightOf(signer common.Address) uint16 {
	for i, a := range s.Signers {
		if a == signer {
			return s.Weights[i]
		}
	}
	return 0
}

// signerOf is the key a validator is listed under, zero if it isn't in the set.
func (s SetData) signerOf(operator common.Address) common.Address {
	for i, op := range s.Operators {
		if op == operator && i < len(s.Signers) {
			return s.Signers[i]
		}
	}
	return common.Address{}
}

type Withdrawal struct {
	Asset     uint32
	Sender    common.Address
	To        common.Address
	CreatedAt uint64
	Delivered bool
	Messenger common.Address
	Amount    *big.Int // what arrives
	BridgeFee *big.Int // in the same token
	Fee       *big.Int // STEEM for the messenger
}

type ReturnFact struct {
	Minter common.Address
	Number *big.Int
	Asset  uint32
	Sender common.Address
	To     common.Address
	Amount *big.Int
}

type ReturnState struct {
	Asset       uint32
	To          common.Address
	Paid        bool
	FinalizedAt uint64
	FinalizedBy common.Address
	Amount      *big.Int
}

type CarriedFact struct {
	Number    *big.Int
	Messenger common.Address
}

type Action struct {
	Kind      uint8
	Target    common.Address
	CreatedAt uint64
	PassedAt  uint64
	Applied   bool
	Carried   bool
	Value     *big.Int
}

// nonce is what stands for action number n in the signatures and on BNB: the
// time it was proposed and its number.
func (a Action) nonce(n uint64) uint64 { return a.CreatedAt<<32 | n }

// numberOf is the hub's number of an action, and timeOf when it was proposed.
func numberOf(nonce uint64) uint64  { return nonce & 0xffffffff }
func timeOf(nonce uint64) time.Time { return unix(nonce >> 32) }

// hash is the EIP-712 struct hash of action number n.
func (a Action) hash(n uint64) common.Hash {
	return HashAction(bigU(a.nonce(n)), a.Kind, a.Target, a.Value)
}

type MessengerInfo struct {
	Status   uint8
	LastVote *big.Int
	OpenVote *big.Int
}

// Token is one entry of the token list, as validators vote on it: its home
// chain and its address there, plus its first limits.
type Token struct {
	ChainId    uint64         //nolint:revive,staticcheck // must match the ABI field name
	Token      common.Address // zero = STEEM itself
	Decimals   uint8
	Name       string
	Symbol     string
	Cap        *big.Int
	DailyLimit *big.Int
	MinAmount  *big.Int
}

// chainPrefix goes before the names of tokens from another chain, as in bnb.USDC, because
// several chains have a USDC. chainCoin is the ERC-20 form of a chain's own coin, which gets
// a "w" instead: wBNB. The wrapped tokens on SteemVM have the same names.
var (
	chainPrefix = map[uint64]string{56: "bnb.", 97: "bnb."}
	chainCoin   = map[coinID]string{
		{56, common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")}: "wBNB",
		{97, common.HexToAddress("0xae13d989daC2f0dEbFf460aC112a837C89BAa7cd")}: "wBNB",
	}
)

type coinID struct {
	chain uint64
	token common.Address
}

// Label is what a token is called here, safe to print.
func (t Token) Label() string {
	if coin := chainCoin[coinID{t.ChainId, t.Token}]; coin != "" {
		return coin
	}
	return chainPrefix[t.ChainId] + plain(t.Symbol)
}

type TokenRow struct {
	Info        Token
	SvmToken    common.Address
	RemoteToken common.Address
	MinAmount   *big.Int
	Listed      bool
	Open        bool
}

type listedToken struct {
	Asset   uint32
	Row     TokenRow
	Minimum *big.Int // least that can leave for BNB now
}

// assetState is what BNB holds of one token: the supply of a wrapped token, or
// what's locked of a token whose home is BNB.
type assetState struct {
	Asset  uint32
	Token  common.Address
	Amount *big.Int
}

// assetTarget is an asset as the target of an action.
func assetTarget(asset uint32) common.Address { return common.BigToAddress(bigU(uint64(asset))) }

func targetAsset(a common.Address) uint32 { return binary.BigEndian.Uint32(a[16:]) }

type RPC struct {
	Provider string
	Url      string //nolint:revive,staticcheck // must match the ABI field name
	Active   bool
}

type Delivery struct {
	Id          *big.Int //nolint:revive,staticcheck // must match the ABI field name
	Asset       uint32
	To          common.Address
	Messenger   common.Address
	BlockNumber uint64
	Amount      *big.Int
}

type Return struct {
	Asset       uint32
	Sender      common.Address
	To          common.Address
	BlockNumber uint64
	Amount      *big.Int
}

func mustABI(b []byte) abi.ABI {
	a, err := abi.JSON(bytes.NewReader(b))
	if err != nil {
		panic("evmbridge: embedded ABI: " + err.Error())
	}
	return a
}

var (
	hubABI     = mustABI(shared.HubABI)
	votesABI   = mustABI(shared.VotesABI)
	feesABI    = mustABI(shared.FeesABI)
	setsABI    = mustABI(shared.SetsABI)
	rpcsABI    = mustABI(shared.RpcsABI)
	tokensABI  = mustABI(shared.TokensABI)
	custodyABI = mustABI(shared.CustodyABI)
	proxyABI   = mustABI(shared.ProxyABI)
	vaultABI   = mustABI(shared.VaultABI)
	minterABI  = mustABI(shared.MinterABI)
	tokenABI   = mustABI(shared.TokenABI)
	allABIs    = []abi.ABI{hubABI, votesABI, feesABI, setsABI, rpcsABI, tokensABI, custodyABI, vaultABI, minterABI, tokenABI, proxyABI}
)

type caller interface {
	CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error)
}

// read calls a view function and returns its decoded outputs.
func read(ctx context.Context, c caller, a *abi.ABI, addr common.Address, block *big.Int, method string, args ...any) ([]any, error) {
	in, err := a.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	out, err := c.CallContract(ctx, ethereum.CallMsg{To: &addr, Data: in}, block)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, explain(err))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no contract at %s", method, addr)
	}
	if a == &minterABI {
		out = fromRelease1(method, out)
	}
	v, err := a.Unpack(method, out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	return v, nil
}

// fromRelease1 brings an answer of BridgeMinter's first release into today's form: its
// waiting validator set has no level. Validators update their oracles before they vote
// for an upgrade, so an oracle has to read the contract from before it as well.
func fromRelease1(method string, out []byte) []byte {
	const word = 32
	at := 0 // where the waiting set begins
	switch method {
	case "nextSet":
		if len(out) != 4*word {
			return out
		}
	case "snapshot":
		// The first list begins right after the 19 fixed words, which are 20 today.
		const old, lists = 19 * word, 1 + 15
		if len(out) < word+old || new(big.Int).SetBytes(out[lists*word:(lists+1)*word]).Cmp(big.NewInt(old)) != 0 {
			return out
		}
		out = slices.Clone(out)
		for i := lists; i < lists+4; i++ {
			w := out[i*word : (i+1)*word]
			new(big.Int).Add(new(big.Int).SetBytes(w), big.NewInt(word)).FillBytes(w)
		}
		at = (1 + 4) * word
	default:
		return out
	}
	level := make([]byte, word)
	if new(big.Int).SetBytes(out[at+2*word:at+3*word]).Sign() != 0 { // something waits
		level[word-1] = setNormal // that release took nothing less, and a pause always stopped it
	}
	return slices.Insert(slices.Clone(out), at+4*word, level...)
}

// read1 is read for a single output, converted to T.
func read1[T any](ctx context.Context, c caller, a *abi.ABI, addr common.Address, block *big.Int, method string, args ...any) (T, error) {
	var zero T
	v, err := read(ctx, c, a, addr, block, method, args...)
	if err != nil {
		return zero, err
	}
	return *abi.ConvertType(v[0], new(T)).(*T), nil
}

// explain turns a contract's custom error into its name.
func explain(err error) error {
	name, data := revertName(err)
	if name == "" {
		if !strings.Contains(err.Error(), "execution reverted") {
			return err
		}
		name = "without a reason"
	}
	return &RevertError{Name: name, Data: data}
}

// RevertError is a contract refusing a call, with the name of its error.
type RevertError struct {
	Name string
	Data []byte
}

func (e *RevertError) Error() string { return "reverted: " + e.Name }

func revertName(err error) (string, []byte) {
	de, ok := err.(interface{ ErrorData() any })
	if !ok {
		return "", nil
	}
	var data []byte
	switch d := de.ErrorData().(type) {
	case string:
		data = common.FromHex(d)
	case []byte:
		data = d
	}
	if len(data) < 4 {
		return "", nil
	}
	for i := range allABIs {
		for _, e := range allABIs[i].Errors {
			if bytes.Equal(e.ID[:4], data[:4]) {
				return e.Name, data
			}
		}
	}
	if msg, err := abi.UnpackRevert(data); err == nil {
		return plain(msg[:min(len(msg), 200)]), data
	}
	return "", nil
}

// These are for tools that call the contracts.
func HubABI() abi.ABI    { return hubABI }
func VotesABI() abi.ABI  { return votesABI }
func FeesABI() abi.ABI   { return feesABI }
func TokensABI() abi.ABI { return tokensABI }
func VaultABI() abi.ABI  { return vaultABI }
func MinterABI() abi.ABI { return minterABI }
func TokenABI() abi.ABI  { return tokenABI }
func SetsABI() abi.ABI   { return setsABI }
func RpcsABI() abi.ABI   { return rpcsABI }
func ProxyABI() abi.ABI  { return proxyABI }

// ErrorName is the contract's own error behind a failed call, if there is one.
func ErrorName(err error) string {
	if err == nil {
		return ""
	}
	name, _ := revertName(err)
	return name
}

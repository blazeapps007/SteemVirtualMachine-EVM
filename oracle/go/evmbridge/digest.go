package evmbridge

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"steemvm/oracle/go/multisig"
)

// EIP-712 hashing, computed here rather than asked of the hub: an oracle must
// know what it signs even if the hub were wrong.

var (
	domainType   = typeHash("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	deliverType  = typeHash("Deliver(uint256 id,uint32 asset,address to,uint256 amount)")
	setType      = typeHash("UpdateValidatorSet(uint64 nonce,address[] signers,uint16[] weights)")
	actionType   = typeHash("Action(uint256 nonce,uint8 kind,address target,uint256 value)")
	registerType = typeHash("RegisterBridgeKey(address operator,address bridgeKey,uint256 nonce)")
)

func typeHash(s string) common.Hash { return crypto.Keccak256Hash([]byte(s)) }

func word(v any) []byte {
	switch x := v.(type) {
	case common.Hash:
		return x[:]
	case common.Address:
		return common.LeftPadBytes(x[:], 32)
	case uint64:
		return common.BigToHash(new(big.Int).SetUint64(x)).Bytes()
	case *big.Int:
		return common.BigToHash(x).Bytes()
	}
	panic(fmt.Sprintf("evmbridge: cannot encode %T", v))
}

func hashWords(vs ...any) common.Hash {
	var b []byte
	for _, v := range vs {
		b = append(b, word(v)...)
	}
	return crypto.Keccak256Hash(b)
}

func domain(name string, chainID uint64, contract common.Address) common.Hash {
	return hashWords(domainType, typeHash(name), typeHash("1"), chainID, contract)
}

// MinterDomain is the EIP-712 domain of the BNB contract.
func MinterDomain(chainID uint64, minter common.Address) common.Hash {
	return domain("SteemVM Bridge", chainID, minter)
}

// HubDomain is the EIP-712 domain for registering a bridge key.
func HubDomain(chainID uint64, hub common.Address) common.Hash {
	return domain("SteemVM Bridge Hub", chainID, hub)
}

// Digest is what gets signed.
func Digest(domain, structHash common.Hash) common.Hash {
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, domain[:], structHash[:])
}

func HashDeliver(id *big.Int, asset uint32, to common.Address, amount *big.Int) common.Hash {
	return hashWords(deliverType, id, uint64(asset), to, amount)
}

func HashAction(nonce *big.Int, kind uint8, target common.Address, value *big.Int) common.Hash {
	return hashWords(actionType, nonce, uint64(kind), target, value)
}

func HashRegister(operator, key common.Address, nonce *big.Int) common.Hash {
	return hashWords(registerType, operator, key, nonce)
}

// HashSet is the EIP-712 struct hash validators sign for a new set.
func HashSet(s ValidatorSet) common.Hash {
	var signers, weights []byte
	for i := range s.Signers {
		signers = append(signers, word(s.Signers[i])...)
		weights = append(weights, word(uint64(s.Weights[i]))...)
	}
	return hashWords(setType, s.Nonce, crypto.Keccak256Hash(signers), crypto.Keccak256Hash(weights))
}

var setArgs = func() abi.Arguments {
	mk := func(t string) abi.Argument {
		ty, err := abi.NewType(t, "", nil)
		if err != nil {
			panic(err)
		}
		return abi.Argument{Type: ty}
	}
	return abi.Arguments{mk("uint64"), mk("address[]"), mk("uint16[]")}
}()

var tokenArgs = func() abi.Arguments {
	ty, err := abi.NewType("tuple", "", []abi.ArgumentMarshaling{
		{Name: "chainId", Type: "uint64"}, {Name: "token", Type: "address"}, {Name: "decimals", Type: "uint8"},
		{Name: "name", Type: "string"}, {Name: "symbol", Type: "string"},
		{Name: "cap", Type: "uint256"}, {Name: "dailyLimit", Type: "uint256"}, {Name: "minAmount", Type: "uint256"},
	})
	if err != nil {
		panic(err)
	}
	return abi.Arguments{{Type: ty}}
}()

// TokenHash is what validators sign to list a token. It covers every field.
func TokenHash(t Token) common.Hash {
	b, err := tokenArgs.Pack(t)
	if err != nil {
		panic("evmbridge: packing a token: " + err.Error())
	}
	return crypto.Keccak256Hash(b)
}

// SetHash is what the BNB contract stores for a set.
func SetHash(s ValidatorSet) common.Hash {
	b, err := setArgs.Pack(s.Nonce, s.Signers, s.Weights)
	if err != nil {
		panic("evmbridge: packing a validator set: " + err.Error())
	}
	return crypto.Keccak256Hash(b)
}

// SignDigest signs a digest as the contracts expect it (v = 27 or 28, low s).
func SignDigest(key *ecdsa.PrivateKey, digest common.Hash) (Sig, error) {
	b, err := crypto.Sign(digest[:], key)
	if err != nil {
		return Sig{}, err
	}
	var s Sig
	copy(s.R[:], b[:32])
	copy(s.S[:], b[32:64])
	s.V = b[64] + 27
	return s, nil
}

// recoverSigner returns who made a signature.
func recoverSigner(digest common.Hash, s Sig) (common.Address, error) {
	if s.V != 27 && s.V != 28 {
		return common.Address{}, errors.New("bad v")
	}
	pub, err := crypto.SigToPub(digest[:], append(append(append([]byte{}, s.R[:]...), s.S[:]...), s.V-27))
	if err != nil {
		return common.Address{}, err
	}
	return crypto.PubkeyToAddress(*pub), nil
}

// Stake is one validator's input to the weights.
type Stake struct {
	Signer common.Address
	Tokens *big.Int
}

// Weights computes a set's weights with the svm.bank algorithm, without Steem's
// 40-member limit. Signers come back ascending.
func Weights(stakes []Stake) ([]common.Address, []uint16, error) {
	entries := make([]multisig.StakeEntry, len(stakes))
	for i, s := range stakes {
		entries[i] = multisig.StakeEntry{Account: strings.ToLower(s.Signer.Hex()), Tokens: s.Tokens}
	}
	auth, err := multisig.ApportionLimit(entries, 75, 0)
	if err != nil {
		return nil, nil, err
	}
	signers := make([]common.Address, len(auth.AccountAuths))
	weights := make([]uint16, len(auth.AccountAuths))
	for i, a := range auth.AccountAuths {
		signers[i], weights[i] = common.HexToAddress(a.Name), a.Weight
	}
	return signers, weights, nil
}

// collectSigs picks the valid signatures of a set's members in the order the
// BNB contract wants, stopping once need is reached, and returns their weight.
func collectSigs(set SetData, digest common.Hash, signers []common.Address, sigs []Sig, need int) ([]Sig, int) {
	type entry struct {
		sig    Sig
		weight int
	}
	var got []entry
	for i, a := range set.Signers {
		for k, s := range signers {
			if s != a {
				continue
			}
			if who, err := recoverSigner(digest, sigs[k]); err != nil || who != a {
				break
			}
			sig := sigs[k]
			sig.Index = uint16(i) //nolint:gosec // at most 100 validators
			got = append(got, entry{sig, int(set.Weights[i])})
			break
		}
	}
	// Heaviest first keeps the transaction small; then back to index order.
	sort.SliceStable(got, func(a, b int) bool { return got[a].weight > got[b].weight })
	total, n := 0, 0
	for n < len(got) && total < need {
		total += got[n].weight
		n++
	}
	got = got[:n]
	sort.Slice(got, func(a, b int) bool { return got[a].sig.Index < got[b].sig.Index })
	out := make([]Sig, n)
	for i := range got {
		out[i] = got[i].sig
	}
	return out, total
}

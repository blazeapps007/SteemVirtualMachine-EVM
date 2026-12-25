package evmbridge

import (
	"crypto/ecdsa"
	"encoding/json"
	"flag"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	shared "steemvm/oracle/evmbridge"
)

var update = flag.Bool("update", false, "rewrite oracle/evmbridge/vectors.json")

const vectorsPath = "../../evmbridge/vectors.json"

// The vectors every client and the Solidity tests have to reproduce. Numbers
// are strings so no language rounds them. The key is a throwaway for tests.
type vectors struct {
	Comment   string            `json:"_comment"`
	Apportion []apportionVector `json:"apportion"`
	Digests   digestVector      `json:"digests"`
	Token     tokenVector       `json:"token"`
}

type apportionVector struct {
	Name          string           `json:"name"`
	Signers       []common.Address `json:"signers"`
	Stakes        []string         `json:"stakes"`
	SortedSigners []common.Address `json:"sortedSigners"`
	Weights       []uint16         `json:"weights"`
}

type tokenVector struct {
	ChainID    uint64         `json:"chainId"`
	Token      common.Address `json:"token"`
	Decimals   uint8          `json:"decimals"`
	Name       string         `json:"name"`
	Symbol     string         `json:"symbol"`
	Cap        string         `json:"cap"`
	DailyLimit string         `json:"dailyLimit"`
	MinAmount  string         `json:"minAmount"`
	Hash       common.Hash    `json:"hash"`
}

type digestVector struct {
	PrivateKey     common.Hash      `json:"privateKey"`
	Signer         common.Address   `json:"signer"`
	RemoteChainID  uint64           `json:"remoteChainId"`
	Minter         common.Address   `json:"minter"`
	LocalChainID   uint64           `json:"localChainId"`
	Hub            common.Address   `json:"hub"`
	ID             string           `json:"id"`
	Asset          uint32           `json:"asset"`
	To             common.Address   `json:"to"`
	Amount         string           `json:"amount"`
	Nonce          uint64           `json:"nonce,string"`
	Kind           uint8            `json:"kind"`
	SetSigners     []common.Address `json:"setSigners"`
	SetWeights     []uint16         `json:"setWeights"`
	SetHash        common.Hash      `json:"setHash"`
	DeliverDigest  common.Hash      `json:"deliverDigest"`
	SetDigest      common.Hash      `json:"setDigest"`
	ActionDigest   common.Hash      `json:"actionDigest"`
	RegisterDigest common.Hash      `json:"registerDigest"`
	SigV           uint8            `json:"sigV"`
	SigR           common.Hash      `json:"sigR"`
	SigS           common.Hash      `json:"sigS"`
}

func addr(i int64) common.Address {
	return common.BytesToAddress(crypto.Keccak256(big.NewInt(i).Bytes(), []byte("vector"))[12:])
}

func buildVectors(t *testing.T) vectors {
	v := vectors{Comment: "Shared by the Go, Python and JS oracles and the Solidity tests. Regenerate: go test ./oracle/go/evmbridge -run TestVectors -update"}
	many := make([]string, 60)
	for i := range many {
		many[i] = big.NewInt(int64(i*i + 1)).String()
	}
	for _, c := range []struct {
		name   string
		stakes []string
	}{
		{"one validator", []string{"1"}},
		{"three equal: the remainder goes by address", []string{"5", "5", "5"}},
		{"uneven", []string{"24500000000000000000000", "19000000000000000000001", "7", "33333333333333333333333"}},
		{"dust gets the minimum of 1", []string{"1000000000000000000000000000", "1", "2"}},
		{"sixty validators, no 40 limit", many},
	} {
		x := apportionVector{Name: c.name, Stakes: c.stakes}
		stakes := make([]Stake, len(c.stakes))
		for i, s := range c.stakes {
			n, ok := new(big.Int).SetString(s, 10)
			require.True(t, ok)
			stakes[i] = Stake{addr(int64(i + 1)), n}
			x.Signers = append(x.Signers, stakes[i].Signer)
		}
		var err error
		x.SortedSigners, x.Weights, err = Weights(stakes)
		require.NoError(t, err)
		sum := 0
		for _, w := range x.Weights {
			sum += int(w)
		}
		require.Equal(t, TotalWeight, sum)
		v.Apportion = append(v.Apportion, x)
	}

	pk := crypto.Keccak256Hash([]byte("evm bridge test vector key"))
	key, err := crypto.ToECDSA(pk[:])
	require.NoError(t, err)
	d := digestVector{
		PrivateKey: pk, Signer: crypto.PubkeyToAddress(key.PublicKey), RemoteChainID: 56, Minter: addr(100),
		LocalChainID: 81630, Hub: addr(101), ID: "7", Asset: AssetSBD, To: addr(102), Amount: "1234567890000000000001",
		Nonce: 1_800_000_000<<32 | 9, Kind: KindSetCap, SetSigners: v.Apportion[2].SortedSigners, SetWeights: v.Apportion[2].Weights,
	}
	amount, _ := new(big.Int).SetString(d.Amount, 10)
	set := ValidatorSet{d.Nonce, d.SetSigners, d.SetWeights}
	dom := MinterDomain(d.RemoteChainID, d.Minter)
	d.SetHash = SetHash(set)
	d.DeliverDigest = Digest(dom, HashDeliver(big.NewInt(7), d.Asset, d.To, amount))
	d.SetDigest = Digest(dom, HashSet(set))
	d.ActionDigest = Digest(dom, HashAction(bigU(d.Nonce), d.Kind, common.BigToAddress(big.NewInt(1)), amount))
	d.RegisterDigest = Digest(HubDomain(d.LocalChainID, d.Hub), HashRegister(d.To, d.Signer, big.NewInt(3)))
	sig, err := SignDigest(key, d.DeliverDigest)
	require.NoError(t, err)
	d.SigV, d.SigR, d.SigS = sig.V, sig.R, sig.S
	v.Digests = d

	tok := Token{81630, addr(103), 18, "Sherpa", "SHERPA", big.NewInt(3e18), big.NewInt(5e17), big.NewInt(1e15)}
	v.Token = tokenVector{
		ChainID: tok.ChainId, Token: tok.Token, Decimals: tok.Decimals, Name: tok.Name, Symbol: tok.Symbol,
		Cap: tok.Cap.String(), DailyLimit: tok.DailyLimit.String(), MinAmount: tok.MinAmount.String(), Hash: TokenHash(tok),
	}
	return v
}

func TestVectors(t *testing.T) {
	got, err := json.MarshalIndent(buildVectors(t), "", "  ")
	require.NoError(t, err)
	if *update {
		require.NoError(t, os.WriteFile(vectorsPath, append(got, '\n'), 0o644)) //nolint:gosec // not secret
		return
	}
	require.JSONEq(t, string(shared.Vectors), string(got))
}

func testKeys(n int) ([]*ecdsa.PrivateKey, SetData) {
	keys := make([]*ecdsa.PrivateKey, n)
	byAddr := map[common.Address]*ecdsa.PrivateKey{}
	stakes := make([]Stake, n)
	for i := range keys {
		k, _ := crypto.ToECDSA(crypto.Keccak256([]byte{byte(i)}))
		a := crypto.PubkeyToAddress(k.PublicKey)
		byAddr[a] = k
		stakes[i] = Stake{a, big.NewInt(int64(10 * (i + 1)))}
	}
	signers, weights, _ := Weights(stakes)
	for i, s := range signers {
		keys[i] = byAddr[s]
	}
	return keys, SetData{Nonce: 1, Signers: signers, Weights: weights}
}

func TestCollectSigs(t *testing.T) {
	keys, set := testKeys(5)
	d := common.HexToHash("0x1234")
	var who []common.Address
	var sigs []Sig
	for i := len(keys) - 1; i >= 0; i-- { // stored in any order
		s, err := SignDigest(keys[i], d)
		require.NoError(t, err)
		who, sigs = append(who, set.Signers[i]), append(sigs, s)
	}
	out, w := collectSigs(set, d, who, sigs, Threshold)
	require.GreaterOrEqual(t, w, Threshold)
	require.Less(t, len(out), 5, "no more signatures than needed")
	for i, s := range out {
		if i > 0 {
			require.Greater(t, s.Index, out[i-1].Index)
		}
		a, err := recoverSigner(d, s)
		require.NoError(t, err)
		require.Equal(t, set.Signers[s.Index], a)
	}

	// A wrong signature, a stranger and a duplicate add nothing.
	bad, _ := SignDigest(keys[0], common.HexToHash("0x99"))
	stranger, _ := crypto.GenerateKey()
	alien, _ := SignDigest(stranger, d)
	good, _ := SignDigest(keys[1], d)
	out, w = collectSigs(set, d,
		[]common.Address{set.Signers[0], crypto.PubkeyToAddress(stranger.PublicKey), set.Signers[1], set.Signers[1]},
		[]Sig{bad, alien, good, good}, Threshold)
	require.Len(t, out, 1)
	require.Equal(t, int(set.Weights[1]), w)
}

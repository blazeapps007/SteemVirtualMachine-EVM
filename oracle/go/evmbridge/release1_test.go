package evmbridge

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	shared "steemvm/oracle/evmbridge"
)

type answer []byte

func (a answer) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return a, nil
}

// Between the update of the oracles and the upgrade of the contracts, a new oracle reads
// the first release of BridgeMinter, whose waiting validator set has no level.
func TestReadsTheReleaseBefore(t *testing.T) {
	const level = `,{"name":"level","type":"uint8","internalType":"uint8"}`
	if n := strings.Count(string(shared.MinterABI), level); n != 2 {
		t.Fatalf("%d places with a level, want 2", n)
	}
	old, err := abi.JSON(strings.NewReader(strings.ReplaceAll(string(shared.MinterABI), level, "")))
	if err != nil {
		t.Fatal(err)
	}
	type oldNext struct {
		Hash    [32]byte
		Nonce   uint64
		ReadyAt uint64
		Carrier common.Address
	}
	type oldSnapshot struct {
		SetNonce    uint64
		SetBlock    uint64
		SetCarrier  common.Address
		SetHash     [32]byte
		NextSet     oldNext
		Paused      bool
		PausedAt    uint64
		LastPause   *big.Int
		NextUpgrade minterUpgrade
		Assets      []assetState
		Returned    []Return
		Deliveries  []Delivery
		Actions     []struct {
			Nonce       *big.Int
			Messenger   common.Address
			BlockNumber uint64
			ActionHash  [32]byte
		}
	}
	for _, c := range []struct {
		readyAt uint64
		level   uint8
	}{{0, 0}, {77, setNormal}} {
		next := nextSet{Hash: [32]byte{5}, Nonce: 5, ReadyAt: c.readyAt, Carrier: addr(2)}
		if c.readyAt == 0 {
			next = nextSet{}
		}
		want := minterSnapshot{
			SetNonce: 4, SetBlock: 44, SetCarrier: addr(1), SetHash: [32]byte{4}, NextSet: next, Paused: true, PausedAt: 66,
			LastPause: big.NewInt(1 << 40), NextUpgrade: minterUpgrade{big.NewInt(9), addr(6), 88, addr(7)},
			Assets:     []assetState{{Asset: 2, Token: addr(3), Amount: big.NewInt(1000)}, {Asset: 3, Token: addr(4), Amount: big.NewInt(2000)}},
			Deliveries: []Delivery{{Id: big.NewInt(3), Messenger: addr(9), Amount: big.NewInt(12)}},
		}
		before := oldSnapshot{
			want.SetNonce, want.SetBlock, want.SetCarrier, want.SetHash, oldNext{next.Hash, next.Nonce, next.ReadyAt, next.Carrier},
			want.Paused, want.PausedAt, want.LastPause, want.NextUpgrade, want.Assets, want.Returned, want.Deliveries, want.Actions,
		}
		want.NextSet.Level = c.level

		out, err := old.Methods["snapshot"].Outputs.Pack(before)
		if err != nil {
			t.Fatal(err)
		}
		got, err := read1[minterSnapshot](context.Background(), answer(out), &minterABI, addr(1), nil, "snapshot", bigU(1), bigU(0), bigU(9), []*big.Int{})
		if err != nil {
			t.Fatal(err)
		}
		same(t, got, want)

		// Today's own answer stays as it is.
		if out, err = minterABI.Methods["snapshot"].Outputs.Pack(want); err != nil {
			t.Fatal(err)
		}
		if got, err = read1[minterSnapshot](context.Background(), answer(out), &minterABI, addr(1), nil, "snapshot", bigU(1), bigU(0), bigU(9), []*big.Int{}); err != nil {
			t.Fatal(err)
		}
		same(t, got, want)

		if out, err = old.Methods["nextSet"].Outputs.Pack(next.Hash, next.Nonce, next.ReadyAt, next.Carrier); err != nil {
			t.Fatal(err)
		}
		v, err := read(context.Background(), answer(out), &minterABI, addr(1), nil, "nextSet")
		if err != nil || v[2] != next.ReadyAt || v[4] != c.level {
			t.Fatalf("nextSet: %v %v", v, err)
		}
	}
}

func same(t *testing.T, got, want minterSnapshot) {
	t.Helper()
	pack := func(s minterSnapshot) []byte {
		b, err := minterABI.Methods["snapshot"].Outputs.Pack(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if !reflect.DeepEqual(pack(got), pack(want)) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

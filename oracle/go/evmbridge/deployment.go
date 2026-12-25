package evmbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	shared "steemvm/oracle/evmbridge"
)

// Checking a deployment. A proxy runs the code it's given while it's created, so whoever
// deploys it could give it other code first, which leaves rights behind that no later
// look at the contract shows. Only the transaction that created it does.

// govAddress is SteemVM's gov module: no key, so only a chain upgrade acts as it.
var govAddress = common.HexToAddress("0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2")

// proxyCode is the released proxy's creation code: what every creation transaction has to
// start with. The constructor's arguments follow.
var proxyCode = func() (p struct {
	Size   int         `json:"size"`
	Sha256 common.Hash `json:"sha256"`
}) {
	if err := json.Unmarshal(shared.ProxyCode, &p); err != nil {
		panic("evmbridge: embedded proxy code: " + err.Error())
	}
	return p
}()

// Deployment is the file with the transactions that created the bridge's contracts, by
// their names here. It's published with the addresses.
type Deployment struct {
	Hub     common.Address         `json:"hub"`
	Created map[string]common.Hash `json:"created"`
}

// creation is a transaction that made a contract.
type creation struct {
	At    common.Address
	Input string
}

func readCreation(ctx context.Context, c *ethclient.Client, hash common.Hash) (creation, error) {
	tx, pending, err := c.TransactionByHash(ctx, hash)
	if err != nil {
		return creation{}, fmt.Errorf("transaction %s: %w", hash, err)
	}
	if pending || tx.Hash() != hash {
		return creation{}, fmt.Errorf("transaction %s isn't what this node says", hash)
	}
	r, err := c.TransactionReceipt(ctx, hash)
	if err != nil {
		return creation{}, fmt.Errorf("transaction %s: %w", hash, err)
	}
	if tx.To() != nil || r.Status != types.ReceiptStatusSuccessful {
		return creation{}, fmt.Errorf("transaction %s didn't create a contract", hash)
	}
	return creation{r.ContractAddress, string(tx.Data())}, nil
}

// proxyArgs are the constructor's arguments.
type proxyArgs struct {
	Code, Upgrader, Gov common.Address
	Init                []byte
}

// openCreation takes a creation transaction apart, if it holds the released proxy.
func openCreation(input []byte) (proxyArgs, error) {
	if len(input) < proxyCode.Size || common.Hash(sha256.Sum256(input[:proxyCode.Size])) != proxyCode.Sha256 {
		return proxyArgs{}, errors.New("it wasn't created with this release's proxy")
	}
	rest := input[proxyCode.Size:]
	v, err := proxyABI.Constructor.Inputs.Unpack(rest)
	if err != nil {
		return proxyArgs{}, fmt.Errorf("the arguments of its creation: %w", err)
	}
	if again, err := proxyABI.Constructor.Inputs.Pack(v...); err != nil || !bytes.Equal(again, rest) {
		return proxyArgs{}, errors.New("its creation holds more than the arguments")
	}
	return proxyArgs{v[0].(common.Address), v[1].(common.Address), v[2].(common.Address), v[3].([]byte)}, nil
}

// abiOf is a contract's ABI by its name here.
func abiOf(name string) *abi.ABI {
	return map[string]*abi.ABI{"hub": &hubABI, "custody": &custodyABI, "votes": &votesABI, "sets": &setsABI, "rpcs": &rpcsABI,
		"tokens": &tokensABI, "fees": &feesABI, "minter": &minterABI, "vault": &vaultABI}[name]
}

// settings are the arguments of a contract's init, by name.
type settings map[string]json.RawMessage

func jsonOf(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// readInit takes the call that set a contract up apart.
func readInit(name string, data []byte) (settings, error) {
	m, err := abiOf(name).MethodById(data)
	if err != nil || m.Name != "init" {
		return nil, errors.New("its creation calls something else than init")
	}
	args := map[string]any{}
	if err := m.Inputs.UnpackIntoMap(args, data[4:]); err != nil {
		return nil, fmt.Errorf("the settings of its creation: %w", err)
	}
	s := settings{}
	if c, ok := args["c"]; ok && len(args) == 1 { // the hub gets all in one struct
		return s, json.Unmarshal(jsonOf(c), &s)
	}
	for k, v := range args {
		s[strings.Trim(k, "_")] = jsonOf(v)
	}
	return s, nil
}

// links are the settings that have to name the bridge's own contracts.
func (h *Hub) links(name string, minter, vault common.Address) map[string]any {
	switch name {
	case "hub":
		return map[string]any{"custody": h.Custody, "sets": h.Sets, "rpcs": h.Rpcs, "tokens": h.Tokens, "feeBook": h.Fees, "votes": h.Votes,
			"gov": govAddress, "remoteChainId": h.RemoteChainID, "minter": minter}
	case "custody":
		return map[string]any{"controller": h.Addr, "gov": govAddress}
	case "tokens":
		return map[string]any{"hub": h.Addr, "custody": h.Custody, "remoteChainId": h.RemoteChainID, "remoteVault": vault}
	case "votes":
		return map[string]any{"hub": h.Addr, "custody": h.Custody, "sets": h.Sets, "rpcs": h.Rpcs, "tokens": h.Tokens}
	case "minter":
		return map[string]any{"vault": vault, "svmHub": h.Addr, "svmCustody": h.Custody, "svmChainId": h.chainID.Uint64()}
	case "vault":
		return map[string]any{"controller": minter}
	}
	return map[string]any{"hub": h.Addr}
}

// checkCreation compares one creation with what it has to be. sum gives the SHA-256 of
// the code at an address on the same chain. The settings come back for people to read.
func (h *Hub) checkCreation(p part, minter, vault common.Address, c creation, sum func(common.Address) (common.Hash, error)) (settings, error) {
	if c.At != p.addr {
		return nil, fmt.Errorf("that transaction created %s", c.At)
	}
	a, err := openCreation([]byte(c.Input))
	if err != nil {
		return nil, err
	}
	upgrader, gov := h.Addr, govAddress
	if p.remote {
		upgrader, gov = minter, common.Address{}
	}
	if p.addr == upgrader {
		upgrader = common.Address{} // itself
	}
	if a.Upgrader != upgrader || a.Gov != gov {
		return nil, fmt.Errorf("others than the validators can replace its code: %s, %s", a.Upgrader, a.Gov)
	}
	got, err := sum(a.Code)
	if err != nil {
		return nil, err
	}
	if got != publishedCode[p.name] {
		return nil, fmt.Errorf("it was created with the code %s (SHA-256 %s), which isn't this release's. If the bridge was upgraded since, check it with the release it started with", a.Code, got)
	}
	s, err := readInit(p.name, a.Init)
	if err != nil {
		return nil, err
	}
	for k, want := range h.links(p.name, minter, vault) {
		if !bytes.Equal(s[k], jsonOf(want)) {
			return nil, fmt.Errorf("it was set up with %s = %s instead of %s", k, readable(s[k]), readable(jsonOf(want)))
		}
	}
	return s, nil
}

// verifyDeployment checks every contract of the bridge against its creation transaction.
func verifyDeployment(ctx context.Context, cfg Config, h *Hub, args []string, out io.Writer) error {
	if len(args) != 1 && !(len(args) == 3 && args[1] == "--node") {
		return errors.New("verify-deployment needs the file with the creation transactions, and maybe: --node <EVM RPC of a SteemVM node that has them>")
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var d Deployment
	if err := json.Unmarshal(b, &d); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	if d.Hub != h.Addr {
		return fmt.Errorf("the file is about the hub %s, this oracle uses %s", d.Hub, h.Addr)
	}
	local := h.c
	if len(args) == 3 {
		if local, err = ethclient.DialContext(ctx, args[2]); err != nil {
			return err
		}
		if id, err := local.ChainID(ctx); err != nil || id.Cmp(h.chainID) != 0 {
			return fmt.Errorf("%s isn't a node of this chain (%v)", args[2], err)
		}
	}
	remote, err := openRemote(ctx, cfg, h)
	if err != nil {
		return err
	}
	list, err := h.parts(ctx)
	if err != nil {
		return err
	}
	minter, err := partNamed(list, "minter")
	if err != nil {
		return err
	}
	vault, err := partNamed(list, "vault")
	if err != nil {
		return err
	}
	bad := 0
	for _, p := range list {
		s, err := func() (settings, error) {
			hash, ok := d.Created[p.name]
			if !ok {
				return nil, errors.New("the file doesn't have its creation transaction")
			}
			read := func(ctx context.Context, c *ethclient.Client) (creation, error) { return readCreation(ctx, c, hash) }
			codeAt := func(a common.Address) func(ctx context.Context, c *ethclient.Client) (common.Hash, error) {
				return func(ctx context.Context, c *ethclient.Client) (common.Hash, error) {
					code, err := c.CodeAt(ctx, a, nil)
					return sha256.Sum256(code), err
				}
			}
			if p.remote {
				made, err := agreeing(ctx, remote, read)
				if err != nil {
					return nil, err
				}
				return h.checkCreation(p, minter.addr, vault.addr, made, func(a common.Address) (common.Hash, error) { return agreeing(ctx, remote, codeAt(a)) })
			}
			made, err := read(ctx, local)
			if err != nil {
				return nil, fmt.Errorf("%w. A node that started from a snapshot doesn't have old transactions: name another one with --node", err)
			}
			return h.checkCreation(p, minter.addr, vault.addr, made, func(a common.Address) (common.Hash, error) { return codeAt(a)(ctx, h.c) })
		}()
		if err != nil {
			bad++
			fmt.Fprintf(out, "WRONG  %-8s %s\n       %v\n", p.name, p.addr, err)
			continue
		}
		fmt.Fprintf(out, "ok     %-8s %s\n", p.name, p.addr)
		names := make([]string, 0, len(s))
		for k := range s {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(out, "       %s: %s\n", k, readable(s[k]))
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d contracts aren't what they should be: don't use this bridge", bad, len(list))
	}
	fmt.Fprintln(out, "\nEvery contract was created with this release's code, and only the validators can replace it. The settings above are the ones it started with: compare them with what was announced.")
	return nil
}

// readable prints a setting on one line: names as text, and a limit that isn't one as "none".
func readable(raw json.RawMessage) string {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return "nothing"
	}
	var show func(v any) any
	show = func(v any) any {
		switch x := v.(type) {
		case json.Number:
			if n, ok := new(big.Int).SetString(x.String(), 10); ok && n.Cmp(maxAmount) >= 0 {
				return "none"
			}
		case []any:
			if len(x) == 32 { // bytes32
				var b common.Hash
				for i := range x {
					n, ok := x[i].(json.Number)
					if !ok {
						break
					}
					k, _ := n.Int64()
					b[i] = byte(k) //nolint:gosec // a byte
				}
				return feedName(b)
			}
			for i := range x {
				x[i] = show(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = show(x[k])
			}
		}
		return v
	}
	b, err := json.Marshal(show(v))
	if err != nil {
		return "nothing"
	}
	return plain(strings.Trim(string(b), "\""))
}

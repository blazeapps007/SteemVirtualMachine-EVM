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
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	shared "steemvm/oracle/evmbridge"
)

// Upgrades: which contract is meant, and whether its new code is the one this
// release of the oracle was made with. The contracts take no constructor
// arguments, so the same source has the same code hash everywhere.

// publishedCode is the SHA-256 of each contract's code, by its name here.
var publishedCode = func() map[string]common.Hash {
	var m map[string]common.Hash
	if err := json.Unmarshal(shared.Code, &m); err != nil {
		panic("evmbridge: embedded code hashes: " + err.Error())
	}
	return m
}()

type part struct {
	name   string
	addr   common.Address
	remote bool // on BNB
}

func (h *Hub) parts(ctx context.Context) ([]part, error) {
	minter, err := hubRead[common.Address](ctx, h, "minter")
	if err != nil {
		return nil, err
	}
	vault, err := tokensRead[common.Address](ctx, h, "remoteVault")
	if err != nil {
		return nil, err
	}
	return []part{
		{"hub", h.Addr, false}, {"custody", h.Custody, false}, {"votes", h.Votes, false}, {"sets", h.Sets, false},
		{"rpcs", h.Rpcs, false}, {"tokens", h.Tokens, false}, {"fees", h.Fees, false}, {"minter", minter, true}, {"vault", vault, true},
	}, nil
}

func partNamed(list []part, name string) (part, error) {
	var names []string
	for _, p := range list {
		if strings.EqualFold(p.name, name) {
			return p, nil
		}
		names = append(names, p.name)
	}
	return part{}, fmt.Errorf("no contract is called %q; there are: %s", name, strings.Join(names, ", "))
}

func partAt(list []part, addr common.Address) (part, error) {
	for _, p := range list {
		if p.addr == addr {
			return p, nil
		}
	}
	return part{}, fmt.Errorf("%s isn't a contract of the bridge", addr)
}

// contractName is for people: the name if it's one of the bridge's contracts.
func (h *Hub) contractName(ctx context.Context, addr common.Address) string {
	if list, err := h.parts(ctx); err == nil {
		if p, err := partAt(list, addr); err == nil {
			return "the " + p.name
		}
	}
	return addr.Hex()
}

// codeFacts is what a chain says about new code for a contract.
type codeFacts struct {
	Hash    common.Hash // SHA-256 of the code at that address
	Accepts bool        // the contract would take it
	InUse   common.Address
}

func readCode(ctx context.Context, c caller, target, code common.Address) (f codeFacts, err error) {
	if f.InUse, err = read1[common.Address](ctx, c, &proxyABI, target, nil, "currentCode"); err != nil {
		return f, err
	}
	if f.Accepts, err = read1[bool](ctx, c, &proxyABI, target, nil, "acceptsCode", code); err != nil {
		return f, err
	}
	b, err := c.(*ethclient.Client).CodeAt(ctx, code, nil)
	f.Hash = sha256.Sum256(b)
	return f, err
}

// codeOf reads them on the contract's own chain: SteemVM through the validator's
// own node, BNB through two providers that must agree.
func codeOf(ctx context.Context, cfg Config, h *Hub, p part, code common.Address) (codeFacts, error) {
	if !p.remote {
		return readCode(ctx, h.c, p.addr, code)
	}
	remote, err := openRemote(ctx, cfg, h)
	if err != nil {
		return codeFacts{}, err
	}
	got, _, err := onTwo(ctx, remote, func(ctx context.Context, c *ethclient.Client) (codeFacts, error) {
		return readCode(ctx, c, p.addr, code)
	})
	if err != nil {
		return codeFacts{}, err
	}
	if got[0] != got[1] {
		return codeFacts{}, errDisagree
	}
	return got[0], nil
}

// checkCode refuses to vote for code that isn't the published one. The code in use
// is always fine: a vote for it stops an upgrade that waits.
func checkCode(ctx context.Context, cfg Config, h *Hub, p part, code common.Address, unpublished bool, out io.Writer) error {
	f, err := codeOf(ctx, cfg, h, p, code)
	if err != nil {
		return fmt.Errorf("can't check the new code: %w", err)
	}
	switch {
	case f.InUse == code:
		fmt.Fprintf(out, "%s is the code the %s uses already: this only stops an upgrade that waits\n", code, p.name)
		return nil
	case !f.Accepts:
		return fmt.Errorf("not voting: there is no code for the %s at %s", p.name, code)
	case f.Hash == publishedCode[p.name]:
		fmt.Fprintf(out, "%s holds the %s of this release (SHA-256 %s)\n", code, p.name, f.Hash)
		return nil
	case !unpublished:
		return fmt.Errorf("not voting: the code at %s has the SHA-256 %s, but the %s of this oracle release has %s. Update the oracle first. "+
			"If you checked the code yourself, add --unpublished", code, f.Hash, p.name, publishedCode[p.name])
	}
	fmt.Fprintf(out, "WARNING: %s holds code this oracle release doesn't know (SHA-256 %s)\n", code, f.Hash)
	return nil
}

// checkUpgradeVote is checkCode for a vote someone else opened.
func checkUpgradeVote(ctx context.Context, cfg Config, h *Hub, a Action, unpublished bool, out io.Writer) error {
	list, err := h.parts(ctx)
	if err != nil {
		return err
	}
	p, err := partAt(list, a.Target)
	if err != nil {
		return err
	}
	if p.remote != (a.Kind == KindUpgradeRemote) {
		return fmt.Errorf("the %s is on the other chain", p.name)
	}
	return checkCode(ctx, cfg, h, p, common.BigToAddress(a.Value), unpublished, out)
}

// upgradeVote turns `upgrade <contract> <address>|cancel` into an action.
func upgradeVote(ctx context.Context, cfg Config, h *Hub, args []string, out io.Writer) (uint8, common.Address, *big.Int, error) {
	args, unpublished := withoutFlag(args, "--unpublished")
	fail := func(err error) (uint8, common.Address, *big.Int, error) { return 0, common.Address{}, nil, err }
	if len(args) != 2 {
		return fail(errors.New("upgrade needs a contract and the address of its new code, or: cancel\n\n" + Usage))
	}
	list, err := h.parts(ctx)
	if err != nil {
		return fail(err)
	}
	p, err := partNamed(list, args[0])
	if err != nil {
		return fail(err)
	}
	var code common.Address
	if args[1] == "cancel" {
		f, err := codeOf(ctx, cfg, h, p, p.addr)
		if err != nil {
			return fail(err)
		}
		code = f.InUse
	} else if common.IsHexAddress(args[1]) {
		code = common.HexToAddress(args[1])
	} else {
		return fail(fmt.Errorf("%q is not an address", args[1]))
	}
	if err := checkCode(ctx, cfg, h, p, code, unpublished, out); err != nil {
		return fail(err)
	}
	kind := KindUpgradeLocal
	if p.remote {
		kind = KindUpgradeRemote
	}
	return kind, p.addr, new(big.Int).SetBytes(code[:]), nil
}

func withoutFlag(args []string, flag string) ([]string, bool) {
	i := slices.Index(args, flag)
	if i < 0 {
		return args, false
	}
	return slices.Delete(slices.Clone(args), i, i+1), true
}

// A price's name is stored as bytes32, padded with zeros.
func feedValue(name string) (*big.Int, error) {
	if strings.EqualFold(name, "none") {
		return new(big.Int), nil
	}
	if name == "" || len(name) > 32 {
		return nil, fmt.Errorf("%q can't be the name of a price", name)
	}
	var b [32]byte
	copy(b[:], name)
	return new(big.Int).SetBytes(b[:]), nil
}

func feedName(v common.Hash) string {
	if v == (common.Hash{}) {
		return "none"
	}
	return string(bytes.TrimRight(v[:], "\x00"))
}

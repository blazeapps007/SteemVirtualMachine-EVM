package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"steemvm/oracle/go/nodepool"
)

// remoteTimeout bounds one request to a public RPC.
const remoteTimeout = 12 * time.Second

// provider is one company's RPC addresses. Two addresses of the same company
// never count as two opinions.
type provider struct {
	name    string
	clients []*ethclient.Client
	next    int
}

// Remote reads BNB through several providers. Nothing read from it is trusted
// until two different providers agree.
type Remote struct {
	chainID uint64
	self    common.Address // decides which providers this validator asks first

	mu        sync.Mutex
	providers map[string]*provider
	pool      *nodepool.Pool
	key       string // the list currently loaded
}

func NewRemote(chainID uint64, self common.Address) *Remote {
	return &Remote{chainID: chainID, self: self}
}

// ParseRPCs reads an operator's own list: "name=url" entries, or bare URLs,
// which are grouped by their domain.
func ParseRPCs(list string) ([]RPC, error) {
	var out []RPC
	for _, e := range strings.Split(list, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		name, addr, ok := strings.Cut(e, "=")
		if !ok || strings.Contains(name, "://") {
			name, addr = "", e
		}
		u, err := url.Parse(addr)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("%q is not an http(s) address", addr)
		}
		if name == "" {
			parts := strings.Split(u.Hostname(), ".")
			name = strings.Join(parts[max(0, len(parts)-2):], ".")
		}
		out = append(out, RPC{Provider: name, Url: addr, Active: true})
	}
	return out, nil
}

// Load replaces the provider list. Every validator starts from different
// providers, chosen by its own address, so one bad provider can't mislead all.
func (r *Remote) Load(list []RPC) error {
	byName := map[string][]string{}
	for _, e := range list {
		if e.Active {
			byName[e.Provider] = append(byName[e.Provider], e.Url)
		}
	}
	if len(byName) < 2 {
		return fmt.Errorf("need RPC addresses from at least 2 providers, have %d", len(byName))
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	rank := func(n string) common.Hash { return crypto.Keccak256Hash(r.self[:], []byte(n)) }
	sort.Slice(names, func(i, j int) bool { return rank(names[i]).Cmp(rank(names[j])) < 0 })
	key := ""
	for _, n := range names {
		key += n + strings.Join(byName[n], " ") + "|"
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if key == r.key {
		return nil
	}
	next := map[string]*provider{}
	for _, n := range names {
		p := &provider{name: n}
		for _, addr := range byName[n] {
			c, err := rpc.DialOptions(context.Background(), addr, rpc.WithHTTPClient(&http.Client{Timeout: remoteTimeout}))
			if err != nil {
				continue
			}
			p.clients = append(p.clients, ethclient.NewClient(c))
		}
		if len(p.clients) > 0 {
			next[n] = p
		}
	}
	if len(next) < 2 {
		return errors.New("fewer than 2 usable RPC providers")
	}
	r.providers, r.key = next, key
	// Commas split pool entries, so provider names must not contain one.
	r.pool = nodepool.New(nodepool.Sticky, names...)
	return nil
}

func (r *Remote) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pool == nil {
		return nil
	}
	return r.pool.Nodes()
}

func (r *Remote) order() ([]*provider, *nodepool.Pool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pool == nil {
		return nil, nil
	}
	var out []*provider
	for _, n := range r.pool.Order() {
		if p := r.providers[strings.TrimSpace(n)]; p != nil {
			out = append(out, p)
		}
	}
	return out, r.pool
}

func (r *Remote) client(p *provider) *ethclient.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	return p.clients[p.next%len(p.clients)]
}

func (r *Remote) failed(p *provider, pool *nodepool.Pool) {
	r.mu.Lock()
	p.next++ // the provider's other address next time
	r.mu.Unlock()
	pool.Fail(p.name)
}

// gasPriceTimeout is short: a slow provider's opinion isn't worth part of a turn.
const gasPriceTimeout = 4 * time.Second

// GasPrice asks every provider at once and takes the middle answer (the higher of
// two). They often disagree by half, so validators that each trusted their own pair
// would report one price and pay another.
func (r *Remote) GasPrice(ctx context.Context) (*big.Int, error) {
	providers, _ := r.order()
	ctx, cancel := context.WithTimeout(ctx, gasPriceTimeout)
	defer cancel()
	answers := make([]*big.Int, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := r.client(p).SuggestGasPrice(ctx); err == nil && v.Sign() > 0 {
				answers[i] = v
			}
		}()
	}
	wg.Wait()
	answers = slices.DeleteFunc(answers, func(v *big.Int) bool { return v == nil })
	if len(answers) < 2 {
		return nil, fmt.Errorf("%d of %d RPC providers told their gas price, 2 are needed", len(answers), len(providers))
	}
	slices.SortFunc(answers, (*big.Int).Cmp)
	return answers[len(answers)/2], nil
}

// onTwo runs f on providers until two of them have answered, asking the first
// two at once. A contract's refusal is an answer; anything else benches the
// provider.
func onTwo[T any](ctx context.Context, r *Remote, f func(context.Context, *ethclient.Client) (T, error)) ([]T, []string, error) {
	return onN(ctx, r, 2, f)
}

// onTwoOrOne is onTwo, except that for something urgent one answer will do if no
// second provider can be reached.
func onTwoOrOne[T any](ctx context.Context, r *Remote, urgent bool, f func(context.Context, *ethclient.Client) (T, error)) ([]T, error) {
	got, _, err := onTwo(ctx, r, f)
	if err != nil && urgent {
		got, _, err = onN(ctx, r, 1, f)
	}
	return got, err
}

func onN[T any](ctx context.Context, r *Remote, n int, f func(context.Context, *ethclient.Client) (T, error)) ([]T, []string, error) {
	providers, pool := r.order()
	if len(providers) < n {
		return nil, nil, fmt.Errorf("need %d RPC providers, have %d", n, len(providers))
	}
	type answer struct {
		v   T
		err error
	}
	var got []T
	var names []string
	var errs []error
	for i := 0; i < len(providers) && len(got) < n; {
		batch := providers[i:min(len(providers), i+n-len(got))]
		i += len(batch)
		ch := make([]answer, len(batch))
		var wg sync.WaitGroup
		for k, p := range batch {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
				defer cancel()
				v, err := f(cctx, r.client(p))
				ch[k] = answer{v, err}
			}()
		}
		wg.Wait()
		for k, a := range ch {
			var rev *RevertError
			if a.err != nil && !errors.As(a.err, &rev) {
				if ctx.Err() == nil {
					r.failed(batch[k], pool)
				}
				errs = append(errs, fmt.Errorf("%s: %w", batch[k].name, a.err))
				continue
			}
			pool.OK(batch[k].name)
			if a.err != nil {
				return nil, nil, a.err
			}
			got = append(got, a.v)
			names = append(names, batch[k].name)
		}
	}
	if len(got) < n {
		return nil, nil, fmt.Errorf("only %d of %d RPC providers answered: %w", len(got), n, errors.Join(errs...))
	}
	return got, names, nil
}

// finalized is the chain's newest irreversible block.
func finalized(ctx context.Context, c *ethclient.Client) (uint64, error) {
	h, err := c.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return 0, fmt.Errorf("finalized block: %w", err)
	}
	return h.Number.Uint64(), nil
}

// Balance is the lower of two providers' answers.
func (r *Remote) Balance(ctx context.Context, a common.Address) (*big.Int, error) {
	v, _, err := onTwo(ctx, r, func(ctx context.Context, c *ethclient.Client) (*big.Int, error) {
		return c.BalanceAt(ctx, a, nil)
	})
	if err != nil {
		return nil, err
	}
	if v[0].Cmp(v[1]) < 0 {
		return v[0], nil
	}
	return v[1], nil
}

// CallContract asks one provider. Only for simulating what this oracle is about
// to send: never for something it signs.
func (r *Remote) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	v, _, err := onN(ctx, r, 1, func(ctx context.Context, c *ethclient.Client) ([]byte, error) {
		b, err := c.CallContract(ctx, msg, block)
		if err != nil {
			return nil, explain(err)
		}
		return b, nil
	})
	if err != nil {
		return nil, err
	}
	return v[0], nil
}

// Send broadcasts through two providers; one of them taking it is enough.
func (r *Remote) Send(ctx context.Context, tx *types.Transaction) error {
	providers, _ := r.order()
	var errs []error
	ok := 0
	for _, p := range providers {
		cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
		err := r.client(p).SendTransaction(cctx, tx)
		cancel()
		if err == nil || strings.Contains(err.Error(), "already known") || strings.Contains(err.Error(), "known transaction") {
			if ok++; ok == 2 {
				return nil
			}
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", p.name, err))
	}
	if ok > 0 {
		return nil
	}
	return errors.Join(errs...)
}

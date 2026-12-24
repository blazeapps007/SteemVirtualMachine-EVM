package evmbridge

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"steemvm/oracle/go/nodepool"
)

const (
	// remoteTimeout bounds one request to a public RPC.
	remoteTimeout = 12 * time.Second
	// maxAnswer is the most a provider's answer may hold once it's unpacked. A
	// snapshot takes less than 100 KB.
	maxAnswer = 5 << 20
	// maxBlockAge is how old a provider's newest block may be. One that is stuck
	// shows an old state as if it were now.
	maxBlockAge = 3 * time.Minute
	// lateAnswer is how long a further opinion is waited for once there are enough.
	lateAnswer = 1500 * time.Millisecond
)

var (
	errTooLarge = errors.New("the answer is too large")
	errStuck    = errors.New("its newest block is old")
)

// remoteClient asks a public RPC. It reads only so much of an answer and follows no
// redirect: that would let one provider answer in another's name.
func remoteClient() *http.Client {
	return &http.Client{
		Timeout:       remoteTimeout,
		Transport:     limitedAnswers{http.DefaultTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type limitedAnswers struct{ http.RoundTripper }

func (t limitedAnswers) RoundTrip(q *http.Request) (*http.Response, error) {
	a, err := t.RoundTripper.RoundTrip(q)
	if err == nil { // unpacked by now, if it was compressed
		a.Body = &limitedBody{a.Body, maxAnswer}
	}
	return a, err
}

type limitedBody struct {
	io.ReadCloser
	left int
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errTooLarge
	}
	n, err := b.ReadCloser.Read(p[:min(len(p), b.left)])
	b.left -= n
	return n, err
}

// remoteError is a provider's failure in words that are safe to log: an operator's
// own RPC address often holds an API key, and the provider writes the rest.
type remoteError struct{ error }

var addresses = regexp.MustCompile(`(https?://)(?:[^\s"/@]*@)?([^\s"/?#]+)[^\s"]*`)

func (e remoteError) Error() string {
	s := plain(addresses.ReplaceAllString(e.error.Error(), "$1$2"))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func (e remoteError) Unwrap() error { return e.error }

// plain shows anything but printable ASCII as an escape code. Names, addresses and
// error texts come from others, and may try to change what a terminal shows.
func plain(s string) string {
	q := strconv.QuoteToASCII(s)
	return strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`)
}

// guarded turns a panic into an error, so one bad answer can't end the whole oracle.
func guarded(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return f()
}

// provider is one company's RPC addresses. Two addresses of the same company
// never count as two opinions.
type provider struct {
	name    string
	clients []*ethclient.Client
	next    int
	checked map[*ethclient.Client]bool // it serves the right chain
}

// Remote reads BNB through several providers. Nothing read from it is trusted
// until two different providers agree.
type Remote struct {
	chainID uint64
	self    common.Address // decides which providers this validator asks first
	onWarn  func(about, msg string, err error)

	mu        sync.Mutex
	providers map[string]*provider
	pool      *nodepool.Pool
	key       string // the list currently loaded
}

func NewRemote(chainID uint64, self common.Address) *Remote {
	return &Remote{chainID: chainID, self: self}
}

// orderOf is what a validator's order of providers follows from. It's a secret, or
// someone could look for a provider name that comes first for everybody.
func orderOf(key *ecdsa.PrivateKey) common.Address {
	return common.BytesToAddress(crypto.Keccak256([]byte("order of RPC providers"), crypto.FromECDSA(key)))
}

// companyOf is what counts as one provider: names that differ only in case, spaces or
// dots are the same company. False if a name could pass for another one.
func companyOf(name string) (string, bool) {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteRune(c)
		case !strings.ContainsRune(" .-_", c):
			return "", false
		}
	}
	return b.String(), b.Len() > 0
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
	hosts := map[string]string{} // whose server it is
	for _, e := range list {
		if !e.Active {
			continue
		}
		name, ok := companyOf(e.Provider)
		u, err := url.Parse(e.Url)
		if !ok || err != nil || u.Host == "" {
			r.warn(e.Provider, "bridge: skipping an RPC address", fmt.Errorf("the entry of %q isn't usable", e.Provider))
			continue
		}
		// http is only for an operator's own nodes, which may share a machine.
		if other := hosts[u.Host]; u.Scheme == "https" && other != "" && other != name {
			r.warn(name, "bridge: skipping an RPC address", fmt.Errorf("%s and %s are the same server", other, name))
			continue
		}
		hosts[u.Host] = name
		byName[name] = append(byName[name], e.Url)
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
		p := &provider{name: n, checked: map[*ethclient.Client]bool{}}
		for _, addr := range byName[n] {
			c, err := rpc.DialOptions(context.Background(), addr, rpc.WithHTTPClient(remoteClient()))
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

func (r *Remote) warn(about, msg string, err error) {
	if r.onWarn != nil {
		r.onWarn(about, msg, err)
	}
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

// ready returns a provider's client, once it has shown that it serves this chain.
func (r *Remote) ready(ctx context.Context, p *provider) (*ethclient.Client, error) {
	c := r.client(p)
	r.mu.Lock()
	ok := p.checked[c]
	r.mu.Unlock()
	if ok {
		return c, nil
	}
	id, err := c.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	if id.Cmp(bigU(r.chainID)) != 0 {
		return nil, fmt.Errorf("it serves chain %s, not %d", id, r.chainID)
	}
	r.mu.Lock()
	p.checked[c] = true
	r.mu.Unlock()
	return c, nil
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
			_ = guarded(func() error {
				c, err := r.ready(ctx, p)
				if err != nil {
					return err
				}
				if v, err := c.SuggestGasPrice(ctx); err == nil && v.Sign() > 0 {
					answers[i] = v
				}
				return nil
			})
		}()
	}
	wg.Wait()
	answers = slices.DeleteFunc(answers, func(v *big.Int) bool { return v == nil })
	if len(answers) < 2 {
		return nil, fmt.Errorf("%d of %d RPC providers told their gas price, 2 are needed", len(answers), len(providers))
	}
	slices.SortFunc(answers, (*big.Int).Cmp)
	if len(answers) == 2 && new(big.Int).Div(answers[1], big.NewInt(4)).Cmp(answers[0]) > 0 {
		return nil, fmt.Errorf("two RPC providers name gas prices of %s and %s, and no third one answers", answers[0], answers[1])
	}
	return answers[len(answers)/2], nil
}

// onTwo runs f on providers until two of them have answered.
func onTwo[T any](ctx context.Context, r *Remote, f func(context.Context, *ethclient.Client) (T, error)) ([]T, []string, error) {
	return onN(ctx, r, 2, f)
}

// onTwoOrOne is onTwo, except that for something urgent one answer will do if no
// second provider can be reached.
func onTwoOrOne[T any](ctx context.Context, r *Remote, urgent bool, f func(context.Context, *ethclient.Client) (T, error)) ([]T, error) {
	least := 2
	if urgent {
		least = 1
	}
	got, _, err := ask(ctx, r, 2, least, nil, f)
	return got, err
}

func onN[T any](ctx context.Context, r *Remote, n int, f func(context.Context, *ethclient.Client) (T, error)) ([]T, []string, error) {
	return ask(ctx, r, n, n, nil, f)
}

// agreeing returns what two providers both say. If the first two differ, the others
// are asked as well.
func agreeing[T comparable](ctx context.Context, r *Remote, f func(context.Context, *ethclient.Client) (T, error)) (T, error) {
	same := func(list []T) (T, bool) {
		for i, x := range list {
			if slices.Contains(list[:i], x) {
				return x, true
			}
		}
		var none T
		return none, false
	}
	got, _, err := ask(ctx, r, 2, 2, func(list []T) bool { _, ok := same(list); return ok }, f)
	if err != nil {
		var none T
		return none, err
	}
	x, ok := same(got)
	if !ok {
		return x, errDisagree
	}
	return x, nil
}

// ask runs f on providers, want of them at once, until that many have answered and
// settled is content. A failure benches the provider and the next one is asked. A
// contract's refusal is an answer too, but it takes two of them to believe it. least
// answers will do if there aren't more, and then the slower ones aren't waited for.
func ask[T any](ctx context.Context, r *Remote, want, least int, settled func([]T) bool, f func(context.Context, *ethclient.Client) (T, error)) ([]T, []string, error) {
	providers, pool := r.order()
	if len(providers) < least {
		return nil, nil, fmt.Errorf("need %d RPC providers, have %d", least, len(providers))
	}
	type answer struct {
		i   int
		v   T
		err error
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan answer, len(providers))
	next, running := 0, 0
	start := func() {
		i, p := next, providers[next]
		next++
		running++
		go func() {
			a := answer{i: i}
			a.err = guarded(func() error {
				qctx, done := context.WithTimeout(cctx, remoteTimeout)
				defer done()
				c, err := r.ready(qctx, p)
				if err == nil {
					a.v, err = f(qctx, c)
				}
				return err
			})
			ch <- a
		}()
	}
	var got []answer
	var refused, errs []error
	values := func() (vs []T, names []string) {
		slices.SortFunc(got, func(a, b answer) int { return a.i - b.i })
		for _, a := range got {
			vs, names = append(vs, a.v), append(names, providers[a.i].name)
		}
		return vs, names
	}
	var late <-chan time.Time
	for {
		content := len(got) >= want
		if content && settled != nil {
			vs, _ := values()
			content = settled(vs)
		}
		if content {
			break
		}
		if len(refused) >= min(want, 2) {
			return nil, nil, refused[0]
		}
		need := want - len(got)
		if need <= 0 { // enough answers, but they differ
			need = 1
		}
		for running < need && next < len(providers) {
			start()
		}
		if running == 0 {
			break
		}
		if late == nil && least < want && len(got) >= least {
			late = time.After(lateAnswer)
		}
		var a answer
		select {
		case a = <-ch:
			running--
		case <-late:
			vs, names := values()
			return vs, names, nil
		}
		p := providers[a.i]
		var rev *RevertError
		switch {
		case a.err == nil:
			pool.OK(p.name)
			got = append(got, a)
		case errors.As(a.err, &rev):
			pool.OK(p.name)
			refused = append(refused, a.err)
		default:
			err := remoteError{fmt.Errorf("%s: %w", p.name, a.err)}
			if ctx.Err() == nil {
				r.failed(p, pool)
				r.warn(p.name, "bridge: skipping an RPC provider for now", err)
			}
			errs = append(errs, err)
		}
	}
	vs, names := values()
	switch {
	case len(vs) >= least:
		return vs, names, nil
	case len(vs) == 0 && len(refused) > 0:
		return nil, nil, refused[0]
	case len(refused) > 0:
		return nil, names, fmt.Errorf("%w: %d answered, but %d refused (%s)", errDisagree, len(vs), len(refused), refused[0])
	}
	return nil, nil, fmt.Errorf("only %d of %d RPC providers answered: %w", len(vs), least, errors.Join(errs...))
}

// finalized is the chain's newest irreversible block.
func finalized(ctx context.Context, c *ethclient.Client) (uint64, error) {
	h, err := c.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return 0, fmt.Errorf("finalized block: %w", err)
	}
	return h.Number.Uint64(), nil
}

// fresh fails if a provider's newest block is old: it's stuck, whatever it says.
func fresh(ctx context.Context, c *ethclient.Client) error {
	h, err := c.HeaderByNumber(ctx, nil)
	if err != nil {
		return fmt.Errorf("newest block: %w", err)
	}
	if age := time.Since(unix(h.Time)); age > maxBlockAge {
		return fmt.Errorf("%w (%s)", errStuck, age.Round(time.Second))
	}
	return nil
}

// Balance is the middle of three providers' answers, or the lower of two.
func (r *Remote) Balance(ctx context.Context, a common.Address) (*big.Int, error) {
	v, _, err := ask(ctx, r, 3, 2, nil, func(ctx context.Context, c *ethclient.Client) (*big.Int, error) {
		return c.BalanceAt(ctx, a, nil)
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(v, (*big.Int).Cmp)
	return v[(len(v)-1)/2], nil
}

// Send broadcasts through two providers; one of them taking it is enough.
func (r *Remote) Send(ctx context.Context, tx *types.Transaction) error {
	providers, _ := r.order()
	var errs []error
	ok := 0
	for _, p := range providers {
		cctx, cancel := context.WithTimeout(ctx, remoteTimeout)
		c, err := r.ready(cctx, p)
		if err == nil {
			err = c.SendTransaction(cctx, tx)
		}
		cancel()
		if err == nil || strings.Contains(err.Error(), "already known") || strings.Contains(err.Error(), "known transaction") {
			if ok++; ok == 2 {
				return nil
			}
			continue
		}
		errs = append(errs, remoteError{fmt.Errorf("%s: %w", p.name, err)})
	}
	if ok > 0 {
		return nil
	}
	return errors.Join(errs...)
}

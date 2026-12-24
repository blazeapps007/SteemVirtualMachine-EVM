package evmbridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Both prices behind the messenger fee are on chain already, so an oracle needs no
// website and no API key: Chainlink keeps BNB/USD on BNB Chain, and SteemVM's
// validators vote STEEM/USD (x/oracle/data).

// coinFeeds are Chainlink's BNB/USD feeds by chain
// (docs.chain.link/data-feeds/price-feeds/addresses).
var coinFeeds = map[uint64]common.Address{
	56: common.HexToAddress("0x0567F2323251f0Aab15c8dFb1967E4e8A7D42aeE"),
	97: common.HexToAddress("0x2514895c72f50D8bd4B4F9b1110F0D6bD2c97526"),
}

var priceFeed = common.HexToAddress("0x0000000000000000000000000000000000000902")

const (
	steemPair = "STEEM/USD_External"
	// Chainlink writes BNB/USD every half minute, on the testnet every hour.
	maxCoinAge = 3 * time.Hour
	// SteemVM's price is voted hourly. One this old still beats reporting nothing.
	maxSteemAge = 24 * time.Hour
)

var (
	feedABI = mustABI([]byte(`[{"type":"function","name":"decimals","stateMutability":"view","inputs":[],"outputs":[{"type":"uint8"}]},
{"type":"function","name":"latestRoundData","stateMutability":"view","inputs":[],"outputs":[{"type":"uint80"},{"type":"int256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint80"}]}]`))
	priceABI = mustABI([]byte(`[{"type":"function","name":"getPrice","stateMutability":"view","inputs":[{"type":"string"}],"outputs":[{"type":"uint256"},{"type":"uint256"},{"type":"uint256"}]}]`))
)

// coinPrice is how much STEEM one gas coin of the other chain is worth, and where
// that came from.
func (l *feeLoop) coinPrice() (float64, string, error) {
	if l.cfg.FixedCoinPrice > 0 {
		return l.cfg.FixedCoinPrice, "settings", nil
	}
	p, err := l.chainPrice()
	if err == nil {
		return p, "on chain", nil
	}
	if l.cfg.CoinPrice == nil {
		return 0, "", fmt.Errorf("%w; and no ORACLE_PRICE_SOURCE to fall back on", err)
	}
	p, siteErr := l.cfg.CoinPrice()
	if siteErr != nil {
		return 0, "", errors.Join(err, siteErr)
	}
	return p, "price source", nil
}

func (l *feeLoop) chainPrice() (float64, error) {
	feed, ok := coinFeeds[l.remote.chainID]
	if !ok {
		return 0, fmt.Errorf("no BNB/USD feed is known on chain %d", l.remote.chainID)
	}
	got, _, err := ask(l.ctx, l.remote, 3, 2, nil, func(ctx context.Context, c *ethclient.Client) (float64, error) {
		return feedPrice(ctx, c, feed)
	})
	if err != nil {
		return 0, fmt.Errorf("BNB/USD: %w", err)
	}
	out, err := read(l.ctx, l.hub.c, &priceABI, priceFeed, nil, "getPrice", steemPair)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", steemPair, err)
	}
	steem, err := freshPrice(out[0].(*big.Int), 18, out[2].(*big.Int), maxSteemAge)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", steemPair, err)
	}
	coin, err := middle(got)
	if err != nil {
		return 0, fmt.Errorf("BNB/USD: %w", err)
	}
	return coin / steem, nil
}

// middle is the middle of three prices. Two have to be close: one of them alone could
// make deliveries free or too dear for everybody.
func middle(got []float64) (float64, error) {
	got = slices.Sorted(slices.Values(got))
	if len(got) == 2 && got[1] > 1.05*got[0] {
		return 0, fmt.Errorf("two RPC providers say %g and %g, and no third one answers", got[0], got[1])
	}
	return got[(len(got)-1)/2], nil
}

func feedPrice(ctx context.Context, c caller, feed common.Address) (float64, error) {
	dec, err := read1[uint8](ctx, c, &feedABI, feed, nil, "decimals")
	if err != nil {
		return 0, err
	}
	out, err := read(ctx, c, &feedABI, feed, nil, "latestRoundData")
	if err != nil {
		return 0, err
	}
	return freshPrice(out[1].(*big.Int), dec, out[3].(*big.Int), maxCoinAge)
}

func freshPrice(v *big.Int, decimals uint8, at *big.Int, maxAge time.Duration) (float64, error) {
	if v.Sign() <= 0 || at.Sign() <= 0 || !at.IsInt64() {
		return 0, errors.New("no price")
	}
	if age := time.Since(time.Unix(at.Int64(), 0)); age > maxAge {
		return 0, fmt.Errorf("the price is %s old", age.Round(time.Minute))
	}
	f, _ := new(big.Float).SetInt(v).Float64()
	return f / math.Pow10(int(decimals)), nil
}

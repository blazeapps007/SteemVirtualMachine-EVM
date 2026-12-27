package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cosmossdk.io/log/v2"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"steemvm/app"
	"steemvm/oracle/go/evmbridge"
	"steemvm/oracle/go/relayer"
)

// Bridge to BNB Chain (docs/evm-bridge/SPEC.md, oracle/PROTOCOL.md):
//
//	ORACLE_BRIDGE_ENABLED           default: runs where this release knows a bridge; "false" switches it off
//	ORACLE_BRIDGE_HUB               another SvmBridgeHub address than the one this release knows, for test networks
//	ORACLE_BRIDGE_AUTO_OPEN         "false" to not check a new bridge and vote to open it by itself (default true)
//	ORACLE_BRIDGE_KEY               its own private key; made and kept in the state dir if empty
//	ORACLE_BRIDGE_KEY_OLD           the one before it, if you replaced ORACLE_BRIDGE_KEY: signs until the new one counts
//	ORACLE_NODE_EVM_RPC             the validator's own node, EVM JSON-RPC (default http://steemvm:8545)
//	ORACLE_EVM_RPCS_<chain id>      own RPC addresses instead of the shared list on the hub
//	ORACLE_BRIDGE_PAYEE             who gets this validator's bridge fees (default the operator address)
//	ORACLE_BRIDGE_COIN_PRICE        STEEM per BNB, for test networks; empty = ask ORACLE_PRICE_SOURCE
//	ORACLE_MESSENGER_ENABLED        "true" to also deliver transfers to BNB (default false)
//	ORACLE_MESSENGER_MAX_BNB_PER_DAY most BNB to spend per day on transfers whose fee doesn't cover the gas, and as
//	                                much again on validator sets and votes (default 0.01)
func bridgeConfig(stateDir string, prices relayer.ExternalPriceClient) (evmbridge.Config, error) {
	cfg := evmbridge.Config{
		NodeEVM: envOr("ORACLE_NODE_EVM_RPC", "http://steemvm:8545"), StateDir: stateDir,
	}
	var err error
	if cfg.Published, err = evmbridge.PublishedBridges(); err != nil {
		return cfg, err
	}
	if cfg.AutoOpen, err = envBool("ORACLE_BRIDGE_AUTO_OPEN", true); err != nil {
		return cfg, err
	}
	if hub := strings.TrimSpace(os.Getenv("ORACLE_BRIDGE_HUB")); hub != "" {
		if !common.IsHexAddress(hub) {
			return cfg, errors.New("ORACLE_BRIDGE_HUB must be the hub contract's 0x address, or empty for the official one")
		}
		cfg.Hub = common.HexToAddress(hub)
	}

	// The operator key registers the bridge key and is this validator's address as
	// a messenger on BNB.
	clientCtx, err := newClientContext()
	if err != nil {
		return cfg, err
	}
	kr, err := buildKeyring(clientCtx.Codec)
	if err != nil {
		return cfg, err
	}
	rec, err := kr.Key(keyName)
	if err != nil {
		return cfg, err
	}
	local := rec.GetLocal()
	if local == nil {
		return cfg, errors.New("the operator key can't be read")
	}
	priv, ok := local.PrivKey.GetCachedValue().(cryptotypes.PrivKey)
	if !ok {
		return cfg, errors.New("the operator key can't be read")
	}
	if cfg.OperatorKey, err = crypto.ToECDSA(priv.Bytes()); err != nil {
		return cfg, errors.New("the operator key can't be used for the bridge")
	}
	if cfg.BridgeKey, _, err = evmbridge.BridgeKey(os.Getenv("ORACLE_BRIDGE_KEY"), stateDir); err != nil {
		return cfg, err
	}
	if cfg.OldKey, err = evmbridge.PreviousBridgeKey(os.Getenv("ORACLE_BRIDGE_KEY_OLD"), stateDir); err != nil {
		return cfg, err
	}
	cfg.Unpayable, cfg.In = unpayable(), os.Stdin
	if cfg.BridgeKey.Equal(cfg.OperatorKey) {
		return cfg, errors.New("ORACLE_BRIDGE_KEY must not be the operator key: they would share one account sequence with the price votes")
	}

	for _, e := range os.Environ() {
		if name, v, _ := strings.Cut(e, "="); strings.HasPrefix(name, "ORACLE_EVM_RPCS_") && strings.TrimSpace(v) != "" {
			if cfg.RPCs != nil {
				return cfg, errors.New("set only one ORACLE_EVM_RPCS_<chain id>: the bridge has one other chain")
			}
			if cfg.RPCs, err = evmbridge.ParseRPCs(v); err != nil {
				return cfg, fmt.Errorf("%s: %w", name, err)
			}
			if _, err := fmt.Sscan(strings.TrimPrefix(name, "ORACLE_EVM_RPCS_"), &cfg.RPCChainID); err != nil {
				return cfg, fmt.Errorf("%s: the name must end in a chain id", name)
			}
		}
	}

	if cfg.Messenger, err = envBool("ORACLE_MESSENGER_ENABLED", false); err != nil {
		return cfg, err
	}
	if cfg.MessengerMaxCost, err = evmbridge.ParseUnits(envOr("ORACLE_MESSENGER_MAX_BNB_PER_DAY", "0.01")); err != nil {
		return cfg, fmt.Errorf("ORACLE_MESSENGER_MAX_BNB_PER_DAY: %w", err)
	}
	if p := strings.TrimSpace(os.Getenv("ORACLE_BRIDGE_PAYEE")); p != "" {
		if !common.IsHexAddress(p) {
			return cfg, errors.New("ORACLE_BRIDGE_PAYEE must be a 0x address")
		}
		cfg.Payee = common.HexToAddress(p)
	}
	// Test chains whose gas coin has no market get a fixed price.
	if s := strings.TrimSpace(os.Getenv("ORACLE_BRIDGE_COIN_PRICE")); s != "" {
		if cfg.FixedCoinPrice, err = strconv.ParseFloat(s, 64); err != nil || !(cfg.FixedCoinPrice > 0) || math.IsInf(cfg.FixedCoinPrice, 0) {
			return cfg, fmt.Errorf("ORACLE_BRIDGE_COIN_PRICE: %q is not a price", s)
		}
	}
	cfg.CoinPrice = coinPrice(prices)
	return cfg, nil
}

// unpayable tells which addresses SteemVM never pays: the system accounts.
func unpayable() func(common.Address) bool {
	blocked := app.BlockedAddresses()
	return func(a common.Address) bool { return blocked[sdk.AccAddress(a[:]).String()] }
}

// coinPrice asks the price source this oracle already uses how much STEEM one BNB is
// worth. It's the backup for the prices on chain. Nil if there is no source.
func coinPrice(prices relayer.ExternalPriceClient) func() (float64, error) {
	if prices == nil {
		return nil
	}
	return func() (price float64, err error) {
		defer func() { // a decimal overflows on an absurd price
			if p := recover(); p != nil {
				err = fmt.Errorf("the price source's answer makes no sense: %v", p)
			}
		}()
		usd, err := prices.FetchUSDPrices([]string{"BNB", "STEEM"})
		if err != nil {
			return 0, err
		}
		bnb, steem := usd["BNB"], usd["STEEM"]
		if bnb.IsNil() || steem.IsNil() || !bnb.IsPositive() || !steem.IsPositive() {
			return 0, errors.New("the price source has no price for BNB or STEEM")
		}
		return bnb.Quo(steem).Float64()
	}
}

// startBridge runs the bridge beside the Steem relayer, unless ORACLE_BRIDGE_ENABLED is
// false or this release knows no bridge. Nothing that's wrong with it, a setting or a damaged file, may stop the price
// votes and attestations: it's logged again and again instead.
func startBridge(ctx context.Context, logger log.Logger, stateDir string, prices relayer.ExternalPriceClient) {
	known, err := evmbridge.PublishedBridges()
	asked := strings.TrimSpace(os.Getenv("ORACLE_BRIDGE_ENABLED")) != ""
	enabled := false
	if err == nil {
		enabled, err = envBool("ORACLE_BRIDGE_ENABLED", len(known) > 0)
	}
	if err == nil && !enabled {
		return
	}
	var cfg evmbridge.Config
	if err == nil {
		cfg, err = bridgeConfig(stateDir, prices)
		cfg.Optional = !asked
	}
	logger = logger.With("module", "evm-bridge")
	if err == nil {
		go evmbridge.RunForever(ctx, cfg, logger)
		return
	}
	go func() {
		for {
			logger.Error("THE BRIDGE ISN'T RUNNING: fix this and restart the oracle", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Minute):
			}
		}
	}()
}

// bridgeCommand handles `steem-oracle-go bridge ...`.
func bridgeCommand(logger log.Logger, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Print(evmbridge.Usage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	prices, err := externalPrices(logger)
	if err != nil {
		return err
	}
	cfg, err := bridgeConfig(envOr("ORACLE_STATE_DIR", "/oracle-data"), prices)
	if err != nil {
		return err
	}
	if args[0] == "run" {
		evmbridge.RunForever(ctx, cfg, logger.With("module", "evm-bridge"))
		return nil
	}
	return evmbridge.Command(ctx, cfg, args, os.Stdout)
}

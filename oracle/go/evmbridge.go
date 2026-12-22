package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"cosmossdk.io/log/v2"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"steemvm/oracle/go/evmbridge"
)

// Bridge to BNB Chain (docs/evm-bridge/SPEC.md, oracle/PROTOCOL.md):
//
//	ORACLE_BRIDGE_ENABLED           "true" to run it (default false)
//	ORACLE_BRIDGE_HUB               the SvmBridgeHub address on SteemVM
//	ORACLE_BRIDGE_KEY               its own private key; made and kept in the state dir if empty
//	ORACLE_NODE_EVM_RPC             the validator's own node, EVM JSON-RPC (default http://steemvm:8545)
//	ORACLE_EVM_RPCS_<chain id>      own RPC addresses instead of the shared list on the hub
//	ORACLE_RELAYER_ENABLED          "true" to also deliver transfers to BNB (default false)
//	ORACLE_RELAYER_MIN_FEE          skip transfers that pay less STEEM than this (default 0.1)
//	ORACLE_RELAYER_PAYEE            who gets the fees (default the operator address)
//	ORACLE_RELAYER_MAX_BNB_PER_DAY  most BNB to spend on gas per day (default 0.01)
func bridgeConfig(stateDir string) (evmbridge.Config, error) {
	cfg := evmbridge.Config{
		NodeEVM: envOr("ORACLE_NODE_EVM_RPC", "http://steemvm:8545"), StateDir: stateDir,
	}
	hub := strings.TrimSpace(os.Getenv("ORACLE_BRIDGE_HUB"))
	if !common.IsHexAddress(hub) {
		return cfg, errors.New("ORACLE_BRIDGE_HUB must be the hub contract's 0x address")
	}
	cfg.Hub = common.HexToAddress(hub)

	// The operator key registers the bridge key and is this validator's address as
	// a relayer on BNB.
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

	if cfg.Relayer, err = envBool("ORACLE_RELAYER_ENABLED", false); err != nil {
		return cfg, err
	}
	for _, a := range []struct {
		name, def string
		to        **big.Int
	}{
		{"ORACLE_RELAYER_MIN_FEE", "0.1", &cfg.RelayerMinFee},
		{"ORACLE_RELAYER_MAX_BNB_PER_DAY", "0.01", &cfg.RelayerMaxCost},
	} {
		if *a.to, err = evmbridge.ParseUnits(envOr(a.name, a.def)); err != nil {
			return cfg, fmt.Errorf("%s: %w", a.name, err)
		}
	}
	if p := strings.TrimSpace(os.Getenv("ORACLE_RELAYER_PAYEE")); p != "" {
		if !common.IsHexAddress(p) {
			return cfg, errors.New("ORACLE_RELAYER_PAYEE must be a 0x address")
		}
		cfg.RelayerPayee = common.HexToAddress(p)
	}
	return cfg, nil
}

// startBridge runs the bridge beside the relayer when ORACLE_BRIDGE_ENABLED is
// true. A wrong setting stops the oracle from starting; an unreachable node
// doesn't, and is retried.
func startBridge(ctx context.Context, logger log.Logger, stateDir string) error {
	enabled, err := envBool("ORACLE_BRIDGE_ENABLED", false)
	if err != nil || !enabled {
		return err
	}
	cfg, err := bridgeConfig(stateDir)
	if err != nil {
		return err
	}
	go evmbridge.RunForever(ctx, cfg, logger.With("module", "evm-bridge"))
	return nil
}

// bridgeCommand handles `steem-oracle-go bridge ...`.
func bridgeCommand(logger log.Logger, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Print(evmbridge.Usage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := bridgeConfig(envOr("ORACLE_STATE_DIR", "/oracle-data"))
	if err != nil {
		return err
	}
	if args[0] == "run" {
		evmbridge.RunForever(ctx, cfg, logger.With("module", "evm-bridge"))
		return nil
	}
	return evmbridge.Command(ctx, cfg, args, os.Stdout)
}

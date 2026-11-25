"""Command ``python -m steemvm_oracle.main``: the standalone SteemVM bridge
oracle (Python client). Mirrors ``oracle/go/main.go``, adapted for this
client's REST-only transport (``oracle/PROTOCOL.md`` SS4).

Configuration is entirely from environment variables (see ``oracle/.env.example``):

    ORACLE_STEEM_RPC      (required) Steem RPC to scan, e.g. https://api.steemit.com
    ORACLE_NODE_REST      SteemVM REST API to broadcast/query against  (default http://steemvm:1317)
    ORACLE_PRIVATE_KEY    validator key as hex (0x... eth_secp256k1)  --+ one of these
    ORACLE_MNEMONIC       validator key as a BIP39 mnemonic            --+ is required
    ORACLE_STATE_DIR      dir for the scan-cursor / price-feeder state files  (default /oracle-data)
    ORACLE_POLL_INTERVAL  Steem poll cadence                    (default 15s)
    ORACLE_MAX_BLOCKS     max Steem blocks scanned per cycle     (default 100)
    ORACLE_START_BLOCK    fresh-scan start: a block number, or "latest" to start
                           at Steem's current tip (new validators skip all history)
                           (default 0 = use the chain's relayer_start_block anchor)
    ORACLE_SBD_SYMBOL     Steem symbol that counts as bridgeable SBD (default "SBD");
                           set to "" to disable SBD bridging
    ORACLE_PRICE_SOURCE   "cmc" (default) or "coingecko" -- which external client prices
                           STEEM/USD_External + SBD/USD_External (see oracle/PROTOCOL.md SS7)
    ORACLE_CMC_API_KEY    CoinMarketCap API key. Required when ORACLE_PRICE_SOURCE=cmc;
                           empty skips those two pairs.
    ORACLE_CMC_BASE_URL   CoinMarketCap API base URL (default the production API)
    ORACLE_COINGECKO_API_KEY   CoinGecko API key. Optional when ORACLE_PRICE_SOURCE=coingecko --
                                empty just uses CoinGecko's public rate limit.
    ORACLE_COINGECKO_BASE_URL  CoinGecko API base URL (default the public API; set to
                                https://pro-api.coingecko.com for a pro-tier key)
    ORACLE_GAS_PRICES     price-feed txs are NOT fee-exempt, unlike bridge attestations
                           (default "1000000000asteem"; see oracle/PROTOCOL.md SS3)

The svm.bank multisig signer (opt-in; runs in its own thread beside the relay):

    ORACLE_MULTISIG_ENABLED              "true" to run the signer (default false)
    ORACLE_STEEM_ACTIVE_WIF              the validator's Steem ACTIVE key -- the only Steem secret
    ORACLE_STEEM_RPCS                    comma-separated Steem nodes, own node first (ORACLE_STEEM_RPC is added last)
    ORACLE_MULTISIG_INTERVAL             pass interval (default 10s)
    ORACLE_MULTISIG_THRESHOLD_PERCENT    svm.bank threshold, percent of 10000 (default 75)
    ORACLE_MULTISIG_REWEIGHT_TOLERANCE   weight points before a reweight is proposed (default 50)
    ORACLE_MULTISIG_PAYOUT_MARGIN_BLOCKS never pay this close to the SVM refund (default 14400)
    ORACLE_MULTISIG_PROPOSE / _EXECUTE   "false" to only vote (default true)
    ORACLE_MULTISIG_DRY_RUN              "true" to log decisions without publishing (default false)
    ORACLE_MULTISIG_MAX_PER_TX_STEEM/SBD optional per-payout cap, e.g. "500.000" (default none)
"""

from __future__ import annotations

import logging
import signal
import sys
import threading
from types import FrameType
from typing import Optional

from . import _protopath  # noqa: F401
from .broadcast import RestClient
from .config import Config, parse_duration_seconds
from .keys import Keypair, from_mnemonic, from_private_key_hex
from .multisig.signer import Signer, SignerConfigError, build_signer_config
from .multisig.svm import RestSVM
from .nodepool import parse as parse_nodes
from .pricefeeder import CompositePriceSource
from .pricesources.cmc import CMCClient
from .pricesources.coingecko import CoinGeckoClient
from .pricesources.steem_prices import SteemPriceSource
from .relayer import run
from .steem_client import SteemClient

logger = logging.getLogger("steemvm_oracle.main")


def _env(env: dict, key: str, default: str = "") -> str:
    return env.get(key, "").strip() or default


def build_config(env: dict) -> tuple[str, str, str, Config]:
    """Returns (steem_rpc, node_rest, state_dir, Config)."""
    steem_rpc = _env(env, "ORACLE_STEEM_RPC")
    if not steem_rpc:
        raise SystemExit("ORACLE_STEEM_RPC is required (the Steem RPC to scan)")
    # All Steem nodes: ORACLE_STEEM_RPCS (own node first) plus ORACLE_STEEM_RPC;
    # every Steem read is spread over them and a failing node is skipped.
    steem_rpc = ",".join(parse_nodes(env.get("ORACLE_STEEM_RPCS", ""), steem_rpc))
    node_rest = _env(env, "ORACLE_NODE_REST", "http://steemvm:1317")
    state_dir = _env(env, "ORACLE_STATE_DIR", "/oracle-data")

    cfg = Config(steem_rpc_url=steem_rpc)
    # Defaults to "SBD" now that the chain supports asbd bridging. Unset ->
    # "SBD"; explicitly ORACLE_SBD_SYMBOL="" -> disabled (_env's "or default"
    # can't tell "unset" from "set empty", so check presence directly).
    cfg.sbd_symbol = env["ORACLE_SBD_SYMBOL"].strip() if "ORACLE_SBD_SYMBOL" in env else "SBD"

    poll_interval = _env(env, "ORACLE_POLL_INTERVAL")
    if poll_interval:
        try:
            cfg.poll_interval_seconds = parse_duration_seconds(poll_interval)
        except ValueError as exc:
            raise SystemExit(f"ORACLE_POLL_INTERVAL is not a valid duration (e.g. 3s): {exc}") from exc

    max_blocks = _env(env, "ORACLE_MAX_BLOCKS")
    if max_blocks:
        try:
            cfg.max_blocks_per_poll = int(max_blocks)
        except ValueError as exc:
            raise SystemExit(f"ORACLE_MAX_BLOCKS must be a valid unsigned integer: {exc}") from exc

    # ORACLE_START_BLOCK: where a *fresh* oracle (no saved cursor yet)
    # begins its Steem scan. Ignored once a cursor exists in the state dir.
    start_block_raw = _env(env, "ORACLE_START_BLOCK").lower()
    if start_block_raw in ("", "0"):
        pass  # cfg.start_block stays 0 -> use on-chain relayer_start_block, else tip
    elif start_block_raw in ("latest", "now", "tip"):
        lib = SteemClient(steem_rpc).last_irreversible_block()
        cfg.start_block = lib
        logger.info("oracle will start from the current Steem tip: start_block=%d", lib)
    else:
        try:
            cfg.start_block = int(start_block_raw, 10)
        except ValueError as exc:
            raise SystemExit(f'ORACLE_START_BLOCK must be a block number or "latest": {exc}') from exc

    return steem_rpc, node_rest, state_dir, cfg


def build_keypair(env: dict) -> Keypair:
    priv_hex = _env(env, "ORACLE_PRIVATE_KEY")
    mnemonic = _env(env, "ORACLE_MNEMONIC")
    if priv_hex:
        try:
            return from_private_key_hex(priv_hex)
        except ValueError as exc:
            raise SystemExit(f"ORACLE_PRIVATE_KEY is not valid: {exc}") from exc
    if mnemonic:
        try:
            return from_mnemonic(mnemonic)
        except ValueError as exc:
            raise SystemExit(f"ORACLE_MNEMONIC is not valid: {exc}") from exc
    raise SystemExit("provide the signing key via ORACLE_PRIVATE_KEY (hex) or ORACLE_MNEMONIC")


def build_price_source(env: dict, steem_rpc: str) -> tuple[Optional[CompositePriceSource], str]:
    """Returns (price_source_or_None, gas_prices). Price-feed txs are NOT
    fee-exempt (unlike bridge attestations -- see oracle/PROTOCOL.md SS3), so
    gas_prices must be non-empty for the feeder to activate. Defaults to
    1000000000asteem (matches Instructions/app.toml.example's
    minimum-gas-prices and this chain's EVM feemarket base_fee) rather than
    leaving the feeder silently disabled -- a missed whitelisted price pair
    is a missed duty and counts toward jailing/slashing the same as skipping
    it any other way."""
    gas_prices = _env(env, "ORACLE_GAS_PRICES", "1000000000asteem")

    # ORACLE_PRICE_SOURCE picks which external client prices
    # STEEM/USD_External + SBD/USD_External -- "cmc" (default, for existing
    # operators whose .env predates this option) or "coingecko". Unlike
    # CMC's key, CoinGecko's is optional: its public /simple/price endpoint
    # works keyless, just at a lower rate limit.
    external = None
    source = _env(env, "ORACLE_PRICE_SOURCE", "cmc")
    if source == "cmc":
        cmc_key = _env(env, "ORACLE_CMC_API_KEY")
        if cmc_key:
            external = CMCClient(cmc_key, _env(env, "ORACLE_CMC_BASE_URL"))
        else:
            logger.info("price feeder: ORACLE_CMC_API_KEY not set, STEEM/USD_External and SBD/USD_External will be skipped")
    elif source == "coingecko":
        cg_key = _env(env, "ORACLE_COINGECKO_API_KEY")
        if not cg_key:
            logger.info("price feeder: ORACLE_COINGECKO_API_KEY not set, using CoinGecko's public rate limit")
        external = CoinGeckoClient(cg_key, _env(env, "ORACLE_COINGECKO_BASE_URL"))
    else:
        raise SystemExit(f'unknown ORACLE_PRICE_SOURCE {source!r}: must be "cmc" or "coingecko"')

    steem_source = SteemPriceSource(SteemClient(steem_rpc))
    logger.info("price feeder enabled: gas_prices=%s", gas_prices)
    return CompositePriceSource(external=external, steem=steem_source), gas_prices


def build_multisig_signer(env: dict, steem_rpc: str, node_rest: str, state_dir: str,
                          keypair: Keypair) -> Optional[Signer]:
    """The svm.bank signer when ORACLE_MULTISIG_ENABLED is true, else None. A
    misconfiguration (a forbidden owner/posting key variable, a bad active key,
    a failed conformance selftest) stops the oracle rather than running
    half-armed."""
    try:
        cfg = build_signer_config(env, steem_rpc, state_dir)
        if cfg is None:
            return None
        signer = Signer(cfg, RestSVM(RestClient(node_rest), keypair.valoper_address), env=env)
    except SignerConfigError as exc:
        raise SystemExit(str(exc)) from exc
    logger.info("svm.bank multisig signer enabled: nodes=%d interval=%ss threshold_percent=%d dry_run=%s",
                len(cfg.nodes), cfg.interval, cfg.policy.threshold_percent, cfg.dry_run)
    return signer


def main() -> None:
    import os

    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s steem-oracle: %(message)s")

    env = dict(os.environ)
    steem_rpc, node_rest, state_dir, cfg = build_config(env)
    keypair = build_keypair(env)
    logger.info("oracle key loaded: address=%s node_rest=%s steem_rpc=%s", keypair.address, node_rest, steem_rpc)

    price_source, gas_prices = build_price_source(env, steem_rpc)
    signer = build_multisig_signer(env, steem_rpc, node_rest, state_dir, keypair)

    # Cancel cleanly on SIGINT/SIGTERM so the container stops promptly.
    stop = threading.Event()
    if signer is not None:
        threading.Thread(target=signer.run, args=(stop,), name="svm-bank-signer", daemon=True).start()

    def _handle_signal(signum: int, frame: Optional[FrameType]) -> None:  # noqa: ARG001
        logger.info("received signal %s, shutting down", signum)
        stop.set()

    signal.signal(signal.SIGINT, _handle_signal)
    signal.signal(signal.SIGTERM, _handle_signal)

    try:
        run(keypair, node_rest, cfg, state_dir, price_source, gas_prices, stop)
    except Exception:
        logger.exception("oracle exited")
        sys.exit(1)


if __name__ == "__main__":
    main()

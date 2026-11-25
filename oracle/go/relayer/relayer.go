package relayer

import (
	"context"
	"fmt"
	"strings"
	"time"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"

	"github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"steemvm/x/oracle/bridge/types"
	oracledatatypes "steemvm/x/oracle/data/types"
)

// Run drives the Steem relayer loop until ctx is canceled. It is a pure
// library entry point: the standalone oracle binary supplies a fully-built
// clientCtx (codec + in-memory keyring holding cfg.KeyName), the SteemVM node
// RPC endpoint to broadcast/query against, the relayer Config, and a directory
// for the scan-cursor state file. Every cycle failure is logged and retried;
// Run only returns on ctx cancellation or a fatal setup error.
//
// priceSource, if non-nil, activates the price feeder (x/oracle/data) on the
// same poll loop: gasPrices must be set too (price-feed txs are NOT
// fee-exempt — see oracle/PROTOCOL.md §3). A nil priceSource idles the
// feeder entirely, same as today's default.
func Run(ctx context.Context, logger cycleLogger, clientCtx client.Context, nodeRPC string, cfg Config, stateDir string, priceSource PriceSource, gasPrices string) error {
	// Resolve the signing key from the supplied keyring.
	if clientCtx.Keyring == nil {
		return fmt.Errorf("no keyring available on client context")
	}
	record, err := clientCtx.Keyring.Key(cfg.KeyName)
	if err != nil {
		return fmt.Errorf("key %q not found in keyring: %w", cfg.KeyName, err)
	}
	signerAddr, err := record.GetAddress()
	if err != nil {
		return fmt.Errorf("cannot read key address: %w", err)
	}
	valoperAddr := sdk.ValAddress(signerAddr).String()

	// Connect to the SteemVM node RPC (broadcast + ABCI queries route through it).
	rpcClient, err := NewNodeRPC(nodeRPC)
	if err != nil {
		return fmt.Errorf("cannot create node RPC client for %q: %w", nodeRPC, err)
	}
	clientCtx = clientCtx.
		WithClient(rpcClient).
		WithFromName(cfg.KeyName).
		WithFromAddress(signerAddr).
		WithBroadcastMode("sync")

	// Wait until the node is up and synced, then learn the chain-id.
	chainID := waitForLocalNode(ctx, logger, rpcClient)
	if chainID == "" {
		return ctx.Err() // ctx canceled
	}
	clientCtx = clientCtx.WithChainID(chainID)

	steem := NewSteemClient(cfg.SteemRPCURL)
	bridgeQuery := types.NewQueryClient(clientCtx)
	stakingQuery := stakingtypes.NewQueryClient(clientCtx)
	oracledataQuery := oracledatatypes.NewQueryClient(clientCtx)

	state, err := LoadState(stateDir)
	if err != nil {
		return fmt.Errorf("cannot load state from %q: %w", stateDir, err)
	}

	feeder := Feeder{Validator: signerAddr.String(), Source: priceSource}
	// lastHandledPeriod guards against re-firing Step (and re-paying gas) more
	// than once per vote period across ticks; 0 is a safe "never handled"
	// sentinel in practice (a chain's genesis-era period 0 sees at most a
	// handful of redundant prevotes, harmless).
	var lastHandledPeriod uint64
	// Why the price feeder is currently idle ("" when active), so the idle and
	// resume messages are logged once per change rather than every tick.
	var priceIdleReason string

	logger.Info("steem oracle started",
		"steem_rpc", cfg.SteemRPCURL, "node_rpc", nodeRPC, "chain_id", chainID,
		"signer", signerAddr.String(), "valoper", valoperAddr,
		"poll_interval", cfg.PollInterval.String(), "last_scanned_block", state.LastScannedBlock,
		"price_feeder_enabled", priceSource != nil)

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	notBondedLogged := false
	var anchor steemAnchor
	// Heartbeat: "idle"/"waiting" states below are debug-level (filtered out
	// by default), so without this, a quiet cycle — no new transfers to
	// attest, which is most cycles most of the time — produces zero output
	// at all. This is what makes a perfectly healthy client look dead.
	const heartbeatEvery = 10
	tickCount := 0

	for {
		select {
		case <-ctx.Done():
			logger.Info("steem oracle stopped")
			return nil
		case <-ticker.C:
		}

		if err := runCycle(ctx, logger, cfg, clientCtx, steem, bridgeQuery, stakingQuery, signerAddr, valoperAddr, stateDir, &state, &notBondedLogged, &anchor); err != nil {
			logger.Error("steem oracle cycle failed", "err", err)
		}

		tickCount++
		if tickCount%heartbeatEvery == 0 {
			logger.Info("steem oracle heartbeat", "last_scanned_block", state.LastScannedBlock)
		}

		if priceSource != nil {
			if err := runPriceFeederCycle(ctx, logger, clientCtx, oracledataQuery, stakingQuery, valoperAddr, feeder, gasPrices, stateDir, &lastHandledPeriod, &priceIdleReason); err != nil {
				logger.Error("price feeder cycle failed", "err", err)
			}
		}
	}
}

// runPriceFeederCycle checks whether the chain has entered a new vote period
// since the last handled one and, if so, runs one Feeder.Step: reveals the
// prior period's commit (if still in the reveal window) and/or commits a
// fresh prevote, broadcasting whatever messages result and persisting the
// new commit state. A no-op (same period as last time) costs nothing.
func runPriceFeederCycle(
	ctx context.Context,
	logger cycleLogger,
	clientCtx client.Context,
	oracledataQuery oracledatatypes.QueryClient,
	stakingQuery stakingtypes.QueryClient,
	valoperAddr string,
	feeder Feeder,
	gasPrices string,
	stateDir string,
	lastHandledPeriod *uint64,
	idleReason *string,
) error {
	paramsResp, err := oracledataQuery.Params(ctx, &oracledatatypes.QueryParamsRequest{})
	if err != nil {
		return fmt.Errorf("querying oracledata params: %w", err)
	}
	votePeriod := paramsResp.Params.VotePeriod
	if votePeriod == 0 {
		return fmt.Errorf("oracledata vote period is zero")
	}

	status, err := clientCtx.Client.Status(ctx)
	if err != nil {
		return fmt.Errorf("querying node status: %w", err)
	}
	height := uint64(status.SyncInfo.LatestBlockHeight) //nolint:gosec // block heights never approach int64 overflow
	period := height / votePeriod

	if period == *lastHandledPeriod {
		return nil // already acted this period; wait for the next boundary
	}

	// Only a bonded, unjailed validator's prevotes/votes can land. A jailed one
	// would broadcast a failing — and fee-paying — tx every vote period, so
	// broadcast nothing (and fetch no prices) until it's back. Skipping periods
	// is safe: Step only ever reveals the commit from the period right before,
	// so a commit stranded by a jailed gap is abandoned, never mis-revealed.
	canSubmit, reason, lookupErr := queryValidatorCanSubmit(ctx, stakingQuery, valoperAddr)
	if !canSubmit {
		if *idleReason != reason {
			logger.Info("price feeder idle: not broadcasting", "reason", reason, "valoper", valoperAddr)
			*idleReason = reason
		}
		if lookupErr == nil {
			*lastHandledPeriod = period // a definitive answer: skip this period
		}
		return nil
	}
	if *idleReason != "" {
		logger.Info("price feeder resuming: validator is bonded and not jailed", "valoper", valoperAddr)
		*idleReason = ""
	}

	prevState, err := LoadFeederState(stateDir)
	if err != nil {
		return fmt.Errorf("cannot load price feeder state from %q: %w", stateDir, err)
	}

	msgs, newState, err := feeder.Step(period, paramsResp.Params.Whitelist, prevState)
	if err != nil {
		// A price-fetch error still lets msgs (a pending reveal, if any)
		// through — only the fresh-prevote half of Step failed.
		logger.Error("price feeder: fetching prices failed", "err", err)
	}
	if len(msgs) == 0 {
		*lastHandledPeriod = period
		return nil
	}

	for _, m := range msgs {
		switch msg := m.(type) {
		case *oracledatatypes.MsgAggregateExchangeRatePrevote:
			logger.Info("submitting price prevote", "period", period, "hash", msg.Hash)
		case *oracledatatypes.MsgAggregateExchangeRateVote:
			logger.Info("submitting price vote", "period", period, "exchange_rates", msg.ExchangeRates)
		}
	}

	txHash, err := BroadcastPriceFeedMsgs(ctx, clientCtx, clientCtx.FromName, msgs, gasPrices)
	if err != nil {
		return fmt.Errorf("broadcasting price feed messages: %w", err)
	}
	logger.Info("price feeder broadcast", "period", period, "count", len(msgs), "tx", txHash)

	if err := SaveFeederState(stateDir, newState); err != nil {
		return fmt.Errorf("saving price feeder state: %w", err)
	}
	*lastHandledPeriod = period
	return nil
}

type cycleLogger interface {
	Info(msg string, keyVals ...any)
	Error(msg string, keyVals ...any)
	Debug(msg string, keyVals ...any)
}

// runCycle performs one poll: check feature flags and bonded status, scan
// new irreversible Steem blocks, attest gateway transfers, advance cursor.
func runCycle(
	ctx context.Context,
	logger cycleLogger,
	cfg Config,
	clientCtx client.Context,
	steem *SteemClient,
	bridgeQuery types.QueryClient,
	stakingQuery stakingtypes.QueryClient,
	signerAddr sdk.AccAddress,
	valoperAddr string,
	stateDir string,
	state *State,
	notBondedLogged *bool,
	anchor *steemAnchor,
) error {
	params, err := bridgeQuery.Params(ctx, &types.QueryParamsRequest{})
	if err != nil {
		return err
	}
	// GatewayAccount is a hardcoded chain constant, never read from params
	// (see x/oracle/bridge/types.GatewayAccount) — this closes off the class
	// of mistake where a stale/wrong configured value silently diverges from
	// what the chain actually enforces.
	gateway := types.GatewayAccount
	if !params.Params.BridgeEnabled && !params.Params.NameServiceEnabled {
		logger.Debug("steem relayer idle: bridge and name service disabled")
		return nil
	}

	// Only a bonded, unjailed validator's attestations count (and only theirs
	// are fee-exempt) — idle quietly otherwise.
	if canSubmit, reason, _ := queryValidatorCanSubmit(ctx, stakingQuery, valoperAddr); !canSubmit {
		if !*notBondedLogged {
			logger.Info("steem relayer idle: not attesting", "reason", reason, "valoper", valoperAddr)
			*notBondedLogged = true
		}
		return nil
	}
	*notBondedLogged = false

	// The chain's Steem anchor (genesis): this oracle's Steem node must agree
	// on the anchor block's ID before anything it reports is attested.
	chainStart := params.Params.RelayerStartBlock
	if err := anchor.verify(steem, chainStart, params.Params.RelayerStartBlockId); err != nil {
		return err
	}

	lib, err := steem.LastIrreversibleBlock()
	if err != nil {
		return err
	}

	// First run: establish the cursor. Precedence: the node's local
	// start-block override, then the chain-wide relayer_start_block param
	// (the shared anchor recorded at launch so every validator scans the
	// same range regardless of when it first starts), then the current LIB —
	// never below the anchor.
	if state.LastScannedBlock == 0 {
		state.LastScannedBlock = anchoredCursor(initialCursor(cfg.StartBlock, chainStart, lib), chainStart)
		logger.Info("steem relayer cursor initialized",
			"cursor", state.LastScannedBlock,
			"source", cursorSource(cfg.StartBlock, chainStart))
		return SaveState(stateDir, *state)
	}
	// A saved cursor from before the anchor (e.g. a state volume kept from a
	// previous chain) jumps up to it: that history predates this chain.
	if c := anchoredCursor(state.LastScannedBlock, chainStart); c != state.LastScannedBlock {
		logger.Info("steem relayer cursor moved up to the chain's steem anchor",
			"from", state.LastScannedBlock, "to", c, "anchor", chainStart)
		state.LastScannedBlock = c
		return SaveState(stateDir, *state)
	}

	from := state.LastScannedBlock + 1
	to := min(lib, state.LastScannedBlock+cfg.MaxBlocksPerPoll)
	if from > to {
		return nil
	}

	blocks, err := steem.FetchBlocks(from, to)
	if err != nil {
		return err
	}

	// Accumulate attestations across blocks, keeping block boundaries so the
	// cursor only advances past fully-included blocks. One tx per cycle.
	var msgs []sdk.Msg
	lastFullBlock := state.LastScannedBlock
	for _, nb := range blocks {
		transfers := ExtractGatewayTransfers(nb.Num, nb.Block, gateway, cfg.SteemSymbol, cfg.SbdSymbol)
		blockMsgs := make([]sdk.Msg, 0, len(transfers))
		for _, transfer := range transfers {
			intent := RouteMemo(transfer.Memo)
			if intent == IntentRegister && !params.Params.NameServiceEnabled {
				continue
			}
			if intent == IntentDeposit && !params.Params.BridgeEnabled {
				continue
			}
			// Only attest transfers whose memo resolves to a supported
			// destination (a steem1.../0x address, optionally svm-deposit /
			// svm-register prefixed) — the exact in-consensus parser. Transfers
			// with an unparseable memo (a human note, a wrong address, etc.) are
			// ignored: we don't broadcast attestations, and no on-chain record
			// is created for transfers the bridge cannot act on.
			if _, _, ok := types.DeriveDestination(transfer.Memo); !ok {
				continue
			}
			attested, err := alreadyAttested(ctx, bridgeQuery, transfer, intent, valoperAddr)
			if err != nil {
				return err
			}
			if attested {
				continue
			}
			blockMsgs = append(blockMsgs, BuildMsg(transfer, intent, signerAddr, gateway))
			intentLabel := "deposit"
			if intent == IntentRegister {
				intentLabel = "name-registration"
			}
			logger.Info("attesting transfer",
				"intent", intentLabel, "txid", transfer.Txid, "op_index", transfer.OpIndex,
				"from", transfer.From, "amount_millisteem", transfer.AmountMillisteem, "memo", transfer.Memo)
		}
		// Withdrawal payouts: gateway→user transfers linked to their withdrawal by
		// a custom_json in the same transaction. Every payout seen is attested once
		// (the cursor scans each block exactly once); the chain benign-no-ops
		// duplicates and finalizes the withdrawal REQUESTED→PROCESSED at 2/3, so no
		// per-validator dedup query is needed here. A payout that doesn't match the
		// withdrawal is logged and skipped: the chain would refuse it anyway.
		// Gated on bridge-out being enabled (the v0.0.3 payout path).
		if params.Params.BridgeOutEnabled {
			for _, payout := range ExtractGatewayPayouts(nb.Num, nb.Block, gateway, cfg.SteemSymbol, cfg.SbdSymbol) {
				matches, why, err := payoutMatchesWithdrawal(ctx, bridgeQuery, payout)
				if err != nil {
					return err // cursor untouched; the same blocks are rescanned next cycle
				}
				if !matches {
					logger.Error("not attesting a payout that doesn't match its withdrawal",
						"withdrawal_id", payout.WithdrawalID, "steem_txid", payout.Txid, "reason", why)
					continue
				}
				blockMsgs = append(blockMsgs, &types.MsgAttestWithdrawalPayout{
					Validator:               signerAddr.String(),
					WithdrawalId:            payout.WithdrawalID,
					SteemTxid:               payout.Txid,
					OpIndex:                 payout.OpIndex,
					SteemBlock:              payout.SteemBlock,
					SteemTimestamp:          payout.SteemTimestamp,
					AmountMillisteem:        payout.AmountMillisteem,
					Asset:                   payout.Asset,
					DestinationSteemAccount: payout.Destination,
					Memo:                    payout.Memo,
				})
				logger.Info("attesting withdrawal payout",
					"withdrawal_id", payout.WithdrawalID, "steem_txid", payout.Txid, "op_index", payout.OpIndex)
			}
		}
		if len(msgs)+len(blockMsgs) > MaxMsgsPerTx {
			break // stop at a block boundary; the rest is picked up next cycle
		}
		msgs = append(msgs, blockMsgs...)
		lastFullBlock = nb.Num
	}

	if len(msgs) > 0 {
		txHash, err := BroadcastAttestations(ctx, clientCtx, cfg.KeyName, msgs)
		if err != nil {
			return err // cursor untouched; the same blocks are rescanned next cycle
		}
		logger.Info("steem relayer attested transfers",
			"count", len(msgs), "blocks", lastFullBlock-state.LastScannedBlock, "tx", txHash)
	}

	if lastFullBlock != state.LastScannedBlock {
		state.LastScannedBlock = lastFullBlock
		return SaveState(stateDir, *state)
	}
	return nil
}

// initialCursor picks the first-run scan cursor (the last "already scanned"
// block, i.e. scanning begins at cursor+1): a local app.toml start-block
// override wins, then the chain's relayer_start_block param, then Steem's
// current last irreversible block.
func initialCursor(localStart, chainStart, lib uint64) uint64 {
	switch {
	case localStart > 0:
		return localStart - 1
	case chainStart > 0:
		return chainStart - 1
	default:
		return lib
	}
}

func cursorSource(localStart, chainStart uint64) string {
	switch {
	case localStart > 0:
		return "app.toml start-block override"
	case chainStart > 0:
		return "on-chain relayer_start_block param"
	default:
		return "current steem last irreversible block"
	}
}

// payoutMatchesWithdrawal compares an observed payout with the withdrawal it
// names, the same comparison the chain makes. A withdrawal this chain has never
// heard of doesn't match; only a failed query is an error.
func payoutMatchesWithdrawal(ctx context.Context, q types.QueryClient, p Payout) (bool, string, error) {
	res, err := q.GetWithdrawal(ctx, &types.QueryGetWithdrawalRequest{Id: p.WithdrawalID})
	if err != nil {
		// The bridge queries' sdkerrors.ErrKeyNotFound, as it arrives over ABCI
		// query, and nothing broader: a transport error must stay an error.
		if strings.Contains(err.Error(), "key not found") {
			return false, "no such withdrawal", nil
		}
		return false, "", err
	}
	matches, why := comparePayout(p, res.Withdrawal)
	return matches, why, nil
}

func comparePayout(p Payout, w types.Withdrawal) (bool, string) {
	switch {
	case p.Destination != w.DestinationSteemAccount:
		return false, "recipient differs"
	case p.Memo != w.Memo:
		return false, "memo differs"
	case p.AmountMillisteem != w.AmountMillisteem:
		return false, "amount differs"
	case p.Asset != w.Asset:
		return false, "asset differs"
	}
	return true, ""
}

// alreadyAttested reports whether this validator has already confirmed the
// transfer's (txid, opIndex) key, or the record no longer needs its
// attestation. Keeps rescans (lost state file, retried cycles) idempotent.
func alreadyAttested(ctx context.Context, q types.QueryClient, t Transfer, intent Intent, valoperAddr string) (bool, error) {
	switch intent {
	case IntentRegister:
		resp, err := q.NameRegistrationByTxid(ctx, &types.QueryNameRegistrationByTxidRequest{Txid: t.Txid, OpIndex: t.OpIndex})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		if resp.Registration.Status != types.NameRegistrationStatus_NAME_REGISTRATION_STATUS_PENDING {
			return true, nil
		}
		return hasConfirmation(resp.Registration.ValidatorConfirmations, valoperAddr), nil
	default:
		resp, err := q.DepositByTxid(ctx, &types.QueryDepositByTxidRequest{Txid: t.Txid, OpIndex: t.OpIndex})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return !depositWantsAttestation(resp.Deposit, t.SteemTimestamp, valoperAddr, time.Now()), nil
	}
}

// lateAttestMaxAge bounds how old a transfer may be for its already-resolved
// deposit to still be attested. It is far longer than the chain's grace period
// and only keeps a client that starts from an old cursor from attesting the
// bridge's whole history.
const lateAttestMaxAge = 24 * time.Hour

// depositWantsAttestation reports whether this validator should attest a deposit
// the chain already has a record of. One that other validators already confirmed
// still counts toward this validator's bridge duty for the chain's grace period,
// so it is attested too, unless the transfer is old.
func depositWantsAttestation(d types.Deposit, steemTimestamp, valoperAddr string, now time.Time) bool {
	if hasConfirmation(d.ValidatorConfirmations, valoperAddr) {
		return false
	}
	switch d.Status {
	case types.DepositStatus_DEPOSIT_STATUS_PENDING:
		return true
	case types.DepositStatus_DEPOSIT_STATUS_MINTED, types.DepositStatus_DEPOSIT_STATUS_UNCLAIMABLE:
		at, err := time.Parse("2006-01-02T15:04:05", steemTimestamp) // Steem block time, UTC
		return err == nil && now.Sub(at) <= lateAttestMaxAge
	default:
		return false
	}
}

func hasConfirmation(confirmations []*types.Confirmation, valoperAddr string) bool {
	for _, c := range confirmations {
		if c.ValidatorAddress == valoperAddr {
			return true
		}
	}
	return false
}

// ignoreNotFound maps "key not found" query errors to nil (meaning: not yet
// attested); anything else is a real error that aborts the cycle. ABCI query
// errors arrive as flattened strings, so this matches on the message.
func ignoreNotFound(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "NotFound") {
		return nil
	}
	return err
}

// waitForLocalNode blocks until the local node RPC responds and is done
// catching up, returning the chain-id (empty when ctx is canceled).
func waitForLocalNode(ctx context.Context, logger cycleLogger, rpcClient *rpchttp.HTTP) string {
	for {
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(2 * time.Second):
		}
		status, err := rpcClient.Status(ctx)
		if err != nil {
			continue // node still booting
		}
		if status.SyncInfo.CatchingUp {
			logger.Debug("steem relayer waiting: node is catching up")
			continue
		}
		return status.NodeInfo.Network
	}
}

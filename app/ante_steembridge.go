package app

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
	stdante "github.com/cosmos/cosmos-sdk/x/auth/ante"
	sdkvesting "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	evmante "github.com/cosmos/evm/ante"
	cosmosante "github.com/cosmos/evm/ante/cosmos"
	vmante "github.com/cosmos/evm/ante/evm"
	evmtypes "github.com/cosmos/evm/x/vm/types"
	ibcante "github.com/cosmos/ibc-go/v11/modules/core/ante"

	"github.com/cosmos/gogoproto/proto"

	steembridgekeeper "steemvm/x/oracle/bridge/keeper"
	steembridgetypes "steemvm/x/oracle/bridge/types"
)

// newSteembridgeAnteHandler builds the app's top-level ante dispatcher.
//
// cosmos/evm@v0.7.0's ante.HandlerOptions/NewAnteHandler still exposes no
// extension point for adding a custom decorator to its Cosmos-tx decorator
// chain (the chain is hardcoded inside the unexported newCosmosAnteHandler
// in cosmos/evm's ante/cosmos.go). This function reproduces that same
// dispatch (route by extension option) and that same Cosmos-tx chain, both
// built entirely from cosmos/evm's and the stock SDK's own exported decorator
// constructors, with one change: MinGasPriceDecorator and DeductFeeDecorator
// (the chain's only two fee-charging decorators) are wrapped by a single
// exemption decorator that waives BOTH for the steembridge module's
// fee-exempt messages (validator attestations and name confirmations — see
// steembridgeFeeExemptionDecorator) — waiving only DeductFeeDecorator
// isn't enough, since MinGasPriceDecorator runs first and independently
// rejects zero-fee txs whenever the feemarket's min_gas_price is non-zero.
// Only Ethereum txs delegate to cosmos/evm's own handler. A Cosmos tx carrying
// the dynamic-fee extension runs this same chain, not upstream's copy: it can
// hold any Cosmos message, and this chain's authz limiter must apply to it too.
//
// Re-diffed against cosmos/evm v0.7.0's ante/cosmos.go: the chain is
// otherwise decorator-for-decorator identical to the v0.6.0 fork this was
// built from, with one upstream removal — the trailing
// vmante.NewGasWantedDecorator(...) is gone (cosmos/evm v0.7.0 dropped the
// feemarket transient store it accumulated gas-wanted into; see
// x/feemarket's TransientKey removal). That decorator carried no
// steembridge-specific logic, so its removal doesn't touch the
// fee-exemption or identity-gate behavior below.
//
// Re-diffed against cosmos/evm v0.7.2's ante/cosmos.go (the v0.7.1->v0.7.2
// security bump, github.com/cosmos/evm/compare/v0.7.1...v0.7.2): no change —
// that release's diff (11 files: x/vm/statedb, x/feemarket/keeper/abci,
// precompiles/common/utils, evmd/mempool, plus tests) doesn't touch
// ante/cosmos.go at all. This fork needs no update for that bump.
//
// Re-diffed against cosmos/evm v0.7.4 and v0.7.5: ante/cosmos.go is unchanged.
// v0.7.4's tip-cap clamp lives in vmante.NewDynamicFeeChecker. This fork
// builds it only when options.DynamicFeeChecker is true, and app/ante.go
// leaves that false (unlike upstream evmd), so Cosmos txs use the SDK default
// fee checker and the feemarket min_gas_price floor is enforced by
// MinGasPriceDecorator; the clamp's code path is never reached. Turning the
// dynamic checker on changes fee checks and priority, so it would need a
// coordinated upgrade. v0.7.5's ante-verified-sender rule is satisfied by delegating
// Ethereum txs to evmante.NewAnteHandler (its MonoDecorator calls
// SetAnteVerifiedSender). No msg type needs v0.7.5's DenyListMsgRouter: the
// steembridge checks below never reject a tx, they only decide whether its
// fees are waived, so a msg dispatched by authz or gov bypasses nothing (the
// outer tx simply pays fees).
func newSteembridgeAnteHandler(
	options evmante.HandlerOptions,
	bridgeKeeper steembridgekeeper.Keeper,
	stakingKeeper *stakingkeeper.Keeper,
) sdk.AnteHandler {
	defaultHandler := evmante.NewAnteHandler(options)

	return func(ctx sdk.Context, tx sdk.Tx, sim bool) (sdk.Context, error) {
		if isEthereumTx(tx) {
			return defaultHandler(ctx, tx, sim)
		}

		handler := newSteembridgeCosmosAnteHandler(ctx, options, bridgeKeeper, stakingKeeper)
		return handler(ctx, tx, sim)
	}
}

// isEthereumTx reports whether a tx belongs to cosmos/evm's Ethereum handler,
// which dispatches on the first extension option the same way.
func isEthereumTx(tx sdk.Tx) bool {
	withExtensions, ok := tx.(stdante.HasExtensionOptionsTx)
	if !ok {
		return false
	}
	opts := withExtensions.GetExtensionOptions()
	return len(opts) > 0 && opts[0].GetTypeUrl() == "/"+proto.MessageName(&evmtypes.ExtensionOptionsEthereumTx{})
}

// newSteembridgeCosmosAnteHandler is a fork of cosmos/evm's unexported
// newCosmosAnteHandler (ante/cosmos.go), built from the same exported
// decorator constructors in the same order, with the two fee-charging
// decorators wrapped by a single exemption decorator. Re-diff this against
// cosmos/evm's ante/cosmos.go on every cosmos/evm version bump.
func newSteembridgeCosmosAnteHandler(
	ctx sdk.Context,
	options evmante.HandlerOptions,
	bridgeKeeper steembridgekeeper.Keeper,
	stakingKeeper *stakingkeeper.Keeper,
) sdk.AnteHandler {
	feemarketParams := options.FeeMarketKeeper.GetParams(ctx)
	var txFeeChecker stdante.TxFeeChecker
	if options.DynamicFeeChecker {
		txFeeChecker = vmante.NewDynamicFeeChecker(&feemarketParams)
	}

	minGasPriceDecorator := cosmosante.NewMinGasPriceDecorator(&feemarketParams)
	consumeGasForTxSizeDecorator := stdante.NewConsumeGasForTxSizeDecorator(options.AccountKeeper)
	deductFeeDecorator := stdante.NewDeductFeeDecorator(options.AccountKeeper, options.BankKeeper, options.FeegrantKeeper, txFeeChecker)

	return sdk.ChainAnteDecorators(
		cosmosante.NewRejectMessagesDecorator(), // reject MsgEthereumTxs
		cosmosante.NewAuthzLimiterDecorator(authzDisabledMsgTypes()...),
		stdante.NewSetUpContextDecorator(),
		stdante.NewExtensionOptionsDecorator(options.ExtensionOptionChecker),
		stdante.NewValidateBasicDecorator(),
		stdante.NewTxTimeoutHeightDecorator(),
		stdante.NewValidateMemoDecorator(options.AccountKeeper),
		newSteembridgeFeeExemptionDecorator(minGasPriceDecorator, consumeGasForTxSizeDecorator, deductFeeDecorator, bridgeKeeper, stakingKeeper),
		// SetPubKeyDecorator must be called before all signature verification decorators
		stdante.NewSetPubKeyDecorator(options.AccountKeeper),
		stdante.NewValidateSigCountDecorator(options.AccountKeeper),
		stdante.NewSigGasConsumeDecorator(options.AccountKeeper, options.SigGasConsumer),
		stdante.NewSigVerificationDecorator(options.AccountKeeper, options.SignModeHandler),
		stdante.NewIncrementSequenceDecorator(options.AccountKeeper),
		ibcante.NewRedundantRelayDecorator(options.IBCKeeper),
	)
}

// authzDisabledMsgTypes are the Msg types that may never be granted via
// authz.MsgGrant or executed inside authz.MsgExec (the limiter recurses into
// nested MsgExec too).
//
// MsgCreateValidator/MsgEditValidator are on the list because the validator
// identity gate (steembridgeValidatorGateDecorator) only sees a tx's top-level
// messages: wrapped in MsgExec they would otherwise reach x/staking unchecked,
// letting anyone register an anonymous validator or strip an identity.
func authzDisabledMsgTypes() []string {
	return []string{
		sdk.MsgTypeURL(&evmtypes.MsgEthereumTx{}),
		sdk.MsgTypeURL(&sdkvesting.MsgCreateVestingAccount{}),
		sdk.MsgTypeURL(&stakingtypes.MsgCreateValidator{}),
		sdk.MsgTypeURL(&stakingtypes.MsgEditValidator{}),
	}
}

// steembridgeFeeExemptionDecorator waives BOTH of the chain's fee-charging
// decorators (MinGasPriceDecorator and DeductFeeDecorator) for a tx whose
// every message is one of the module's three fee-exempt kinds, each
// individually qualifying:
//
//   - MsgAttestDeposit: signed by a currently bonded validator, would be
//     accepted by the keeper (Keeper.ValidateDepositAcceptance), and within
//     the shared per-validator per-block attestation cap.
//   - MsgSubmitNameRegistration: same rules, sharing the same attestation cap
//     (Keeper.ValidateNameRegistrationAcceptance).
//   - MsgConfirmName: the signer is the derived destination of an actual
//     AWAITING registration (Keeper.ValidateNameConfirmationAcceptance),
//     within the per-confirmer per-block cap, and not a duplicate
//     registration_id within this same tx (two confirms of the same id both
//     pass the read-only check, but the second fails at delivery — it must
//     not ride free).
//
// Mixed txs qualify as long as every message individually qualifies. Any
// failing condition runs both fee decorators normally (in their original
// relative order, with ConsumeTxSizeGasDecorator still running between them
// exactly as upstream), so honest confirmations are free and garbage costs
// gas like anything else.
type steembridgeFeeExemptionDecorator struct {
	minGasPrice         cosmosante.MinGasPriceDecorator
	consumeGasForTxSize stdante.ConsumeTxSizeGasDecorator
	deductFee           stdante.DeductFeeDecorator
	bridgeKeeper        steembridgekeeper.Keeper
	stakingKeeper       *stakingkeeper.Keeper
}

func newSteembridgeFeeExemptionDecorator(
	minGasPrice cosmosante.MinGasPriceDecorator,
	consumeGasForTxSize stdante.ConsumeTxSizeGasDecorator,
	deductFee stdante.DeductFeeDecorator,
	bridgeKeeper steembridgekeeper.Keeper,
	stakingKeeper *stakingkeeper.Keeper,
) steembridgeFeeExemptionDecorator {
	return steembridgeFeeExemptionDecorator{
		minGasPrice:         minGasPrice,
		consumeGasForTxSize: consumeGasForTxSize,
		deductFee:           deductFee,
		bridgeKeeper:        bridgeKeeper,
		stakingKeeper:       stakingKeeper,
	}
}

func (d steembridgeFeeExemptionDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if d.qualifiesForFeeExemption(ctx, tx) {
		return next(ctx, tx, simulate)
	}
	return d.minGasPrice.AnteHandle(ctx, tx, simulate, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		return d.consumeGasForTxSize.AnteHandle(ctx, tx, simulate, func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			return d.deductFee.AnteHandle(ctx, tx, simulate, next)
		})
	})
}

func (d steembridgeFeeExemptionDecorator) qualifiesForFeeExemption(ctx sdk.Context, tx sdk.Tx) bool {
	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		return false
	}

	seenConfirmIDs := make(map[uint64]bool)
	for _, msg := range msgs {
		switch m := msg.(type) {
		case *steembridgetypes.MsgAttestDeposit:
			if !d.qualifiesAsValidatorAttestation(ctx, m.Validator, func() error {
				return d.bridgeKeeper.ValidateDepositAcceptance(ctx, m)
			}) {
				return false
			}

		case *steembridgetypes.MsgAttestWithdrawalPayout:
			if !d.qualifiesAsValidatorAttestation(ctx, m.Validator, func() error {
				return d.bridgeKeeper.ValidateWithdrawalProcessedAcceptance(ctx, m)
			}) {
				return false
			}

		case *steembridgetypes.MsgSubmitNameRegistration:
			if !d.qualifiesAsValidatorAttestation(ctx, m.Validator, func() error {
				return d.bridgeKeeper.ValidateNameRegistrationAcceptance(ctx, m)
			}) {
				return false
			}

		case *steembridgetypes.MsgConfirmName:
			if seenConfirmIDs[m.RegistrationId] {
				return false
			}
			seenConfirmIDs[m.RegistrationId] = true

			confirmerAddr, err := sdk.AccAddressFromBech32(m.Confirmer)
			if err != nil {
				return false
			}
			if err := d.bridgeKeeper.ValidateNameConfirmationAcceptance(ctx, m); err != nil {
				return false
			}
			underCap, err := d.bridgeKeeper.ConsumeFreeNameConfirmQuota(ctx, confirmerAddr)
			if err != nil || !underCap {
				return false
			}

		default:
			return false
		}
	}

	return true
}

// qualifiesAsValidatorAttestation applies the shared attestation rules for
// MsgAttestDeposit and MsgSubmitNameRegistration: signer parses, is a
// currently bonded validator, the message would be accepted by the keeper,
// and the validator's shared per-block free-attestation budget is not
// exhausted.
func (d steembridgeFeeExemptionDecorator) qualifiesAsValidatorAttestation(ctx sdk.Context, validator string, validateAcceptance func() error) bool {
	validatorAddr, err := sdk.AccAddressFromBech32(validator)
	if err != nil {
		return false
	}

	val, err := d.stakingKeeper.GetValidator(ctx, sdk.ValAddress(validatorAddr))
	if err != nil || !val.IsBonded() {
		return false
	}

	// A benign-redundant outcome (the deposit/registration was already
	// resolved, or this validator already confirmed it — see
	// steembridgetypes.IsBenignAttestationError) still qualifies for the fee
	// exemption: the message will be a harmless no-op success at delivery, so
	// the zero-fee attestation tx must not be rejected here for lack of a fee.
	// Real rejections (bridge disabled, wrong gateway, fact mismatch) are not
	// benign and fall through to the normal fee path.
	if err := validateAcceptance(); err != nil && !steembridgetypes.IsBenignAttestationError(err) {
		return false
	}

	underCap, err := d.bridgeKeeper.ConsumeFreeDepositQuota(ctx, validatorAddr)
	if err != nil || !underCap {
		return false
	}
	return true
}

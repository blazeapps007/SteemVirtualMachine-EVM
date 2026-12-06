package app

import (
	"context"
	"slices"

	"cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"

	oracledataprecompile "steemvm/precompiles/oracledata"
	oracledatatypes "steemvm/x/oracle/data/types"
	oracletypes "steemvm/x/oracle/types"
)

// UpgradeName is the on-chain name of this software upgrade. It MUST match the
// plan name used in a future governance software-upgrade proposal, and is the
// key x/upgrade uses to look up the handler at the upgrade height. On a chain
// launched fresh at this version the handler never fires (InitChainer + genesis
// do the setup); it is retained so the same migration is available if an older
// chain ever upgrades in-place.
const UpgradeName = "v0.0.3"

// UpgradeNameV004 is the coordinated security-patch upgrade: bumps
// cosmos/evm to v0.7.2 (SubBalance underflow fix — see
// precompiles/steembridge/steembridge.go's doc comment) and cosmos-sdk to
// v0.54.4, plus on-chain enforcement that MsgAttestWithdrawalPayout's
// observed amount/asset actually match the withdrawal record (see
// AttestWithdrawalPayout in x/oracle/bridge/keeper). MUST exactly match both
// the Makefile's VERSION (cosmovisor stages the built binary under
// cosmovisor/upgrades/v$(steemvmd version)/bin/) and the Plan.Name used in
// the governance MsgSoftwareUpgrade proposal that schedules it.
const UpgradeNameV004 = "v0.0.4"

// UpgradeNameV005 closes the remaining routes around the validator identity
// gate and makes the EVM gas floor part of the chain:
//   - authz: MsgCreateValidator/MsgEditValidator can no longer be wrapped in
//     MsgExec or authorized via MsgGrant (ante_steembridge.go's limiter);
//   - ICA host: interchain-account validator create/edit now runs the same
//     identity check (ica_identity_router.go);
//   - EVM: the staking precompile is registered wrapped in the same identity
//     check (staking_identity_precompile.go), so it can be active again;
//   - state: the handler enforces the 1 gwei EVM gas floor and switches the
//     (now gated) staking precompile back on (enforceEVMPolicy). Governance
//     proposal 3 had switched it off on the live chain until this binary.
//
// Same naming contract as UpgradeNameV004: MUST match the Makefile's VERSION
// and the Plan.Name of the governance MsgSoftwareUpgrade.
const UpgradeNameV005 = "v0.0.5"

// UpgradeNameV006 moves the chain to the latest stable releases compatible
// with cosmos/evm (which pins the SDK line; SDK v0.55 needs a cosmos/evm
// release that does not exist yet):
//   - cosmos/evm v0.7.3: state-breaking security release — the EVM StateDB
//     commit is now atomic when precompiles ran, and AddBalance rejects
//     uint256 overflow instead of wrapping;
//   - ibc-go v11.2.0: extra ICS-20 v2 / GMP validation (the new optional
//     packet-forward and rate-limit middlewares are not wired);
//   - cosmos/go-ethereum v1.17.2-cosmos-1: EIP-712 encodeType fix for empty
//     struct types.
//
// Same naming contract as UpgradeNameV004: MUST match the Makefile's VERSION
// and the Plan.Name of the governance MsgSoftwareUpgrade.
const UpgradeNameV006 = "v0.0.6"

// UpgradeNameV007 blocks every module account in x/bank (the SDK default; an
// app-config override had left steemblackhole, bridge_reward, gov and others
// unblocked). cosmos/evm mirrors a precompile's bank transfers into the EVM
// state except for blocked addresses and refuses to write a module account's
// balance, so bridgeOut through the 0x…0900 precompile failed with "is not
// allowed to receive funds". Logic-only: no store or parameter changes.
//
// Same naming contract as UpgradeNameV004: MUST match the Makefile's VERSION
// and the Plan.Name of the governance MsgSoftwareUpgrade.
const UpgradeNameV007 = "v0.0.7"

// UpgradeNameV008 closes the last route around the validator identity rule and
// changes how withdrawal payouts are paid and verified:
//   - identity: the rule now lives in x/staking's MsgServer, and the ante handler
//     no longer sends dynamic-fee Cosmos txs to upstream's unguarded chain;
//   - payouts: MsgAttestWithdrawalPayout carries the observed recipient and
//     memo, both checked against the withdrawal, and a bridge-out to the gateway
//     or with a memo over 256 bytes is refused.
//
// Oracle clients must move with the chain: the Steem payout format changes too
// (oracle/PROTOCOL.md §11.4), and the attestation has new fields.
//
// Same naming contract as UpgradeNameV004: MUST match the Makefile's VERSION
// and the Plan.Name of the governance MsgSoftwareUpgrade.
const UpgradeNameV008 = "v0.0.8"

// UpgradeNameV009 makes bridge_grace_blocks effective: a bridge event is scored
// against the validators that owe it once its grace period has ended, so an
// attestation made shortly after the 2/3 threshold counts as a hit. Late payout
// attestations are recorded for the same reason. The handler also ends the
// temporary slashing relief of governance proposal 1 (oracle RestoreSlashing), and
// reverses the controlled-test EVM transfers of STEEM and SHERPA (reverseTestTransfers).
// No new store keys: the new collections live in the existing bridge store.
//
// The binary also moves from cosmos/evm v0.7.3 to v0.7.5, two state-breaking
// security releases (v0.7.4: 6 advisories, v0.7.5: 25). What changes here:
//   - a MsgEthereumTx executes only if the EVM ante handler verified it for
//     the same sender in the same tx, so authz MsgExec, gov proposals or ICA
//     can no longer run one unchecked. Ethereum txs already go to upstream's
//     handler (newSteembridgeAnteHandler), whose MonoDecorator records the
//     verified sender, so app code needs no change;
//   - PrepareProposal re-runs the full ante chain on every tx (app/evm.go,
//     app/tx_verifier.go removed): an expired tx can no longer be proposed and
//     stall finalization;
//   - the Osaka hardfork is active from this height (DefaultChainConfig sets
//     OsakaTime 0): per-tx gas cap 2^24 (EIP-7825), CLZ, MODEXP bounds and
//     repricing, P256VERIFY at 0x100 as go-ethereum's precompile (the old
//     cosmos/evm p256 precompile is gone; 0x100 stays in
//     active_static_precompiles and needs no migration). Block max_gas stays
//     -1: a finite limit would let the EIP-1559 base fee rise above the oracles'
//     1 gwei price (see EVMGasFloor);
//   - mempool, ante, precompile, EIP-712, StateDB and JSON-RPC hardening (see
//     SECURITY.md); custom JS tracers are off unless
//     json-rpc.enable-custom-js-tracers is set.
//
// No store or params migration: everything above takes effect with the binary.
//
// Same naming contract as UpgradeNameV004: MUST match the Makefile's VERSION
// and the Plan.Name of the governance MsgSoftwareUpgrade.
const UpgradeNameV009 = "v0.0.9"

// RegisterUpgradeHandlers wires the v0.0.3 upgrade handler and store loader. On
// the IN-PLACE upgrade path this: runs module migrations, registers the native
// SBD coin (bank metadata + ERC20 precompile, via the same registerSBD helper the
// genesis/InitChainer path uses), sets distribution community_tax to 0 (the
// 50/25/25 fee split is handled by the steembridge fee-split BeginBlocker), and
// adds the new x/oracle/data module store. On the fresh-genesis path the handler
// is never invoked — InitChainer does the SBD registration and genesis carries
// community_tax=0. Called from New() before app.Load.
func (app *App) RegisterUpgradeHandlers() {
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeName,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			vm, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
			if err != nil {
				return vm, err
			}

			sdkCtx := sdk.UnwrapSDKContext(ctx)
			if err := app.registerSBD(sdkCtx); err != nil {
				return vm, err
			}

			distrParams, err := app.DistrKeeper.Params.Get(ctx)
			if err != nil {
				return vm, err
			}
			distrParams.CommunityTax = math.LegacyZeroDec()
			if err := app.DistrKeeper.Params.Set(ctx, distrParams); err != nil {
				return vm, err
			}

			// Activate the oracle price-feed precompile (0x...0902) so EVM callers
			// can reach it. SetParams re-sorts the list, so order/idempotency are
			// handled; guard the append so a re-run doesn't duplicate the entry.
			evmParams := app.EVMKeeper.GetParams(sdkCtx)
			if !slices.Contains(evmParams.ActiveStaticPrecompiles, oracledataprecompile.PrecompileAddress) {
				evmParams.ActiveStaticPrecompiles = append(evmParams.ActiveStaticPrecompiles, oracledataprecompile.PrecompileAddress)
				if err := app.EVMKeeper.SetParams(sdkCtx, evmParams); err != nil {
					return vm, err
				}
			}

			return vm, nil
		},
	)

	// v0.0.4: cosmos/evm v0.7.2 + cosmos-sdk v0.54.4 security patches, plus
	// withdrawal-payout asset/amount enforcement. Logic-only — neither diff
	// adds a new store key, so no StoreUpgrades/SetStoreLoader block is
	// needed for this name (unlike v0.0.3 above).
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV004,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			return app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		},
	)

	// v0.0.5: validator-identity hardening + EVM gas floor. No new store keys.
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV005,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			vm, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
			if err != nil {
				return vm, err
			}
			return vm, app.enforceEVMPolicy(sdk.UnwrapSDKContext(ctx))
		},
	)

	// v0.0.6: dependency security upgrade (see UpgradeNameV006). No new store
	// keys and no parameter changes.
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV006,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			return app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		},
	)

	// v0.0.7: every module account blocked in x/bank (see UpgradeNameV007).
	// No new store keys and no parameter changes.
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV007,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			return app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		},
	)

	// v0.0.8: identity gate and payout checks (see UpgradeNameV008). No new store
	// keys and no parameter changes.
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV008,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			return app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
		},
	)

	// v0.0.9: bridge-duty grace period and the controlled-test EVM transaction
	// reversal (see UpgradeNameV009). No new store keys.
	app.UpgradeKeeper.SetUpgradeHandler(
		UpgradeNameV009,
		func(ctx context.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
			vm, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), fromVM)
			if err != nil {
				return vm, err
			}
			if err := app.OracleKeeper.RestoreSlashing(ctx); err != nil {
				return vm, err
			}
			app.reverseTestTransfers(sdk.UnwrapSDKContext(ctx))
			return vm, nil
		},
	)

	// Add the new x/oracle/data store key at the upgrade height (in-place path).
	upgradeInfo, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		panic(err)
	}
	if upgradeInfo.Name == UpgradeName && !app.UpgradeKeeper.IsSkipHeight(upgradeInfo.Height) {
		storeUpgrades := storetypes.StoreUpgrades{
			Added: []string{oracledatatypes.StoreKey, oracletypes.StoreKey},
		}
		app.SetStoreLoader(upgradetypes.UpgradeStoreLoader(upgradeInfo.Height, &storeUpgrades))
	}
}

package types

import "cosmossdk.io/collections"

const (
	// ModuleName defines the module name
	ModuleName = "steembridge"

	// StoreKey defines the primary module store key
	StoreKey = ModuleName

	// GovModuleName duplicates the gov module's name to avoid a dependency with x/gov.
	// It should be synced with the gov module's name if it is ever changed.
	// See: https://github.com/cosmos/cosmos-sdk/blob/v0.52.0-beta.2/x/gov/types/keys.go#L9
	GovModuleName = "gov"

	// BlackHoleModuleName is the STEEMBLACKHOLE module account: the bridge mints
	// deposits out of it and its whole balance is burned every EndBlock (the app's
	// sole burn point). It must be registered in app maccPerms with Minter+Burner.
	BlackHoleModuleName = "steemblackhole"

	// BridgeRewardModuleName holds the 0.25% bridge fee until a BeginBlocker moves
	// it into fee_collector for 100% distribution to stakers (kept out of the
	// tx-fee 50/25/25 split). Registered in app maccPerms with no special perms.
	BridgeRewardModuleName = "bridge_reward"

	// GatewayAccount is the Steem account users send bridge deposits and name
	// registrations to. Hardcoded (NOT governance-settable): every deposit,
	// name-registration, and bridge-out payout check against this exact
	// constant, never against Params.GatewayAccount (which still exists on
	// the wire for backward-compat display but is no longer read by
	// consensus logic — see Params.Validate). Hardcoding this closes off an
	// entire class of mistake: a wrong or stale value silently baked into
	// genesis/governance state that consensus logic would otherwise trust.
	GatewayAccount = "svm.bank"
)

// ParamsKey is the prefix to retrieve all Params
var ParamsKey = collections.NewPrefix("p_steembridge")

var (
	DepositKey      = collections.NewPrefix("deposit/value/")
	DepositCountKey = collections.NewPrefix("deposit/count/")
)

var (
	WithdrawalKey      = collections.NewPrefix("withdrawal/value/")
	WithdrawalCountKey = collections.NewPrefix("withdrawal/count/")
)

var (
	// DepositByTxidKey indexes deposit IDs by (txid, opIndex), the dedup key.
	DepositByTxidKey = collections.NewPrefix("deposit/by_txid/")
	// DepositConfirmedByKey indexes (txid, opIndex, validator) confirmations already recorded.
	DepositConfirmedByKey = collections.NewPrefix("deposit/confirmed_by/")
	// DepositFactsVoteKey records (dedupKey, factsHash, validator) — which
	// validators attested each distinct observed fact-set for a deposit
	// (dedupKey encodes txid + op-index). Deposit attestations are tallied PER
	// fact-set: the deposit resolves to whichever fact-set's live bonded power
	// reaches the threshold, so a minority reporting wrong facts cannot block
	// or redirect the honest majority's deposit. One vote per validator per
	// (txid, op-index) — enforced by DepositConfirmedBy — so two fact-sets can
	// never both reach the threshold.
	DepositFactsVoteKey = collections.NewPrefix("deposit/facts_vote/")
	// DepositByStatusKey indexes (status, depositID) for efficient status-filtered queries.
	DepositByStatusKey = collections.NewPrefix("deposit/by_status/")
	// WithdrawalByStatusKey indexes (status, withdrawalID) for efficient status-filtered queries.
	WithdrawalByStatusKey = collections.NewPrefix("withdrawal/by_status/")
	// WithdrawalConfirmedByKey records (withdrawalID, validator) payout attestations
	// already recorded, so a duplicate-confirmation check is O(1). A validator
	// may record at most one payout attestation per withdrawal (enforced here),
	// so it can vote for at most one payout candidate — which is what keeps two
	// different payout candidates from ever both reaching the 2/3 threshold.
	WithdrawalConfirmedByKey = collections.NewPrefix("withdrawal/confirmed_by/")
	// WithdrawalPayoutVoteKey records (withdrawalID, payoutKey, validator) — the
	// validators that attested each distinct observed payout (payoutKey encodes
	// the Steem txid + op-index). Payout attestations are tallied PER candidate:
	// the withdrawal flips to PROCESSED when one candidate's live bonded power
	// reaches the threshold, so a minority validator reporting a bogus payout
	// txid cannot keep the honest majority's real payout from being recognized.
	WithdrawalPayoutVoteKey = collections.NewPrefix("withdrawal/payout_vote/")
	// TotalsKey holds the cumulative bridge mint/burn statistics.
	TotalsKey = collections.NewPrefix("stats/totals")
	// FreeDepositCounterKey holds the per-validator, per-block free-tx counter
	// used by the ante fee-exemption decorator's DoS cap.
	FreeDepositCounterKey = collections.NewPrefix("ante/free_deposit_counter/")
	// BridgeDutyQueueKey holds (kind, id) entries for bridge events that
	// finalized during the current block. The module EndBlocker drains it into
	// BridgeDutyPendingKey every block. kind: 0 = deposit, 1 = withdrawal.
	BridgeDutyQueueKey = collections.NewPrefix("duty/queue/")
	// BridgeDutyPendingKey holds (dueHeight, kind, id) for finalized events whose
	// grace period is still open. At dueHeight the EndBlocker reports every
	// attester recorded by then to the unified slashing engine, once. Not part of
	// genesis: an export drops the open events, which charges nobody.
	BridgeDutyPendingKey = collections.NewPrefix("duty/pending/")
	// BridgeDutyEligibleKey holds (kind, id, validator) — the validators bonded
	// when the event finalized, i.e. those that owe it. Removed with the report.
	BridgeDutyEligibleKey = collections.NewPrefix("duty/eligible/")
)

var (
	NameRegistrationKey      = collections.NewPrefix("name/registration/value/")
	NameRegistrationCountKey = collections.NewPrefix("name/registration/count/")
	// NameRegistrationByTxidKey indexes registration IDs by (txid, opIndex) —
	// a dedup namespace deliberately separate from the deposit one: the same
	// Steem op may legitimately be attested as both a deposit and a name
	// registration.
	NameRegistrationByTxidKey = collections.NewPrefix("name/registration/by_txid/")
	// NameRegistrationConfirmedByKey indexes (txid, opIndex, validator) attestations already recorded.
	NameRegistrationConfirmedByKey = collections.NewPrefix("name/registration/confirmed_by/")
	// NameRegistrationFactsVoteKey records (dedupKey, factsHash, validator) for
	// the per-fact-set name-registration tally, exactly as DepositFactsVoteKey
	// does for deposits.
	NameRegistrationFactsVoteKey = collections.NewPrefix("name/registration/facts_vote/")
	// NameRegistrationByStatusKey indexes (status, registrationID) for status-filtered queries and expiry.
	NameRegistrationByStatusKey = collections.NewPrefix("name/registration/by_status/")
	// NameRegistrationByAccountKey indexes (steemAccount, registrationID) — a
	// permanent history index over every registration ever created for a name.
	NameRegistrationByAccountKey = collections.NewPrefix("name/registration/by_account/")
	// NameRegistrationAwaitingByDestKey indexes (destination addr bytes, registrationID)
	// for registrations currently awaiting that destination's confirmation.
	NameRegistrationAwaitingByDestKey = collections.NewPrefix("name/registration/awaiting_by_dest/")
	// ActiveNameKey maps steemAccount -> NameRecord, the live name links.
	ActiveNameKey = collections.NewPrefix("name/active/by_name/")
	// ActiveNameByAddressKey indexes (addr bytes, steemAccount) for reverse lookups.
	ActiveNameByAddressKey = collections.NewPrefix("name/active/by_address/")
	// FreeNameConfirmCounterKey holds the per-confirmer, per-block free-tx
	// counter for fee-exempt MsgConfirmName transactions.
	FreeNameConfirmCounterKey = collections.NewPrefix("ante/free_confirm_counter/")
)

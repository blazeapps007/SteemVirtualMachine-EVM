package types

// Event types emitted by the parent x/oracle module.
const (
	EventTypeParametersUpdated = "parameters_updated"
	// EventTypeOracleSlash is emitted once per validator slashed at a window boundary.
	EventTypeOracleSlash = "oracle_slash"
	// EventTypeSlashingRestore is emitted once by the v0.0.9 upgrade
	// (Keeper.RestoreSlashing), whether it restored the defaults or left
	// governance's later values alone.
	EventTypeSlashingRestore = "oracle_slashing_restore"
)

// Event attribute keys emitted by the parent x/oracle module.
const (
	AttributeKeyValidator = "validator"
	AttributeKeyReason    = "reason"
	AttributeKeyScore     = "score"

	AttributeKeyRestored              = "restored"
	AttributeKeySlashWindow           = "slash_window"
	AttributeKeySlashFraction         = "slash_fraction"
	AttributeKeyPreviousSlashWindow   = "previous_slash_window"
	AttributeKeyPreviousSlashFraction = "previous_slash_fraction"
	AttributeKeyTalliesCleared        = "tallies_cleared"
)

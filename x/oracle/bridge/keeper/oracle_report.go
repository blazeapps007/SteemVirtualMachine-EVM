package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"steemvm/x/oracle/bridge/types"
)

// Bridge-duty queue kinds (the int32 element of the duty keys).
const (
	bridgeDutyKindDeposit    int32 = 0
	bridgeDutyKindWithdrawal int32 = 1
)

// enqueueBridgeDuty marks a just-finalized bridge event for the module
// EndBlocker, which opens its grace period. Enqueuing the same (kind, id) twice
// in a block is harmless: the queue is a set.
func (k Keeper) enqueueBridgeDuty(ctx context.Context, kind int32, id uint64) error {
	return k.BridgeDutyQueue.Set(ctx, collections.Join(kind, id))
}

// FlushBridgeDuty runs in the module EndBlocker. It opens the grace period of
// every bridge event that finalized this block, then reports each event whose
// grace period ends at this height to the unified slashing engine, exactly once.
//
// An event is reported bridge_grace_blocks after it finalized, with every
// attestation recorded by then, so a validator that attests a few blocks after
// the 2/3 threshold was crossed is credited rather than marked a miss. With a
// grace of 0 the report happens in the finalization block itself.
func (k Keeper) FlushBridgeDuty(ctx context.Context) error {
	if err := k.openBridgeDuty(ctx); err != nil {
		return err
	}
	return k.reportDueBridgeDuty(ctx)
}

// openBridgeDuty moves this block's finalized events from the queue to the
// pending set, and snapshots the bonded validators: those are the ones that owe
// the event, so a validator that bonds during the grace period is not charged
// for an event it could not attest. The snapshot is taken here rather than when
// the event finalizes so its gas never falls on the attesting validator.
func (k Keeper) openBridgeDuty(ctx context.Context) error {
	var finalized []collections.Pair[int32, uint64]
	if err := k.BridgeDutyQueue.Walk(ctx, nil, func(key collections.Pair[int32, uint64]) (bool, error) {
		finalized = append(finalized, key)
		return false, nil
	}); err != nil {
		return err
	}
	if len(finalized) == 0 {
		return nil
	}
	// The parent keeper is not wired (standalone/tests): nothing to report to.
	if k.oracleKeeper == nil {
		return k.BridgeDutyQueue.Clear(ctx, nil)
	}

	grace, err := k.oracleKeeper.BridgeGraceBlocks(ctx)
	if err != nil {
		return err
	}
	bonded, err := k.oracleKeeper.BondedValidators(ctx)
	if err != nil {
		return err
	}
	due := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight()) + grace

	for _, key := range finalized {
		if err := k.BridgeDutyPending.Set(ctx, collections.Join3(due, key.K1(), key.K2())); err != nil {
			return err
		}
		for _, valoper := range bonded {
			if err := k.BridgeDutyEligible.Set(ctx, collections.Join3(key.K1(), key.K2(), valoper)); err != nil {
				return err
			}
		}
	}
	return k.BridgeDutyQueue.Clear(ctx, nil)
}

// reportDueBridgeDuty reports and removes every pending event whose grace
// period has ended.
func (k Keeper) reportDueBridgeDuty(ctx context.Context) error {
	height := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())

	// Pending keys are ordered by due height, so stop at the first later one.
	var due []collections.Triple[uint64, int32, uint64]
	if err := k.BridgeDutyPending.Walk(ctx, nil, func(key collections.Triple[uint64, int32, uint64]) (bool, error) {
		if key.K1() > height {
			return true, nil
		}
		due = append(due, key)
		return false, nil
	}); err != nil {
		return err
	}

	for _, key := range due {
		kind, id := key.K2(), key.K3()

		var eligible [][]byte
		eligibleRange := collections.NewSuperPrefixedTripleRange[int32, uint64, []byte](kind, id)
		if err := k.BridgeDutyEligible.Walk(ctx, eligibleRange, func(e collections.Triple[int32, uint64, []byte]) (bool, error) {
			eligible = append(eligible, append([]byte(nil), e.K3()...))
			return false, nil
		}); err != nil {
			return err
		}

		confirmations, found, err := k.bridgeDutyConfirmations(ctx, kind, id)
		if err != nil {
			return err
		}
		if found {
			if err := k.reportBridgeEvent(ctx, eligible, confirmations); err != nil {
				return err
			}
		}

		if err := k.BridgeDutyEligible.Clear(ctx, eligibleRange); err != nil {
			return err
		}
		if err := k.BridgeDutyPending.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// bridgeDutyConfirmations loads the attestations recorded on an event. A record
// that no longer exists is reported as not found, never as an error: this runs
// in EndBlock, where an error halts the chain.
func (k Keeper) bridgeDutyConfirmations(ctx context.Context, kind int32, id uint64) ([]*types.Confirmation, bool, error) {
	var confirmations []*types.Confirmation
	var err error
	switch kind {
	case bridgeDutyKindDeposit:
		var d types.Deposit
		d, err = k.Deposit.Get(ctx, id)
		confirmations = d.ValidatorConfirmations
	case bridgeDutyKindWithdrawal:
		var w types.Withdrawal
		w, err = k.Withdrawal.Get(ctx, id)
		confirmations = w.ValidatorConfirmations
	default:
		return nil, false, nil
	}
	if errors.Is(err, collections.ErrNotFound) {
		return nil, false, nil
	}
	return confirmations, err == nil, err
}

// reportBridgeEvent tells the parent x/oracle engine which of the eligible
// validators attested a bridge event by the end of its grace period, so it can
// accrue the bridge duty of the unified slashing counter (plan §2b).
// Confirmations carry validator OPERATOR addresses (valoper bech32); they decode
// to the same bytes the parent keys its tally by.
func (k Keeper) reportBridgeEvent(ctx context.Context, eligible [][]byte, confirmations []*types.Confirmation) error {
	if k.oracleKeeper == nil {
		return nil
	}
	attesters := make([][]byte, 0, len(confirmations))
	for _, c := range confirmations {
		valAddr, err := sdk.ValAddressFromBech32(c.ValidatorAddress)
		if err != nil {
			continue
		}
		attesters = append(attesters, valAddr.Bytes())
	}
	return k.oracleKeeper.RecordBridgeEvent(ctx, eligible, attesters)
}

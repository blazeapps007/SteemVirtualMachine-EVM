package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"steemvm/x/oracle/bridge/types"
)

// ValidateValidatorCreationEligibility is the single source of truth for whether
// an account may create or keep a validator. It is read-only and is called by
// the staking gate (app/stakinggate) for MsgCreateValidator, and through
// ValidateValidatorEdit for MsgEditValidator.
//
// operatorValBytes is the validator operator address' 20 bytes, which are the
// SAME bytes as the operator's account address (valoper and account differ only
// in bech32 prefix). moniker is the validator's staking Description.moniker,
// which must be the operator's Steem username.
//
// When the name service is disabled the check is a no-op (the whole feature is
// inert). Otherwise the moniker must be a Steem username whose name link is
// ACTIVE and owned by this exact account.
//
// Since v0.0.9, Description.details is free text: the Steem owner/active/posting
// public keys it used to have to carry are no longer required. Nothing read
// them; svm.bank's multisig uses the Steem account's own on-chain authorities.
func (k Keeper) ValidateValidatorCreationEligibility(ctx context.Context, operatorValBytes []byte, moniker string) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			// steembridge genesis has not been applied yet. This path is hit when
			// genesis gentxs execute through the ante during InitChain, before
			// this module's InitGenesis runs (genutil InitGenesis is ordered
			// ahead of steembridge). Genesis validators are trusted — their
			// identity is seeded in genesis — so there is nothing to enforce.
			return nil
		}
		return err
	}
	if !params.NameServiceEnabled {
		return nil
	}

	username := strings.TrimSpace(moniker)
	if username == "" {
		return errors.New("validator moniker must be its Steem username (missing)")
	}

	record, err := k.ActiveName.Get(ctx, username)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return fmt.Errorf("steem username %q (validator moniker) has no active name-service registration; "+
				"register and confirm the name before creating a validator", username)
		}
		return err
	}

	linkedBytes, err := k.addressCodec.StringToBytes(record.Address)
	if err != nil {
		return err
	}
	if !bytes.Equal(linkedBytes, operatorValBytes) {
		return fmt.Errorf("steem username %q (validator moniker) is registered to a different account than this validator operator",
			username)
	}
	return nil
}

// ValidateValidatorEdit is the MsgEditValidator counterpart. x/staking's
// DoNotModifyDesc sentinel means "leave it unchanged", so an edit that keeps the
// moniker cannot affect the identity and is allowed through (details is free
// text). An edit that changes the moniker must name a Steem username that is an
// ACTIVE name link owned by this operator.
func (k Keeper) ValidateValidatorEdit(ctx context.Context, operatorValBytes []byte, editMoniker string) error {
	if editMoniker == stakingtypes.DoNotModifyDesc {
		return nil
	}
	return k.ValidateValidatorCreationEligibility(ctx, operatorValBytes, editMoniker)
}

// GetValidatorIdentity loads a validator by operator address and returns its
// Steem username (the moniker). The owner/active/posting keys are filled in
// only if the validator's Description.details still carries them in the
// owner=STM...;active=STM...;posting=STM... form (validators created before
// v0.0.9); otherwise they are empty. Used by the ValidatorIdentity query.
func (k Keeper) GetValidatorIdentity(ctx context.Context, valAddr sdk.ValAddress) (types.ValidatorIdentity, error) {
	validator, err := k.stakingKeeper.GetValidator(ctx, valAddr)
	if err != nil {
		return types.ValidatorIdentity{}, err
	}
	if full, err := types.ParseValidatorIdentity(validator.Description.Moniker, validator.Description.Details); err == nil {
		return full, nil
	}
	return types.ValidatorIdentity{SteemUsername: strings.TrimSpace(validator.Description.Moniker)}, nil
}

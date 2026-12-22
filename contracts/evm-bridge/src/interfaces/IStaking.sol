// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

/// @dev The read half of cosmos/evm's staking precompile at 0x…0800 (v0.7.5). `operatorAddress` is the
/// validator's 0x address as a string.
interface IStaking {
    struct PageRequest {
        bytes key;
        uint64 offset;
        uint64 limit;
        bool countTotal;
        bool reverse;
    }

    struct PageResponse {
        bytes nextKey;
        uint64 total;
    }

    struct Description {
        string moniker;
        string identity;
        string website;
        string securityContact;
        string details;
    }

    struct Validator {
        string operatorAddress;
        string consensusPubkey;
        bool jailed;
        uint8 status; // 0 unknown, 1 unbonded, 2 unbonding, 3 bonded
        uint256 tokens;
        uint256 delegatorShares;
        Description description;
        int64 unbondingHeight;
        int64 unbondingTime;
        uint256 commission;
        uint256 minSelfDelegation;
    }

    function validator(address validatorAddress) external view returns (Validator memory);

    function validators(string memory status, PageRequest calldata pageRequest)
        external
        view
        returns (Validator[] memory, PageResponse memory);
}

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

/// @title Constants, structs and EIP-712 hashing shared by both sides of the bridge.
/// The oracle clients implement the same hashing; oracle/evmbridge/vectors.json checks they agree.
library BridgeTypes {
    uint256 internal constant TOTAL_WEIGHT = 10_000;
    uint256 internal constant THRESHOLD = 7_500;
    uint256 internal constant PAUSE_THRESHOLD = 6_700;
    uint256 internal constant FAST_UNPAUSE_THRESHOLD = 9_000;

    // The tokens listed from the start. SvmBridgeTokens has the full list.
    uint32 internal constant STEEM = 0;
    uint32 internal constant SBD = 1;
    uint32 internal constant SHERPA = 2;

    // Actions validators sign. The same signature counts as the vote on the hub and as the proof on
    // the minter, so one command covers both chains.
    uint8 internal constant PAUSE = 1; // both
    uint8 internal constant UNPAUSE = 2; // both
    uint8 internal constant SET_CAP = 3; // both; target = asset
    uint8 internal constant SET_DAILY_LIMIT = 4; // both; target = asset
    uint8 internal constant SET_MIN_AMOUNT = 5; // both; target = asset
    uint8 internal constant ADD_RELAYER = 6; // minter; target = relayer
    uint8 internal constant REMOVE_RELAYER = 7; // minter; target = relayer
    uint8 internal constant MIGRATE = 8; // minter; target = new minter
    uint8 internal constant ADD_TOKEN = 9; // both; target = asset, value = tokenHash
    uint8 internal constant SET_TOKEN_OPEN = 10; // both; target = asset, value = 1 open, 0 closed
    uint8 internal constant SET_RELAYER_MIN_BALANCE = 20; // hub only
    uint8 internal constant SET_RELAY_REWARD = 21; // hub only
    uint8 internal constant ADD_RPC = 22; // hub only; value = keccak256(abi.encode(provider, url))
    uint8 internal constant REMOVE_RPC = 23; // hub only; value as above

    bytes32 internal constant DOMAIN_TYPEHASH =
        keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)");
    bytes32 internal constant DELIVER_TYPEHASH = keccak256("Deliver(uint256 id,uint32 asset,address to,uint256 amount)");
    bytes32 internal constant SET_TYPEHASH =
        keccak256("UpdateValidatorSet(uint64 nonce,address[] signers,uint16[] weights)");
    bytes32 internal constant ACTION_TYPEHASH =
        keccak256("Action(uint256 nonce,uint8 kind,address target,uint256 value)");
    bytes32 internal constant REGISTER_TYPEHASH =
        keccak256("RegisterBridgeKey(address operator,address bridgeKey,uint256 nonce)");

    struct ValidatorSet {
        uint64 nonce;
        address[] signers; // strictly ascending
        uint16[] weights; // sum = 10000
    }

    /// @dev One signature and the position of its signer in the validator set.
    struct Sig {
        uint16 index;
        uint8 v;
        bytes32 r;
        bytes32 s;
    }

    /// @dev A token as validators vote on it.
    struct Token {
        uint64 chainId; // its home: SteemVM's or BNB Chain's chain ID
        address token; // its address there; zero = STEEM
        uint8 decimals;
        string name; // the original's; wrapped it becomes "Wrapped <name>" and "w<symbol>"
        string symbol;
        uint256 cap; // most that can be away from home
        uint256 dailyLimit;
        uint256 minAmount;
    }

    error BadSignature();

    function domain(string memory name, uint256 chainId, address verifyingContract) internal pure returns (bytes32) {
        return keccak256(
            abi.encode(DOMAIN_TYPEHASH, keccak256(bytes(name)), keccak256("1"), chainId, verifyingContract)
        );
    }

    function minterDomain(uint256 chainId, address minter) internal pure returns (bytes32) {
        return domain("SteemVM Bridge", chainId, minter);
    }

    function hubDomain(uint256 chainId, address hub) internal pure returns (bytes32) {
        return domain("SteemVM Bridge Hub", chainId, hub);
    }

    function digest(bytes32 domainSeparator, bytes32 structHash) internal pure returns (bytes32) {
        return keccak256(abi.encodePacked(hex"1901", domainSeparator, structHash));
    }

    function hashDeliver(uint256 id, uint32 asset, address to, uint256 amount) internal pure returns (bytes32) {
        return keccak256(abi.encode(DELIVER_TYPEHASH, id, asset, to, amount));
    }

    function hashAction(uint256 nonce, uint8 kind, address target, uint256 value) internal pure returns (bytes32) {
        return keccak256(abi.encode(ACTION_TYPEHASH, nonce, kind, target, value));
    }

    function tokenHash(Token memory t) internal pure returns (bytes32) {
        return keccak256(abi.encode(t));
    }

    /// @dev EIP-712 hash of the set. abi.encodePacked pads array elements to 32 bytes, as EIP-712 asks.
    function hashSetStruct(ValidatorSet memory s) internal pure returns (bytes32) {
        return keccak256(
            abi.encode(
                SET_TYPEHASH,
                s.nonce,
                keccak256(abi.encodePacked(s.signers)),
                keccak256(abi.encodePacked(s.weights))
            )
        );
    }

    /// @dev What the minter stores instead of the whole set.
    function setHash(ValidatorSet memory s) internal pure returns (bytes32) {
        return keccak256(abi.encode(s.nonce, s.signers, s.weights));
    }

    /// @dev ecrecover that refuses the zero address and malleable (high-s) signatures.
    function recover(bytes32 digest_, uint8 v, bytes32 r, bytes32 s) internal pure returns (address signer) {
        if (uint256(s) > 0x7FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF5D576E7357A4501DDFE92F46681B20A0) revert BadSignature();
        signer = ecrecover(digest_, v, r, s);
        if (signer == address(0)) revert BadSignature();
    }

    function assetTarget(uint32 asset) internal pure returns (address) {
        return address(uint160(asset));
    }
}

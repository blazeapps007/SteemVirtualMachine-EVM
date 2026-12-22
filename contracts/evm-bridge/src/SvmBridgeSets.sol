// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {Apportion} from "./lib/Apportion.sol";
import {IStaking} from "./interfaces/IStaking.sol";

/// @title Who the validators are and what each one weighs. Created by the hub.
/// Weights always come from live stake (staking precompile), so nobody can pass their own numbers. The
/// ACTIVE set is the one the BNB contract holds now; the hub switches it once validators confirm that.
contract SvmBridgeSets {
    IStaking internal constant STAKING = IStaking(0x0000000000000000000000000000000000000800);
    uint256 internal constant TOLERANCE = 50;

    struct SetData {
        uint64 nonce;
        uint64 height; // block whose stake it was computed from
        uint64 createdAt;
        address[] signers; // ascending
        uint16[] weights; // sum = 10000
        address[] operators; // same order as signers
    }

    address public immutable hub;
    uint256 public immutable jailGraceBlocks;
    bytes32 public immutable domainSeparator;

    bytes32 public activeHash;
    bytes32 public pendingHash;
    uint64 public activatedAt;
    mapping(bytes32 setHash => SetData) internal _sets;
    mapping(bytes32 setHash => mapping(address signer => uint16)) public weightIn;

    mapping(address operator => address) public keyOf;
    mapping(address key => address) public operatorOfKey;
    mapping(address operator => uint256) public keyNonce;

    event BridgeKeyRegistered(address indexed operator, address indexed key);
    event SetProposed(uint64 indexed nonce, bytes32 setHash);
    event SetActivated(uint64 indexed nonce, bytes32 setHash);

    error OnlyHub();
    error NotValidator();
    error BadKey();
    error NoChange();
    error Unknown();
    error NotEnoughRegistered(uint256 registered, uint256 total);

    modifier onlyHub() {
        if (msg.sender != hub) revert OnlyHub();
        _;
    }

    constructor(uint256 jailGraceBlocks_) {
        hub = msg.sender;
        jailGraceBlocks = jailGraceBlocks_;
        domainSeparator = BridgeTypes.hubDomain(block.chainid, msg.sender);
    }

    // ------------------------------------------------------------- validators

    /// @notice Registers the caller as `operator`'s bridge key. The operator key signs the approval, and
    /// being the caller proves the bridge key is held. It counts from the next validator-set update.
    function registerBridgeKey(address operator, uint8 v, bytes32 r, bytes32 s) external {
        address key = msg.sender;
        bytes32 h = keccak256(abi.encode(BridgeTypes.REGISTER_TYPEHASH, operator, key, keyNonce[operator]++));
        if (BridgeTypes.recover(BridgeTypes.digest(domainSeparator, h), v, r, s) != operator) revert BadKey();
        address used = operatorOfKey[key];
        if (used != address(0) && used != operator) revert BadKey();
        if (STAKING.validator(operator).status == 0) revert NotValidator();
        // Another validator's operator address can't be a bridge key: it may be in the set itself.
        if (key != operator && STAKING.validator(key).status != 0) revert BadKey();
        operatorOfKey[key] = operator;
        keyOf[operator] = key;
        emit BridgeKeyRegistered(operator, key);
    }

    // -------------------------------------------------------------------- hub

    /// @notice Creates and activates set 1, once validators holding 90% of the stake have registered.
    function start() external onlyHub {
        (address[] memory ops, uint256[] memory stakes) = stakesNow();
        uint256 total;
        uint256 registered;
        for (uint256 i; i < ops.length; ++i) {
            total += stakes[i];
            if (keyOf[ops[i]] != address(0)) registered += stakes[i];
        }
        if (registered * 10 < total * 9) revert NotEnoughRegistered(registered, total);
        pendingHash = _store(1, ops, stakes);
        _activate(pendingHash);
    }

    /// @notice Computes the next set from live stake. Reverts if it barely differs from the active one.
    function propose() external onlyHub {
        (address[] memory ops, uint256[] memory stakes) = stakesNow();
        bytes32 h = _store(_sets[activeHash].nonce + 1, ops, stakes);
        if (!_differs(_sets[h].signers, _sets[h].weights)) revert NoChange();
        pendingHash = h;
    }

    function activate(bytes32 setHash) external onlyHub {
        if (_sets[setHash].nonce != _sets[activeHash].nonce + 1) revert Unknown();
        _activate(setHash);
    }

    // ------------------------------------------------------------------ reads

    function getSet(bytes32 setHash) external view returns (SetData memory) {
        return _sets[setHash];
    }

    function nonceOf(bytes32 setHash) external view returns (uint64) {
        return _sets[setHash].nonce;
    }

    /// @notice When the last update started or finished.
    function lastChange() external view returns (uint256) {
        uint256 created = _sets[pendingHash].createdAt;
        return created > activatedAt ? created : activatedAt;
    }

    /// @notice The EIP-712 struct hash validators sign for a set.
    function structHash(bytes32 setHash) external view returns (bytes32) {
        SetData storage s = _sets[setHash];
        return BridgeTypes.hashSetStruct(BridgeTypes.ValidatorSet(s.nonce, s.signers, s.weights));
    }

    function activeWeight(address signer) external view returns (bytes32 active, uint16 weight) {
        active = activeHash;
        weight = weightIn[active][signer];
    }

    /// @notice Members of the active or the pending set can sign: BNB may already hold the pending one.
    function canSign(address signer) external view returns (bool) {
        return weightIn[activeHash][signer] != 0 || weightIn[pendingHash][signer] != 0;
    }

    /// @notice Total weight of `voters` in one set.
    function count(bytes32 setHash, address[] calldata voters) external view returns (uint256 weight) {
        for (uint256 i; i < voters.length; ++i) {
            weight += weightIn[setHash][voters[i]];
        }
    }

    function operatorOf(address key) external view returns (address) {
        address op = operatorOfKey[key];
        return op == address(0) ? key : op;
    }

    function bonded(address op) external view returns (bool) {
        IStaking.Validator memory v = STAKING.validator(op);
        return v.status == 3 && !v.jailed;
    }

    /// @notice Whether live stake differs enough from the active set: a member changed, or a weight moved
    /// by more than 50.
    function updateNeeded() external view returns (bool) {
        if (activeHash == 0) return false;
        (address[] memory ops, uint256[] memory stakes) = stakesNow();
        (address[] memory signers, uint16[] memory weights,) = _build(ops, stakes);
        return _differs(signers, weights);
    }

    /// @notice Bonded validators and their stake, plus active members jailed less than `jailGraceBlocks`
    /// ago, so a short downtime jail doesn't change the set.
    function stakesNow() public view returns (address[] memory ops, uint256[] memory stakes) {
        (IStaking.Validator[] memory vals,) =
            STAKING.validators("BOND_STATUS_BONDED", IStaking.PageRequest("", 0, 500, false, false));
        address[] memory current = _sets[activeHash].operators;
        ops = new address[](vals.length + current.length);
        stakes = new uint256[](ops.length);
        uint256 n;
        for (uint256 i; i < vals.length; ++i) {
            if (vals[i].tokens == 0 || vals[i].jailed) continue;
            ops[n] = _parse(vals[i].operatorAddress);
            stakes[n++] = vals[i].tokens;
        }
        uint256 live = n;
        for (uint256 i; i < current.length; ++i) {
            bool found;
            for (uint256 k; k < live && !found; ++k) {
                found = ops[k] == current[i];
            }
            if (found) continue;
            IStaking.Validator memory v = STAKING.validator(current[i]);
            if (!v.jailed || v.tokens == 0 || v.unbondingHeight <= 0) continue;
            if (uint256(uint64(v.unbondingHeight)) + jailGraceBlocks <= block.number) continue;
            ops[n] = current[i];
            stakes[n++] = v.tokens;
        }
        assembly {
            mstore(ops, n)
            mstore(stakes, n)
        }
    }

    // --------------------------------------------------------------- internal

    /// @dev The signer a validator is listed under: its bridge key, or its operator address if it never
    /// registered one. If another validator already uses that address as its key, a placeholder nobody
    /// controls keeps the weight counted without listing one signer twice.
    function _signerOf(address op) private view returns (address) {
        address key = keyOf[op];
        if (key != address(0)) return key;
        address taken = operatorOfKey[op];
        return taken == address(0) || taken == op ? op : address(uint160(uint256(keccak256(abi.encode(op)))));
    }

    function _build(address[] memory ops, uint256[] memory stakes)
        private
        view
        returns (address[] memory signers, uint16[] memory weights, address[] memory sortedOps)
    {
        uint256 n = ops.length;
        signers = new address[](n);
        address[] memory unsorted = new address[](n);
        for (uint256 i; i < n; ++i) {
            signers[i] = unsorted[i] = _signerOf(ops[i]);
        }
        weights = Apportion.weights(signers, stakes); // sorts signers in place
        sortedOps = new address[](n);
        for (uint256 i; i < n; ++i) {
            for (uint256 k; k < n; ++k) {
                if (unsorted[k] == signers[i]) {
                    sortedOps[i] = ops[k];
                    break;
                }
            }
        }
    }

    function _store(uint64 nonce, address[] memory ops, uint256[] memory stakes) private returns (bytes32 h) {
        (address[] memory signers, uint16[] memory weights, address[] memory sortedOps) = _build(ops, stakes);
        h = BridgeTypes.setHash(BridgeTypes.ValidatorSet(nonce, signers, weights));
        _sets[h] = SetData(nonce, uint64(block.number), uint64(block.timestamp), signers, weights, sortedOps);
        for (uint256 i; i < signers.length; ++i) {
            weightIn[h][signers[i]] = weights[i];
        }
        emit SetProposed(nonce, h);
    }

    function _activate(bytes32 h) private {
        activeHash = h;
        pendingHash = 0;
        activatedAt = uint64(block.timestamp);
        emit SetActivated(_sets[h].nonce, h);
    }

    function _differs(address[] memory signers, uint16[] memory weights) private view returns (bool) {
        if (signers.length != _sets[activeHash].signers.length) return true;
        for (uint256 i; i < signers.length; ++i) {
            uint256 a = weightIn[activeHash][signers[i]];
            uint256 b = weights[i];
            if (a == 0 || (a > b ? a - b : b - a) > TOLERANCE) return true;
        }
        return false;
    }

    function _parse(string memory text) private pure returns (address) {
        bytes memory b = bytes(text);
        if (b.length != 42) revert BadKey();
        uint160 out;
        for (uint256 i = 2; i < 42; ++i) {
            uint8 c = uint8(b[i]);
            if (c >= 48 && c <= 57) c -= 48;
            else if (c >= 65 && c <= 70) c -= 55;
            else if (c >= 97 && c <= 102) c -= 87;
            else revert BadKey();
            out = out * 16 + c;
        }
        return address(out);
    }
}

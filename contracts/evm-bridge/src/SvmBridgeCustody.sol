// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {ReentrancyGuard} from "@openzeppelin/contracts/utils/ReentrancyGuard.sol";
import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {RollingNet} from "./lib/RollingNet.sol";

/// @title Holds everything locked on SteemVM: STEEM, SBD and the relay fees.
/// It obeys one controller, the hub. Only the gov module address, which has no private key, can change
/// the controller, so that takes a chain upgrade. The caps and daily limits are enforced here, so a bug
/// in the hub can't release more than a day's limit.
contract SvmBridgeCustody is ReentrancyGuard {
    using SafeERC20 for IERC20;
    using RollingNet for RollingNet.Window;

    struct Limits {
        uint256 cap; // most that can be locked in total
        uint256 dailyLimit; // most that can be released, net of what comes in, per rolling 24 h
        uint256 nextCap; // a raise that is still waiting
        uint256 nextDailyLimit;
        uint64 capAt; // when the raise takes effect; 0 = none waiting
        uint64 dailyLimitAt;
    }

    address public immutable gov;
    IERC20 public immutable sbd;
    uint256 public immutable raiseDelay;

    address public controller;
    uint256 public lastId; // withdrawal counter; never resets, even if the hub is replaced
    uint256 public fees; // STEEM held for relay fees and rewards
    mapping(uint8 asset => uint256) public locked;
    mapping(uint8 asset => Limits) internal _limits;
    mapping(uint8 asset => RollingNet.Window) internal _net; // released minus locked

    event Locked(uint256 indexed id, uint8 indexed asset, address indexed from, uint256 amount);
    event Released(uint8 indexed asset, address indexed to, uint256 amount);
    event FeePaid(address indexed to, uint256 amount);
    event CapSet(uint8 indexed asset, uint256 value, uint256 effectiveAt);
    event DailyLimitSet(uint8 indexed asset, uint256 value, uint256 effectiveAt);
    event RaisesCancelled();
    event ControllerChanged(address indexed from, address indexed to);

    error OnlyController();
    error OnlyGov();
    error BadAsset();
    error BadAmount();
    error CapExceeded();
    error DailyLimitExceeded();
    error TransferFailed();

    modifier onlyController() {
        if (msg.sender != controller) revert OnlyController();
        _;
    }

    constructor(
        address controller_,
        address gov_,
        IERC20 sbd_,
        uint256 raiseDelay_,
        uint256[2] memory caps,
        uint256[2] memory dailyLimits
    ) {
        controller = controller_;
        gov = gov_;
        sbd = sbd_;
        raiseDelay = raiseDelay_;
        for (uint8 a; a < BridgeTypes.ASSETS; ++a) {
            _limits[a].cap = caps[a];
            _limits[a].dailyLimit = dailyLimits[a];
        }
        emit ControllerChanged(address(0), controller_);
    }

    /// @notice Locks `amount` from `from` and gives the withdrawal its id. For STEEM, msg.value is the
    /// amount plus the relay fee; for SBD it's the fee alone and `from` must have approved this contract.
    function lock(uint8 asset, address from, uint256 amount, uint256 fee)
        external
        payable
        onlyController
        nonReentrant
        returns (uint256 id)
    {
        if (asset >= BridgeTypes.ASSETS) revert BadAsset();
        if (amount == 0) revert BadAmount();
        if (locked[asset] + amount > capOf(asset)) revert CapExceeded();
        locked[asset] += amount;
        fees += fee;
        _net[asset].add(-int256(amount));
        id = ++lastId;
        if (asset == BridgeTypes.STEEM) {
            if (msg.value != amount + fee) revert BadAmount();
        } else {
            if (msg.value != fee) revert BadAmount();
            uint256 before = sbd.balanceOf(address(this));
            sbd.safeTransferFrom(from, address(this), amount);
            if (sbd.balanceOf(address(this)) - before != amount) revert BadAmount();
        }
        emit Locked(id, asset, from, amount);
    }

    /// @notice Sends locked funds to `to`, within the daily limit.
    function release(uint8 asset, address to, uint256 amount) external onlyController nonReentrant {
        if (asset >= BridgeTypes.ASSETS) revert BadAsset();
        locked[asset] -= amount; // reverts if more than is locked
        _net[asset].add(int256(amount));
        if (_net[asset].sum() > int256(dailyLimitOf(asset))) revert DailyLimitExceeded();
        if (asset == BridgeTypes.STEEM) _send(to, amount);
        else sbd.safeTransfer(to, amount);
        emit Released(asset, to, amount);
    }

    /// @notice Adds STEEM to the fee balance (a raised relay fee or a reward top-up).
    function addFees() external payable onlyController {
        fees += msg.value;
    }

    function payFee(address to, uint256 amount) external onlyController nonReentrant {
        fees -= amount;
        _send(to, amount);
        emit FeePaid(to, amount);
    }

    /// @notice Lowering is immediate and drops a waiting raise. Raising waits `raiseDelay`.
    function setCap(uint8 asset, uint256 value) external onlyController {
        if (asset >= BridgeTypes.ASSETS) revert BadAsset();
        Limits storage l = _limits[asset];
        l.cap = capOf(asset);
        (l.nextCap, l.capAt) = (0, 0);
        uint256 at = block.timestamp;
        if (value > l.cap) {
            at += raiseDelay;
            (l.nextCap, l.capAt) = (value, uint64(at));
        } else {
            l.cap = value;
        }
        emit CapSet(asset, value, at);
    }

    /// @notice Same rules as setCap.
    function setDailyLimit(uint8 asset, uint256 value) external onlyController {
        if (asset >= BridgeTypes.ASSETS) revert BadAsset();
        Limits storage l = _limits[asset];
        l.dailyLimit = dailyLimitOf(asset);
        (l.nextDailyLimit, l.dailyLimitAt) = (0, 0);
        uint256 at = block.timestamp;
        if (value > l.dailyLimit) {
            at += raiseDelay;
            (l.nextDailyLimit, l.dailyLimitAt) = (value, uint64(at));
        } else {
            l.dailyLimit = value;
        }
        emit DailyLimitSet(asset, value, at);
    }

    /// @notice A pause stops every raise that is still waiting.
    function cancelRaises() external onlyController {
        for (uint8 a; a < BridgeTypes.ASSETS; ++a) {
            Limits storage l = _limits[a];
            (l.cap, l.dailyLimit) = (capOf(a), dailyLimitOf(a));
            (l.nextCap, l.nextDailyLimit, l.capAt, l.dailyLimitAt) = (0, 0, 0, 0);
        }
        emit RaisesCancelled();
    }

    /// @notice Only a chain upgrade can act as the gov module address.
    function setController(address next) external {
        if (msg.sender != gov) revert OnlyGov();
        emit ControllerChanged(controller, next);
        controller = next;
    }

    function capOf(uint8 asset) public view returns (uint256) {
        Limits storage l = _limits[asset];
        return l.capAt != 0 && block.timestamp >= l.capAt ? l.nextCap : l.cap;
    }

    function dailyLimitOf(uint8 asset) public view returns (uint256) {
        Limits storage l = _limits[asset];
        return l.dailyLimitAt != 0 && block.timestamp >= l.dailyLimitAt ? l.nextDailyLimit : l.dailyLimit;
    }

    function limits(uint8 asset) external view returns (Limits memory) {
        return _limits[asset];
    }

    /// @notice Released minus locked over the last 24 hours. Negative when more came in.
    function netReleased(uint8 asset) external view returns (int256) {
        return _net[asset].sum();
    }

    function _send(address to, uint256 amount) private {
        (bool ok,) = to.call{value: amount}("");
        if (!ok) revert TransferFailed();
    }
}

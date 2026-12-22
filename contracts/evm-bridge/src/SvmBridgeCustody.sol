// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {ReentrancyGuard} from "@openzeppelin/contracts/utils/ReentrancyGuard.sol";
import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {RollingNet} from "./lib/RollingNet.sol";
import {WrappedToken} from "./WrappedToken.sol";

/// @title Holds everything locked on SteemVM: STEEM, SBD, SHERPA, later tokens and the relay fees.
/// Tokens whose home is BNB Chain are wrapped here: it mints them on arrival and burns them on the way out.
/// It obeys one controller, the hub. Only the gov module address, which has no private key, can change
/// the controller, so that takes a chain upgrade. The caps and daily limits are enforced here, so a bug
/// in the hub can't release more than a day's limit.
contract SvmBridgeCustody is ReentrancyGuard {
    using SafeERC20 for IERC20;
    using RollingNet for RollingNet.Window;

    enum AssetKind {
        None,
        Steem,
        Home, // an ERC-20 from SteemVM: locked and released
        Wrapped // from BNB Chain: burned and minted
    }

    struct Limits {
        uint256 cap; // most that can be locked (or minted) in total
        uint256 dailyLimit; // most that can be released (or minted), net of what comes in, per rolling 24 h
        uint256 nextCap; // a raise that is still waiting
        uint256 nextDailyLimit;
        uint64 capAt; // when the raise takes effect; 0 = none waiting
        uint64 dailyLimitAt;
    }

    address public immutable gov;
    uint256 public immutable raiseDelay;

    address public controller;
    uint256 public lastId; // withdrawal counter; never resets, even if the hub is replaced
    uint256 public fees; // STEEM held for relay fees and rewards
    uint32[] internal _assets;
    mapping(uint32 asset => AssetKind) public kindOf;
    mapping(uint32 asset => address) public tokenOf; // zero = STEEM
    mapping(uint32 asset => uint256) public locked; // zero for wrapped tokens
    mapping(uint32 asset => Limits) internal _limits;
    mapping(uint32 asset => RollingNet.Window) internal _net; // released minus locked

    event AssetAdded(uint32 indexed asset, address indexed token, AssetKind kind, uint256 cap, uint256 dailyLimit);
    event Locked(uint256 indexed id, uint32 indexed asset, address indexed from, uint256 amount);
    event Released(uint32 indexed asset, address indexed to, uint256 amount);
    event FeePaid(address indexed to, uint256 amount);
    event CapSet(uint32 indexed asset, uint256 value, uint256 effectiveAt);
    event DailyLimitSet(uint32 indexed asset, uint256 value, uint256 effectiveAt);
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
        uint256 raiseDelay_,
        address[] memory tokens, // assets 0, 1, …; the first is STEEM
        uint256[] memory caps,
        uint256[] memory dailyLimits
    ) {
        controller = controller_;
        gov = gov_;
        raiseDelay = raiseDelay_;
        for (uint32 a; a < tokens.length; ++a) {
            if ((a == BridgeTypes.STEEM) != (tokens[a] == address(0))) revert BadAsset();
            _add(a, tokens[a], a == BridgeTypes.STEEM ? AssetKind.Steem : AssetKind.Home, caps[a], dailyLimits[a]);
        }
        emit ControllerChanged(address(0), controller_);
    }

    /// @notice Accepts a token that validators listed. An asset is added once and never changes its token.
    function addAsset(uint32 asset, address token, bool home, uint256 cap, uint256 dailyLimit)
        external
        onlyController
    {
        if (token == address(0)) revert BadAsset();
        _add(asset, token, home ? AssetKind.Home : AssetKind.Wrapped, cap, dailyLimit);
    }

    /// @notice Locks `amount` from `from` (burns it, if it's a wrapped token) and gives the withdrawal its id.
    /// For STEEM, msg.value is the amount plus the relay fee. For tokens it's the fee alone, and `from` must
    /// have approved this contract unless the token is a wrapped one.
    function lock(uint32 asset, address from, uint256 amount, uint256 fee)
        external
        payable
        onlyController
        nonReentrant
        returns (uint256 id)
    {
        AssetKind kind = _known(asset);
        if (amount == 0 || msg.value != (kind == AssetKind.Steem ? amount + fee : fee)) revert BadAmount();
        if (kind != AssetKind.Wrapped) {
            if (locked[asset] + amount > capOf(asset)) revert CapExceeded();
            locked[asset] += amount;
        }
        fees += fee;
        _net[asset].add(-int256(amount));
        id = ++lastId;
        if (kind == AssetKind.Home) {
            IERC20 token = IERC20(tokenOf[asset]);
            uint256 before = token.balanceOf(address(this));
            token.safeTransferFrom(from, address(this), amount);
            if (token.balanceOf(address(this)) - before != amount) revert BadAmount();
        } else if (kind == AssetKind.Wrapped) {
            WrappedToken(tokenOf[asset]).burn(from, amount);
        }
        emit Locked(id, asset, from, amount);
    }

    /// @notice Sends locked funds to `to`, or mints a wrapped token, within the daily limit.
    function release(uint32 asset, address to, uint256 amount) external onlyController nonReentrant {
        AssetKind kind = _known(asset);
        if (kind != AssetKind.Wrapped) locked[asset] -= amount; // reverts if more than is locked
        _net[asset].add(int256(amount));
        if (_net[asset].sum() > int256(dailyLimitOf(asset))) revert DailyLimitExceeded();
        if (kind == AssetKind.Steem) {
            _send(to, amount);
        } else if (kind == AssetKind.Home) {
            IERC20(tokenOf[asset]).safeTransfer(to, amount);
        } else {
            WrappedToken token = WrappedToken(tokenOf[asset]);
            if (token.totalSupply() + amount > capOf(asset)) revert CapExceeded();
            token.mint(to, amount);
        }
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
    function setCap(uint32 asset, uint256 value) external onlyController {
        _known(asset);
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
    function setDailyLimit(uint32 asset, uint256 value) external onlyController {
        _known(asset);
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
        for (uint256 i; i < _assets.length; ++i) {
            uint32 a = _assets[i];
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

    function assets() external view returns (uint32[] memory) {
        return _assets;
    }

    function capOf(uint32 asset) public view returns (uint256) {
        Limits storage l = _limits[asset];
        return l.capAt != 0 && block.timestamp >= l.capAt ? l.nextCap : l.cap;
    }

    function dailyLimitOf(uint32 asset) public view returns (uint256) {
        Limits storage l = _limits[asset];
        return l.dailyLimitAt != 0 && block.timestamp >= l.dailyLimitAt ? l.nextDailyLimit : l.dailyLimit;
    }

    function limits(uint32 asset) external view returns (Limits memory) {
        return _limits[asset];
    }

    /// @notice Released minus locked over the last 24 hours. Negative when more came in.
    function netReleased(uint32 asset) external view returns (int256) {
        return _net[asset].sum();
    }

    function _known(uint32 asset) private view returns (AssetKind kind) {
        kind = kindOf[asset];
        if (kind == AssetKind.None) revert BadAsset();
    }

    function _add(uint32 asset, address token, AssetKind kind, uint256 cap, uint256 dailyLimit) private {
        if (kindOf[asset] != AssetKind.None) revert BadAsset();
        kindOf[asset] = kind;
        tokenOf[asset] = token;
        _limits[asset].cap = cap;
        _limits[asset].dailyLimit = dailyLimit;
        _assets.push(asset);
        emit AssetAdded(asset, token, kind, cap, dailyLimit);
    }

    function _send(address to, uint256 amount) private {
        (bool ok,) = to.call{value: amount}("");
        if (!ok) revert TransferFailed();
    }
}

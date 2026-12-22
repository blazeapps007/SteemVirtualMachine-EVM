// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {IERC20} from "@openzeppelin/contracts/token/ERC20/IERC20.sol";
import {SafeERC20} from "@openzeppelin/contracts/token/ERC20/utils/SafeERC20.sol";
import {ReentrancyGuard} from "@openzeppelin/contracts/utils/ReentrancyGuard.sol";
import {WrappedToken} from "./WrappedToken.sol";

/// @title Holds the tokens whose home is BNB Chain while their wrapped versions exist on SteemVM.
/// Created by BridgeMinter, its only controller. Empty until validators list such a token. It's separate so
/// that users' approvals survive a new BridgeMinter. It also creates the wrapped tokens, so their addresses
/// don't depend on which BridgeMinter lists them, but hands each one over at once and can't mint.
contract BridgeVault is ReentrancyGuard {
    using SafeERC20 for IERC20;

    address public controller;
    mapping(address token => uint256) public locked;

    event ControllerChanged(address indexed from, address indexed to);

    error OnlyController();
    error BadController();
    error BadAmount();

    modifier onlyController() {
        if (msg.sender != controller) revert OnlyController();
        _;
    }

    constructor() {
        controller = msg.sender;
        emit ControllerChanged(address(0), msg.sender);
    }

    /// @notice Takes `amount` from `from`, which must have approved this contract. Refuses tokens that take a
    /// fee on transfers: exactly `amount` must arrive.
    function lock(address token, address from, uint256 amount) external onlyController nonReentrant {
        locked[token] += amount;
        uint256 before = IERC20(token).balanceOf(address(this));
        IERC20(token).safeTransferFrom(from, address(this), amount);
        if (IERC20(token).balanceOf(address(this)) - before != amount) revert BadAmount();
    }

    function release(address token, address to, uint256 amount) external onlyController nonReentrant {
        locked[token] -= amount; // reverts if more than is locked
        IERC20(token).safeTransfer(to, amount);
    }

    /// @notice Creates a wrapped token with the asset ID as CREATE2 salt; only the controller can mint it.
    function createWrapped(uint32 asset, string calldata name, string calldata symbol, uint8 decimals)
        external
        onlyController
        returns (address)
    {
        WrappedToken t = new WrappedToken{salt: bytes32(uint256(asset))}(name, symbol, decimals);
        t.setMinter(msg.sender);
        return address(t);
    }

    /// @dev Used by BridgeMinter's migration.
    function setController(address next) external onlyController {
        if (next.code.length == 0) revert BadController();
        emit ControllerChanged(controller, next);
        controller = next;
    }
}

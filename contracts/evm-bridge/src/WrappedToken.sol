// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {ERC20Permit} from "@openzeppelin/contracts/token/ERC20/extensions/ERC20Permit.sol";

/// @title wSTEEM / wSBD: a standard ERC-20 (18 decimals) that only the bridge can mint or burn.
contract WrappedToken is ERC20, ERC20Permit {
    address public minter;

    event MinterChanged(address indexed from, address indexed to);

    error OnlyMinter();
    error BadMinter();

    modifier onlyMinter() {
        if (msg.sender != minter) revert OnlyMinter();
        _;
    }

    constructor(string memory name_, string memory symbol_) ERC20(name_, symbol_) ERC20Permit(name_) {
        minter = msg.sender;
        emit MinterChanged(address(0), msg.sender);
    }

    function mint(address to, uint256 amount) external onlyMinter {
        _mint(to, amount);
    }

    /// @dev The minter only ever passes its own caller as `from` (BridgeMinter.returnTokens).
    function burn(address from, uint256 amount) external onlyMinter {
        _burn(from, amount);
    }

    /// @dev Used once, by BridgeMinter's migration.
    function setMinter(address next) external onlyMinter {
        if (next.code.length == 0) revert BadMinter();
        emit MinterChanged(minter, next);
        minter = next;
    }
}

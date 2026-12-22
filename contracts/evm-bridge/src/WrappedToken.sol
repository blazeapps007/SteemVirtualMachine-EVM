// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {ERC20Permit} from "@openzeppelin/contracts/token/ERC20/extensions/ERC20Permit.sol";

/// @title A bridged token away from its home chain: wSTEEM, wSBD and wSHERPA on BNB Chain. A standard ERC-20
/// with the original's decimals, which only the bridge can mint or burn.
contract WrappedToken is ERC20, ERC20Permit {
    address public minter;
    uint8 internal immutable _decimals;

    event MinterChanged(address indexed from, address indexed to);

    error OnlyMinter();
    error BadMinter();

    modifier onlyMinter() {
        if (msg.sender != minter) revert OnlyMinter();
        _;
    }

    /// @param name_ The original's name and symbol; the wrapped ones follow from them.
    constructor(string memory name_, string memory symbol_, uint8 decimals_)
        ERC20(string.concat("Wrapped ", name_), string.concat("w", symbol_))
        ERC20Permit(string.concat("Wrapped ", name_))
    {
        _decimals = decimals_;
        minter = msg.sender;
        emit MinterChanged(address(0), msg.sender);
    }

    function decimals() public view override returns (uint8) {
        return _decimals;
    }

    function mint(address to, uint256 amount) external onlyMinter {
        _mint(to, amount);
    }

    /// @dev The bridge only ever passes its own caller as `from`.
    function burn(address from, uint256 amount) external onlyMinter {
        _burn(from, amount);
    }

    /// @dev Used once by the contract that created the token, and by BridgeMinter's migration.
    function setMinter(address next) external onlyMinter {
        if (next == address(0)) revert BadMinter();
        emit MinterChanged(minter, next);
        minter = next;
    }
}

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

/// @title The shared list of BNB RPC addresses every oracle reads, grouped by provider.
/// Created by the hub, which alone can switch an entry on or off (a 75% vote). Holds no funds.
contract SvmBridgeRpcs {
    uint256 public constant MIN_PROVIDERS = 3;

    struct Rpc {
        string provider;
        string url;
        bool active;
    }

    address public immutable hub;
    bytes32[] internal _ids;
    mapping(bytes32 id => Rpc) internal _rpcs;

    error OnlyHub();
    error BadRpc();

    modifier onlyHub() {
        if (msg.sender != hub) revert OnlyHub();
        _;
    }

    constructor(Rpc[] memory initial) {
        hub = msg.sender;
        for (uint256 i; i < initial.length; ++i) {
            _rpcs[_store(initial[i].provider, initial[i].url)].active = true;
        }
        if (providersWithout(0) < MIN_PROVIDERS) revert BadRpc();
    }

    /// @notice Records an address so validators can vote on its id. Oracles ignore it until they do.
    function describe(string calldata provider, string calldata url) external onlyHub returns (bytes32) {
        return _store(provider, url);
    }

    function setActive(bytes32 id, bool active) external onlyHub {
        if (!canSet(id, active)) revert BadRpc();
        _rpcs[id].active = active;
    }

    /// @notice Whether the change is possible: the entry exists, isn't already in that state, and at least
    /// three different providers remain.
    function canSet(bytes32 id, bool active) public view returns (bool) {
        Rpc storage r = _rpcs[id];
        if (bytes(r.url).length == 0 || r.active == active) return false;
        return active || providersWithout(id) >= MIN_PROVIDERS;
    }

    function list() external view returns (Rpc[] memory out) {
        out = new Rpc[](_ids.length);
        for (uint256 i; i < out.length; ++i) {
            out[i] = _rpcs[_ids[i]];
        }
    }

    /// @notice Number of different active providers, leaving out one entry.
    function providersWithout(bytes32 id) public view returns (uint256 count) {
        uint256 n = _ids.length;
        bytes32[] memory seen = new bytes32[](n);
        for (uint256 i; i < n; ++i) {
            if (_ids[i] == id || !_rpcs[_ids[i]].active) continue;
            bytes32 p = keccak256(bytes(_rpcs[_ids[i]].provider));
            bool found;
            for (uint256 k; k < count && !found; ++k) {
                found = seen[k] == p;
            }
            if (!found) seen[count++] = p;
        }
    }

    function _store(string memory provider, string memory url) private returns (bytes32 id) {
        bytes memory u = bytes(url);
        if (bytes(provider).length == 0 || bytes(provider).length > 32 || u.length < 12 || u.length > 128) {
            revert BadRpc();
        }
        if (bytes8(u) != "https://") revert BadRpc();
        id = keccak256(abi.encode(provider, url));
        if (bytes(_rpcs[id].url).length == 0) {
            _rpcs[id] = Rpc(provider, url, false);
            _ids.push(id);
        }
    }
}

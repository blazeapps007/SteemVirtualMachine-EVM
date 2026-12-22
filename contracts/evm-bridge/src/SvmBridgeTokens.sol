// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {IERC20Metadata} from "@openzeppelin/contracts/token/ERC20/extensions/IERC20Metadata.sol";
import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {SvmBridgeCustody} from "./SvmBridgeCustody.sol";
import {WrappedToken} from "./WrappedToken.sol";

interface IHubSets {
    function sets() external view returns (IActiveWeight);
}

interface IActiveWeight {
    function activeWeight(address signer) external view returns (bytes32, uint16);
}

/// @title The tokens the bridge accepts. A token is its home chain's ID and its address there.
///
/// On its home chain a token is locked; on the other chain the same amount exists as a wrapped token. Every
/// token has one ID, the same on both chains, and transfers carry only that ID. Validators add a token by
/// vote: one of them describes it here, 75% sign its hash, a relayer carries it to BNB, and it's listed here
/// once that is confirmed. Holds no funds.
contract SvmBridgeTokens {
    struct Row {
        BridgeTypes.Token info; // as voted on; cap, daily limit and minimum are the first values
        address svmToken; // zero = STEEM itself
        address remoteToken;
        uint256 minAmount;
        bool listed;
        bool open; // closed: no more transfers away from the home chain. The way back always works
    }

    struct Listed {
        uint32 asset;
        Row row;
    }

    address public immutable hub;
    SvmBridgeCustody public immutable custody;
    uint64 public immutable remoteChainId;
    address public immutable remoteVault; // creates the wrapped tokens on BNB

    Row[] internal _rows; // the asset ID is the position
    uint32[] internal _listed;
    mapping(bytes32 pair => bool) internal _pairs; // home chain and address of every listed token
    mapping(address => bool) internal _isRemoteToken;
    mapping(address => bool) internal _isWrapped; // wrapped tokens on SteemVM

    event TokenDescribed(uint32 indexed asset, uint64 indexed chainId, address indexed token, bytes32 hash);
    event TokenListed(uint32 indexed asset, address svmToken, address remoteToken);
    event TokenOpen(uint32 indexed asset, bool open);
    event MinAmountSet(uint32 indexed asset, uint256 value);

    error OnlyHub();
    error NotValidator();
    error BadToken();
    error BadAmount();
    error BadRecipient();
    error Closed();

    modifier onlyHub() {
        if (msg.sender != hub) revert OnlyHub();
        _;
    }

    /// @param minter The BNB contract, which starts with the same `first` tokens under the same IDs.
    constructor(
        address hub_,
        SvmBridgeCustody custody_,
        uint64 remoteChainId_,
        address minter,
        BridgeTypes.Token[] memory first
    ) {
        hub = hub_;
        custody = custody_;
        remoteChainId = remoteChainId_;
        // The vault is the first contract the first BridgeMinter creates, and stays when that is replaced.
        remoteVault = address(uint160(uint256(keccak256(abi.encodePacked(hex"d694", minter, hex"01")))));
        for (uint32 i; i < first.length; ++i) {
            BridgeTypes.Token memory t = first[i];
            // Custody was deployed with these already; only tokens from this chain can be there from the start.
            if (
                t.chainId != block.chainid || custody_.tokenOf(i) != t.token || custody_.capOf(i) != t.cap
                    || custody_.dailyLimitOf(i) != t.dailyLimit
            ) revert BadToken();
            _describe(t);
            _list(i);
        }
    }

    // ------------------------------------------------------------- validators

    /// @notice Records a token so validators can vote on it, and gives it an ID. Nothing accepts it until
    /// they do. For a token from this chain, the contract must exist and have these decimals.
    function describe(BridgeTypes.Token calldata t) external returns (uint32 asset) {
        (, uint16 weight) = IHubSets(hub).sets().activeWeight(msg.sender);
        if (weight == 0) revert NotValidator();
        if (t.token == address(0) || _pairs[_pair(t)] || (t.chainId == block.chainid && _isWrapped[t.token])) {
            revert BadToken();
        }
        if (t.chainId == remoteChainId && _isRemoteToken[t.token]) revert BadToken();
        return _describe(t);
    }

    // -------------------------------------------------------------------- hub

    /// @notice Lists a token that BNB now accepts. Creates the wrapped token if its home is BNB.
    function list(uint32 asset)
        external
        onlyHub
        returns (address svmToken, bool home, uint256 cap, uint256 dailyLimit)
    {
        (svmToken, home) = _list(asset);
        (cap, dailyLimit) = (_rows[asset].info.cap, _rows[asset].info.dailyLimit);
    }

    function setOpen(uint32 asset, bool open) external onlyHub {
        _rows[asset].open = open;
        emit TokenOpen(asset, open);
    }

    function setMinAmount(uint32 asset, uint256 value) external onlyHub {
        _rows[asset].minAmount = value;
        emit MinAmountSet(asset, value);
    }

    // ------------------------------------------------------------------ reads

    /// @notice Reverts unless `amount` of the asset may leave SteemVM for `to`.
    function checkOut(uint32 asset, address to, uint256 amount, address minter) external view {
        if (!isListed(asset)) revert BadToken();
        Row storage r = _rows[asset];
        if (!r.open && r.info.chainId == block.chainid) revert Closed();
        if (amount == 0 || amount < r.minAmount || amount > custody.dailyLimitOf(asset)) revert BadAmount();
        if (to == address(0) || to == minter || to == remoteVault || _isRemoteToken[to]) revert BadRecipient();
    }

    function isListed(uint256 asset) public view returns (bool) {
        return asset < _rows.length && _rows[asset].listed;
    }

    /// @notice Whether a vote can list this description.
    function canList(uint256 asset, bytes32 hash) external view returns (bool) {
        if (asset >= _rows.length || _rows[asset].listed) return false;
        BridgeTypes.Token memory t = _rows[asset].info;
        return !_pairs[_pair(t)] && BridgeTypes.tokenHash(t) == hash;
    }

    function isOpen(uint32 asset) external view returns (bool) {
        return _rows[asset].open;
    }

    /// @notice Number of tokens described, listed or not. IDs run from 0 to one less.
    function count() external view returns (uint256) {
        return _rows.length;
    }

    function token(uint32 asset) external view returns (Row memory) {
        return _rows[asset];
    }

    /// @notice Every listed token, closed ones too.
    function listed() external view returns (Listed[] memory out) {
        out = new Listed[](_listed.length);
        for (uint256 i; i < out.length; ++i) {
            out[i] = Listed(_listed[i], _rows[_listed[i]]);
        }
    }

    /// @notice Where BNB puts the wrapped token of an asset: CREATE2 with the asset ID as salt.
    function wrappedAt(uint32 asset) public view returns (address) {
        BridgeTypes.Token storage t = _rows[asset].info;
        bytes32 code =
            keccak256(abi.encodePacked(type(WrappedToken).creationCode, abi.encode(t.name, t.symbol, t.decimals)));
        return address(uint160(uint256(keccak256(abi.encodePacked(hex"ff", remoteVault, uint256(asset), code)))));
    }

    // --------------------------------------------------------------- internal

    function _pair(BridgeTypes.Token memory t) private pure returns (bytes32) {
        return keccak256(abi.encode(t.chainId, t.token));
    }

    function _describe(BridgeTypes.Token memory t) private returns (uint32 asset) {
        uint256 n = bytes(t.name).length;
        uint256 s = bytes(t.symbol).length;
        if (n == 0 || n > 64 || s == 0 || s > 16 || t.decimals > 18 || t.dailyLimit > t.cap) revert BadToken();
        if (t.cap > type(uint128).max || t.minAmount > t.dailyLimit) revert BadToken();
        if (t.chainId == block.chainid) {
            if (t.token != address(0) && IERC20Metadata(t.token).decimals() != t.decimals) revert BadToken();
        } else if (t.chainId != remoteChainId) {
            revert BadToken();
        }
        asset = uint32(_rows.length);
        Row storage r = _rows.push();
        r.info = t;
        emit TokenDescribed(asset, t.chainId, t.token, BridgeTypes.tokenHash(t));
    }

    function _list(uint32 asset) private returns (address svmToken, bool home) {
        Row storage r = _rows[asset];
        BridgeTypes.Token memory t = r.info;
        bytes32 pair = _pair(t);
        if (r.listed || _pairs[pair]) revert BadToken();
        _pairs[pair] = true;
        home = t.chainId == block.chainid;
        if (home) {
            svmToken = t.token;
            r.remoteToken = wrappedAt(asset);
        } else {
            WrappedToken w = new WrappedToken(t.name, t.symbol, t.decimals);
            w.setMinter(address(custody));
            svmToken = address(w);
            _isWrapped[svmToken] = true;
            r.remoteToken = t.token;
        }
        r.svmToken = svmToken;
        r.minAmount = t.minAmount;
        r.listed = r.open = true;
        _isRemoteToken[r.remoteToken] = true;
        _listed.push(asset);
        emit TokenListed(asset, svmToken, r.remoteToken);
    }
}

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {RollingNet} from "./lib/RollingNet.sol";
import {IERC20Metadata} from "@openzeppelin/contracts/token/ERC20/extensions/IERC20Metadata.sol";
import {ReentrancyGuard} from "@openzeppelin/contracts/utils/ReentrancyGuard.sol";
import {WrappedToken} from "./WrappedToken.sol";
import {BridgeVault} from "./BridgeVault.sol";

/// @title The BNB side of the bridge. Mints wrapped tokens (wSTEEM, wSBD, wSHERPA, …) against validator
/// signatures and burns them on the way back. Tokens whose home is BNB Chain are locked in its vault and
/// released instead. It holds no funds itself, has no owner and can't be upgraded.
///
/// The public can only call `returnTokens` and `depositTokens`. Every other write needs a caller on the relayer list AND the
/// validators' signatures (`applySetting` finishes something they already signed).
contract BridgeMinter is ReentrancyGuard {
    using RollingNet for RollingNet.Window;

    struct Asset {
        address token; // the contract on this chain; zero = not listed
        bool home; // this chain is its home: locked and released, not minted
        bool open; // closed: no more deposits of a token from here. Everything else goes on
        address svmToken; // for tokens from SteemVM, the address there
        uint256 cap; // most that can exist here, or be locked
        uint256 dailyLimit; // most paid out, net of what comes in, per rolling 24 h; also the most per transfer
        uint256 minAmount;
    }

    struct AssetState {
        uint32 asset;
        address token;
        uint256 amount; // supply of a wrapped token, or what's locked of a token from here
    }

    struct Delivery {
        uint256 id;
        uint32 asset;
        address to;
        address relayer;
        uint64 blockNumber;
        uint256 amount;
    }

    struct Return {
        uint32 asset;
        address sender;
        address to;
        uint64 blockNumber;
        uint256 amount;
    }

    struct Carried {
        address relayer;
        uint64 blockNumber;
        bytes32 actionHash;
    }

    struct Queued {
        uint8 kind;
        address target;
        uint64 queuedAt;
        uint64 readyAt; // 0 = nothing waiting
        uint256 value;
    }

    struct ActionView {
        uint256 nonce;
        address relayer; // zero = not carried yet
        uint64 blockNumber;
        bytes32 actionHash;
    }

    /// @dev Everything an oracle needs, from one block and in one request.
    struct Snapshot {
        uint64 setNonce;
        uint64 setBlock;
        address setCarrier;
        bytes32 setHash;
        bool paused;
        address migratedTo;
        address previous;
        AssetState[] assets;
        Return[] returned;
        Delivery[] deliveries;
        ActionView[] actions;
    }

    uint256 internal constant MAX_NONCE_JUMP = 256;

    BridgeVault public immutable vault;
    address public immutable previous; // the minter this one replaced, or zero
    address public immutable svmHub;
    address public immutable svmCustody;
    uint64 public immutable svmChainId;
    uint256 public immutable raiseDelay;
    uint256 public immutable unpauseDelay;
    uint256 public immutable migrateDelay;
    bytes32 public immutable domainSeparator;

    // The validator set, stored as a hash; callers pass the full set.
    uint64 public setNonce;
    uint64 public setBlock;
    address public setCarrier;
    bytes32 public setHash;

    bool public paused;
    uint64 public pausedAt;
    address public migratedTo;
    address[] internal _relayers;
    mapping(address => uint256 indexPlusOne) internal _relayerIndex;

    uint32[] internal _assetIds;
    mapping(uint32 asset => Asset) public assets;
    mapping(address token => bool) internal _known; // every listed token's address on this chain
    mapping(address token => bool) internal _knownSvm; // and on SteemVM, for tokens from there
    mapping(uint32 asset => RollingNet.Window) internal _net; // minted minus returned
    mapping(uint256 id => uint256 indexPlusOne) internal _deliveryIndex;
    Delivery[] internal _deliveries;
    Return[] internal _returns; // return number n is element n - 1
    mapping(uint256 nonce => Carried) public carried;
    mapping(uint256 nonce => Queued) public queued;
    mapping(bytes32 group => uint256) public lastNonce;
    uint256 public highestNonce;

    event Delivered(uint256 indexed id, uint32 indexed asset, address indexed to, uint256 amount, address relayer);
    event Returned(uint256 indexed number, uint32 indexed asset, address indexed sender, address to, uint256 amount);
    event ValidatorSetUpdated(uint64 indexed nonce, bytes32 setHash, address relayer);
    event ActionCarried(uint256 indexed nonce, uint8 indexed kind, address target, uint256 value, address relayer);
    event SettingApplied(uint256 indexed nonce, uint8 indexed kind, address target, uint256 value);
    event TokenAdded(uint32 indexed asset, address indexed token, bool home, string symbol);
    event RelayerAdded(address indexed relayer);
    event RelayerRemoved(address indexed relayer);
    event Paused(uint256 indexed nonce);
    event Unpaused(uint256 indexed nonce);

    error OnlyRelayer();
    error AlreadyDelivered();
    error IsPaused();
    error NotPaused();
    error WrongSet();
    error BadSet();
    error BadSignatureOrder();
    error NotEnoughWeight(uint256 have, uint256 need);
    error StaleNonce();
    error BadKind();
    error BadAsset();
    error Closed();
    error OnlyPrevious();
    error BadAmount();
    error BadRecipient();
    error BadTarget();
    error CapExceeded();
    error DailyLimitExceeded();
    error NotReady();
    error Migrated();

    modifier onlyRelayer() {
        if (!isRelayer(msg.sender)) revert OnlyRelayer();
        _;
    }

    /// @param first The tokens listed from the start, with the IDs 0, 1, …. Empty when replacing `previous_`:
    /// this contract then takes over the tokens, vault, validator set and relayers when the migration ends.
    constructor(
        BridgeTypes.ValidatorSet memory set,
        address svmHub_,
        address svmCustody_,
        uint64 svmChainId_,
        address previous_,
        BridgeTypes.Token[] memory first,
        uint256[3] memory delays // raise, unpause, migrate
    ) {
        // The vault comes first, so its address follows from this contract's.
        vault = previous_ == address(0) ? new BridgeVault() : BridgeMinter(previous_).vault();
        svmHub = svmHub_;
        svmCustody = svmCustody_;
        svmChainId = svmChainId_;
        previous = previous_;
        (raiseDelay, unpauseDelay, migrateDelay) = (delays[0], delays[1], delays[2]);
        domainSeparator = BridgeTypes.minterDomain(block.chainid, address(this));
        if (previous_ != address(0)) {
            if (first.length != 0 || set.signers.length != 0) revert BadTarget();
            return;
        }
        _checkSet(set);
        setNonce = set.nonce;
        setBlock = uint64(block.number);
        setHash = BridgeTypes.setHash(set);
        for (uint32 i; i < first.length; ++i) {
            _addToken(i, first[i]);
        }
        emit ValidatorSetUpdated(set.nonce, setHash, address(0));
    }

    /// @notice The last step of a migration, called by the contract this one replaces. Takes over its list of
    /// tokens with their limits, the current validator set and the relayers. Transfers already delivered stay
    /// known through `previous`.
    function adopt() external {
        if (msg.sender != previous) revert OnlyPrevious();
        BridgeMinter p = BridgeMinter(previous);
        (setNonce, setBlock, setCarrier, setHash) = (p.setNonce(), uint64(block.number), p.setCarrier(), p.setHash());
        highestNonce = p.highestNonce();
        address[] memory r = p.relayers();
        for (uint256 i; i < r.length; ++i) {
            _addRelayer(r[i]);
        }
        uint32[] memory ids = p.assetIds();
        for (uint256 i; i < ids.length; ++i) {
            _store(ids[i], p.assetInfo(ids[i]));
        }
        emit ValidatorSetUpdated(setNonce, setHash, setCarrier);
    }

    // ------------------------------------------------------------------ users

    /// @notice Burns the caller's own wrapped tokens. The validators then release the same amount to
    /// `svmRecipient` on SteemVM; there is nothing to claim.
    function returnTokens(uint32 asset, uint256 amount, address svmRecipient)
        external
        nonReentrant
        returns (uint256 number)
    {
        Asset storage a = _asset(asset);
        if (a.home) revert BadAsset();
        number = _toSvm(asset, a, amount, svmRecipient);
        WrappedToken(a.token).burn(msg.sender, amount);
    }

    /// @notice Locks a token whose home is this chain, such as USDT once it's listed. The caller first approves
    /// the vault. The validators then mint the wrapped token to `svmRecipient` on SteemVM.
    function depositTokens(uint32 asset, uint256 amount, address svmRecipient)
        external
        nonReentrant
        returns (uint256 number)
    {
        Asset storage a = _asset(asset);
        if (!a.home) revert BadAsset();
        if (!a.open) revert Closed();
        if (vault.locked(a.token) + amount > a.cap) revert CapExceeded();
        number = _toSvm(asset, a, amount, svmRecipient);
        vault.lock(a.token, msg.sender, amount);
    }

    // --------------------------------------------------------------- relayers

    /// @notice Mints a signed withdrawal, or releases it if the token's home is this chain. The delivered check comes first, so a second relayer wastes
    /// little gas.
    function deliver(
        uint256 id,
        uint32 asset,
        address to,
        uint256 amount,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer nonReentrant {
        if (delivered(id)) revert AlreadyDelivered();
        if (paused) revert IsPaused();
        _verify(BridgeTypes.hashDeliver(id, asset, to, amount), set, sigs, BridgeTypes.THRESHOLD);
        Asset storage a = _asset(asset);
        if (!a.home && WrappedToken(a.token).totalSupply() + amount > a.cap) revert CapExceeded();
        _net[asset].add(int256(amount));
        if (_net[asset].sum() > int256(a.dailyLimit)) revert DailyLimitExceeded();
        _deliveries.push(Delivery(id, asset, to, msg.sender, uint64(block.number), amount));
        _deliveryIndex[id] = _deliveries.length;
        if (a.home) vault.release(a.token, to, amount);
        else WrappedToken(a.token).mint(to, amount);
        emit Delivered(id, asset, to, amount, msg.sender);
    }

    /// @notice Replaces the validator set. Signed by the current one.
    function updateValidatorSet(
        BridgeTypes.ValidatorSet calldata next,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        if (paused) revert IsPaused();
        if (next.nonce != setNonce + 1) revert StaleNonce();
        _checkSet(next);
        _verify(BridgeTypes.hashSetStruct(next), set, sigs, BridgeTypes.THRESHOLD);
        setNonce = next.nonce;
        setBlock = uint64(block.number);
        setCarrier = msg.sender;
        setHash = BridgeTypes.setHash(next);
        emit ValidatorSetUpdated(next.nonce, setHash, msg.sender);
    }

    /// @notice Lists a token under a new ID, with its limits. Creates the wrapped token if its home is SteemVM.
    function addToken(
        uint256 nonce,
        uint32 asset,
        BridgeTypes.Token calldata token,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer nonReentrant {
        if (paused) revert IsPaused();
        _action(
            nonce,
            BridgeTypes.ADD_TOKEN,
            BridgeTypes.assetTarget(asset),
            uint256(BridgeTypes.tokenHash(token)),
            set,
            sigs,
            BridgeTypes.THRESHOLD
        );
        _addToken(asset, token);
    }

    /// @notice Changes a cap, daily limit or minimum, or closes and reopens a token. Raising a cap or limit
    /// waits `raiseDelay`; everything else applies at once.
    function queueSetting(
        uint256 nonce,
        uint8 kind,
        address target,
        uint256 value,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        if (kind != BridgeTypes.SET_TOKEN_OPEN && (kind < BridgeTypes.SET_CAP || kind > BridgeTypes.SET_MIN_AMOUNT)) {
            revert BadKind();
        }
        if (uint160(target) > type(uint32).max) revert BadAsset();
        Asset storage a = _asset(uint32(uint160(target)));
        _action(nonce, kind, target, value, set, sigs, BridgeTypes.THRESHOLD);
        bool raise = (kind == BridgeTypes.SET_CAP && value > a.cap)
            || (kind == BridgeTypes.SET_DAILY_LIMIT && value > a.dailyLimit);
        if (raise) {
            queued[nonce] =
                Queued(kind, target, uint64(block.timestamp), uint64(block.timestamp + raiseDelay), value);
        } else {
            _applySetting(nonce, kind, target, value);
        }
    }

    /// @notice Starts moving the tokens to a new minter. Works while paused, so a faulty contract can
    /// always be replaced. `applySetting` finishes it after `migrateDelay`.
    function migrate(
        uint256 nonce,
        address newMinter,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        if (newMinter.code.length == 0 || newMinter == address(this)) revert BadTarget();
        _action(nonce, BridgeTypes.MIGRATE, newMinter, 0, set, sigs, BridgeTypes.THRESHOLD);
        queued[nonce] = Queued(
            BridgeTypes.MIGRATE, newMinter, uint64(block.timestamp), uint64(block.timestamp + migrateDelay), 0
        );
    }

    /// @notice Applies a queued raise or migration once its wait is over. A pause cancels waiting raises;
    /// a newer signed value for the same setting replaces an older one.
    function applySetting(uint256 nonce) external onlyRelayer {
        Queued memory q = queued[nonce];
        if (q.readyAt == 0 || block.timestamp < q.readyAt) revert NotReady();
        if (lastNonce[_group(q.kind, q.target)] != nonce) revert StaleNonce();
        delete queued[nonce];
        if (q.kind == BridgeTypes.MIGRATE) {
            migratedTo = q.target;
            for (uint256 i; i < _assetIds.length; ++i) {
                Asset storage a = assets[_assetIds[i]];
                if (!a.home) WrappedToken(a.token).setMinter(q.target);
            }
            vault.setController(q.target);
            BridgeMinter(q.target).adopt(); // refuses unless it was made to replace this contract
        } else if (paused || pausedAt >= q.queuedAt) {
            revert IsPaused();
        } else {
            _applySetting(nonce, q.kind, q.target, q.value);
            return;
        }
        emit SettingApplied(nonce, q.kind, q.target, q.value);
    }

    /// @notice Lists a relayer. The relayer may carry its own approval, so an empty list can be refilled.
    function addRelayer(
        uint256 nonce,
        address relayer,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external {
        if (!isRelayer(msg.sender) && msg.sender != relayer) revert OnlyRelayer();
        _action(nonce, BridgeTypes.ADD_RELAYER, relayer, 0, set, sigs, BridgeTypes.THRESHOLD);
        _addRelayer(relayer);
    }

    function removeRelayer(
        uint256 nonce,
        address relayer,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        _action(nonce, BridgeTypes.REMOVE_RELAYER, relayer, 0, set, sigs, BridgeTypes.THRESHOLD);
        uint256 at = _relayerIndex[relayer];
        if (at != 0) {
            address last = _relayers[_relayers.length - 1];
            _relayers[at - 1] = last;
            _relayerIndex[last] = at;
            _relayers.pop();
            delete _relayerIndex[relayer];
            emit RelayerRemoved(relayer);
        }
    }

    /// @notice 67% of the weight stops the bridge at once. Pausing again restarts the unpause wait.
    function pause(uint256 nonce, BridgeTypes.ValidatorSet calldata set, BridgeTypes.Sig[] calldata sigs)
        external
        onlyRelayer
    {
        _action(nonce, BridgeTypes.PAUSE, address(0), 0, set, sigs, BridgeTypes.PAUSE_THRESHOLD);
        paused = true;
        pausedAt = uint64(block.timestamp);
        emit Paused(nonce);
    }

    /// @notice 75% after `unpauseDelay`, or 90% at once.
    function unpause(uint256 nonce, BridgeTypes.ValidatorSet calldata set, BridgeTypes.Sig[] calldata sigs)
        external
        onlyRelayer
    {
        if (!paused) revert NotPaused();
        _action(
            nonce,
            BridgeTypes.UNPAUSE,
            address(0),
            0,
            set,
            sigs,
            block.timestamp >= pausedAt + unpauseDelay
                ? BridgeTypes.THRESHOLD
                : BridgeTypes.FAST_UNPAUSE_THRESHOLD
        );
        paused = false;
        emit Unpaused(nonce);
    }

    // ------------------------------------------------------------------ reads

    function tokenOf(uint32 asset) external view returns (address) {
        return _asset(asset).token;
    }

    function assetIds() external view returns (uint32[] memory) {
        return _assetIds;
    }

    function assetInfo(uint32 asset) external view returns (Asset memory) {
        return assets[asset];
    }

    function isRelayer(address a) public view returns (bool) {
        return _relayerIndex[a] != 0;
    }

    function relayers() external view returns (address[] memory) {
        return _relayers;
    }

    function relayerCount() external view returns (uint256) {
        return _relayers.length;
    }

    /// @notice True if this minter, or one it replaced, already delivered the withdrawal.
    function delivered(uint256 id) public view returns (bool) {
        return _deliveryIndex[id] != 0 || (previous != address(0) && BridgeMinter(previous).delivered(id));
    }

    function deliveryCount() external view returns (uint256) {
        return _deliveries.length;
    }

    function returnCount() external view returns (uint256) {
        return _returns.length;
    }

    /// @notice Deliveries in the order they happened, from position `start` (0-based).
    function deliveriesFrom(uint256 start, uint256 max) public view returns (Delivery[] memory out) {
        out = new Delivery[](_span(start, max, _deliveries.length));
        for (uint256 i; i < out.length; ++i) {
            out[i] = _deliveries[start + i];
        }
    }

    /// @notice Return numbers `first`, `first` + 1, … (numbers start at 1).
    function returnsFrom(uint256 first, uint256 max) public view returns (Return[] memory out) {
        if (first == 0) first = 1;
        out = new Return[](_span(first - 1, max, _returns.length));
        for (uint256 i; i < out.length; ++i) {
            out[i] = _returns[first - 1 + i];
        }
    }

    /// @notice The state oracles follow: returns from number `firstReturn`, deliveries from position
    /// `firstDelivery`, at most `max` of each, and what was carried for the action `nonces`.
    function snapshot(uint256 firstReturn, uint256 firstDelivery, uint256 max, uint256[] calldata nonces)
        external
        view
        returns (Snapshot memory s)
    {
        s.setNonce = setNonce;
        s.setBlock = setBlock;
        s.setCarrier = setCarrier;
        s.setHash = setHash;
        s.paused = paused;
        s.migratedTo = migratedTo;
        s.previous = previous;
        s.assets = new AssetState[](_assetIds.length);
        for (uint256 i; i < s.assets.length; ++i) {
            uint32 id = _assetIds[i];
            address token = assets[id].token;
            s.assets[i] =
                AssetState(id, token, assets[id].home ? vault.locked(token) : WrappedToken(token).totalSupply());
        }
        s.returned = returnsFrom(firstReturn, max);
        s.deliveries = deliveriesFrom(firstDelivery, max);
        s.actions = new ActionView[](nonces.length);
        for (uint256 i; i < nonces.length; ++i) {
            Carried storage c = carried[nonces[i]];
            s.actions[i] = ActionView(nonces[i], c.relayer, c.blockNumber, c.actionHash);
        }
    }

    function netMinted(uint32 asset) external view returns (int256) {
        return _net[asset].sum();
    }

    // --------------------------------------------------------------- internal

    function _span(uint256 start, uint256 max, uint256 length) private pure returns (uint256) {
        if (start >= length) return 0;
        return length - start < max ? length - start : max;
    }

    function _asset(uint32 asset) private view returns (Asset storage a) {
        a = assets[asset];
        if (a.token == address(0)) revert BadAsset();
    }

    /// @dev Records a transfer to SteemVM. The caller then burns or locks the tokens.
    function _toSvm(uint32 asset, Asset storage a, uint256 amount, address svmRecipient)
        private
        returns (uint256 number)
    {
        if (paused) revert IsPaused();
        if (amount == 0 || amount < a.minAmount || amount > a.dailyLimit) revert BadAmount();
        if (
            svmRecipient == address(0) || svmRecipient == svmHub || svmRecipient == svmCustody
                || svmRecipient == address(this) || svmRecipient == a.token || svmRecipient == a.svmToken
        ) revert BadRecipient();
        _returns.push(Return(asset, msg.sender, svmRecipient, uint64(block.number), amount));
        number = _returns.length;
        _net[asset].add(-int256(amount));
        emit Returned(number, asset, msg.sender, svmRecipient, amount);
    }

    function _addToken(uint32 asset, BridgeTypes.Token memory t) private {
        if (assets[asset].token != address(0)) revert BadAsset();
        bool home = t.chainId == block.chainid;
        address token = t.token;
        if (home) {
            if (token.code.length == 0 || IERC20Metadata(token).decimals() != t.decimals) revert BadAsset();
        } else {
            if (t.chainId != svmChainId) revert BadAsset();
            token = vault.createWrapped(asset, t.name, t.symbol, t.decimals);
        }
        _store(
            asset, Asset(token, home, true, home ? address(0) : t.token, t.cap, t.dailyLimit, t.minAmount)
        );
        emit TokenAdded(asset, token, home, t.symbol);
    }

    function _store(uint32 asset, Asset memory a) private {
        if (_known[a.token] || (!a.home && _knownSvm[a.svmToken])) revert BadAsset();
        _known[a.token] = true;
        if (!a.home) _knownSvm[a.svmToken] = true;
        assets[asset] = a;
        _assetIds.push(asset);
    }

    function _addRelayer(address relayer) private {
        if (relayer == address(0)) revert BadTarget();
        if (_relayerIndex[relayer] == 0) {
            _relayers.push(relayer);
            _relayerIndex[relayer] = _relayers.length;
            emit RelayerAdded(relayer);
        }
    }

    function _applySetting(uint256 nonce, uint8 kind, address target, uint256 value) private {
        Asset storage a = assets[uint32(uint160(target))];
        if (kind == BridgeTypes.SET_CAP) a.cap = value;
        else if (kind == BridgeTypes.SET_DAILY_LIMIT) a.dailyLimit = value;
        else if (kind == BridgeTypes.SET_MIN_AMOUNT) a.minAmount = value;
        else a.open = value == 1;
        emit SettingApplied(nonce, kind, target, value);
    }

    /// @dev Actions about the same thing share a group, and only a higher nonce is accepted. So an old
    /// signed action that nobody carried can't undo a newer one.
    function _group(uint8 kind, address target) private pure returns (bytes32) {
        if (kind == BridgeTypes.UNPAUSE) kind = BridgeTypes.PAUSE;
        else if (kind == BridgeTypes.REMOVE_RELAYER) kind = BridgeTypes.ADD_RELAYER;
        else if (kind == BridgeTypes.MIGRATE) target = address(0);
        return keccak256(abi.encode(kind, target));
    }

    function _action(
        uint256 nonce,
        uint8 kind,
        address target,
        uint256 value,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs,
        uint256 need
    ) private {
        if (migratedTo != address(0)) revert Migrated();
        bytes32 group = _group(kind, target);
        // The upper bound stops a signed action with a huge nonce from blocking its group for good, such as a
        // pause nobody could ever lift.
        if (nonce <= lastNonce[group] || nonce > highestNonce + MAX_NONCE_JUMP) revert StaleNonce();
        bytes32 h = BridgeTypes.hashAction(nonce, kind, target, value);
        _verify(h, set, sigs, need);
        lastNonce[group] = nonce;
        if (nonce > highestNonce) highestNonce = nonce;
        carried[nonce] = Carried(msg.sender, uint64(block.number), h);
        emit ActionCarried(nonce, kind, target, value, msg.sender);
    }

    function _verify(
        bytes32 structHash,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs,
        uint256 need
    ) private view {
        if (BridgeTypes.setHash(set) != setHash) revert WrongSet();
        bytes32 digest = BridgeTypes.digest(domainSeparator, structHash);
        uint256 weight;
        uint256 next; // indices must ascend, so nobody counts twice
        for (uint256 i; i < sigs.length && weight < need; ++i) {
            BridgeTypes.Sig calldata sig = sigs[i];
            if (sig.index < next || sig.index >= set.signers.length) revert BadSignatureOrder();
            next = uint256(sig.index) + 1;
            if (BridgeTypes.recover(digest, sig.v, sig.r, sig.s) != set.signers[sig.index]) {
                revert BridgeTypes.BadSignature();
            }
            weight += set.weights[sig.index];
        }
        if (weight < need) revert NotEnoughWeight(weight, need);
    }

    function _checkSet(BridgeTypes.ValidatorSet memory set) private pure {
        uint256 n = set.signers.length;
        if (n == 0 || n != set.weights.length) revert BadSet();
        uint256 sum;
        address prev;
        for (uint256 i; i < n; ++i) {
            if (set.signers[i] <= prev || set.weights[i] == 0) revert BadSet();
            prev = set.signers[i];
            sum += set.weights[i];
        }
        if (sum != BridgeTypes.TOTAL_WEIGHT) revert BadSet();
    }
}

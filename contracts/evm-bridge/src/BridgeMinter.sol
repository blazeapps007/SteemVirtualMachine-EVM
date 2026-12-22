// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {RollingNet} from "./lib/RollingNet.sol";
import {WrappedToken} from "./WrappedToken.sol";

interface IBridgeMinterHistory {
    function delivered(uint256 id) external view returns (bool);
}

/// @title The BNB side of the bridge. Mints wSTEEM and wSBD against validator signatures and burns them on
/// the way back. It holds no funds, has no owner and can't be upgraded.
///
/// The public can only call `returnTokens`. Every other write needs a caller on the relayer list AND the
/// validators' signatures (`applySetting` finishes something they already signed).
contract BridgeMinter {
    using RollingNet for RollingNet.Window;

    struct AssetInfo {
        uint256 cap; // most that can exist
        uint256 dailyLimit; // most minted, net of returns, per rolling 24 h; also the most per transfer
        uint256 minAmount;
    }

    struct Delivery {
        uint256 id;
        uint8 asset;
        address to;
        address relayer;
        uint64 blockNumber;
        uint256 amount;
    }

    struct Return {
        uint8 asset;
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
        uint256 supplySteem;
        uint256 supplySbd;
        Return[] returned;
        Delivery[] deliveries;
        ActionView[] actions;
    }

    uint256 internal constant MAX_NONCE_JUMP = 256;

    WrappedToken public immutable wSTEEM;
    WrappedToken public immutable wSBD;
    address public immutable previous; // the minter this one replaced, or zero
    address public immutable svmHub;
    address public immutable svmCustody;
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
    uint256 public relayerCount;
    mapping(address => bool) public isRelayer;

    mapping(uint8 asset => AssetInfo) public assets;
    mapping(uint8 asset => RollingNet.Window) internal _net; // minted minus returned
    mapping(uint256 id => uint256 indexPlusOne) internal _deliveryIndex;
    Delivery[] internal _deliveries;
    Return[] internal _returns; // return number n is element n - 1
    mapping(uint256 nonce => Carried) public carried;
    mapping(uint256 nonce => Queued) public queued;
    mapping(bytes32 group => uint256) public lastNonce;
    uint256 public highestNonce;

    event Delivered(uint256 indexed id, uint8 indexed asset, address indexed to, uint256 amount, address relayer);
    event Returned(uint256 indexed number, uint8 indexed asset, address indexed sender, address to, uint256 amount);
    event ValidatorSetUpdated(uint64 indexed nonce, bytes32 setHash, address relayer);
    event ActionCarried(uint256 indexed nonce, uint8 indexed kind, address target, uint256 value, address relayer);
    event SettingApplied(uint256 indexed nonce, uint8 indexed kind, address target, uint256 value);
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
    error BadAmount();
    error BadRecipient();
    error BadTarget();
    error CapExceeded();
    error DailyLimitExceeded();
    error NotReady();
    error Migrated();

    modifier onlyRelayer() {
        if (!isRelayer[msg.sender]) revert OnlyRelayer();
        _;
    }

    /// @param tokens Zero addresses for a first deployment, which creates both tokens; the existing tokens
    /// when replacing `previous_`.
    constructor(
        BridgeTypes.ValidatorSet memory set,
        address svmHub_,
        address svmCustody_,
        address previous_,
        address[2] memory tokens,
        AssetInfo[2] memory assets_,
        uint256[3] memory delays, // raise, unpause, migrate
        address[] memory relayers
    ) {
        _checkSet(set);
        setNonce = set.nonce;
        setBlock = uint64(block.number);
        setHash = BridgeTypes.setHash(set);
        svmHub = svmHub_;
        svmCustody = svmCustody_;
        previous = previous_;
        wSTEEM = tokens[0] == address(0) ? new WrappedToken("Wrapped STEEM", "wSTEEM") : WrappedToken(tokens[0]);
        wSBD = tokens[1] == address(0) ? new WrappedToken("Wrapped SBD", "wSBD") : WrappedToken(tokens[1]);
        assets[BridgeTypes.STEEM] = assets_[0];
        assets[BridgeTypes.SBD] = assets_[1];
        (raiseDelay, unpauseDelay, migrateDelay) = (delays[0], delays[1], delays[2]);
        domainSeparator = BridgeTypes.minterDomain(block.chainid, address(this));
        for (uint256 i; i < relayers.length; ++i) {
            _addRelayer(relayers[i]);
        }
        emit ValidatorSetUpdated(set.nonce, setHash, address(0));
    }

    // ------------------------------------------------------------------ users

    /// @notice Burns the caller's own wSTEEM or wSBD. The validators then release the same amount to
    /// `svmRecipient` on SteemVM; there is nothing to claim.
    function returnTokens(uint8 asset, uint256 amount, address svmRecipient) external returns (uint256 number) {
        if (paused) revert IsPaused();
        AssetInfo storage a = assets[asset];
        WrappedToken token = tokenOf(asset);
        if (amount == 0 || amount < a.minAmount || amount > a.dailyLimit) revert BadAmount();
        if (
            svmRecipient == address(0) || svmRecipient == svmHub || svmRecipient == svmCustody
                || svmRecipient == address(this) || svmRecipient == address(token)
        ) revert BadRecipient();
        _returns.push(Return(asset, msg.sender, svmRecipient, uint64(block.number), amount));
        number = _returns.length;
        _net[asset].add(-int256(amount));
        token.burn(msg.sender, amount);
        emit Returned(number, asset, msg.sender, svmRecipient, amount);
    }

    // --------------------------------------------------------------- relayers

    /// @notice Mints a signed withdrawal. The delivered check comes first, so a second relayer wastes
    /// little gas.
    function deliver(
        uint256 id,
        uint8 asset,
        address to,
        uint256 amount,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        if (delivered(id)) revert AlreadyDelivered();
        if (paused) revert IsPaused();
        _verify(BridgeTypes.hashDeliver(id, asset, to, amount), set, sigs, BridgeTypes.THRESHOLD);
        WrappedToken token = tokenOf(asset);
        AssetInfo storage a = assets[asset];
        if (token.totalSupply() + amount > a.cap) revert CapExceeded();
        _net[asset].add(int256(amount));
        if (_net[asset].sum() > int256(a.dailyLimit)) revert DailyLimitExceeded();
        _deliveries.push(Delivery(id, asset, to, msg.sender, uint64(block.number), amount));
        _deliveryIndex[id] = _deliveries.length;
        token.mint(to, amount);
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

    /// @notice Changes a cap, daily limit or minimum. Lowering, and any minimum, applies at once; raising
    /// a cap or limit waits `raiseDelay`.
    function queueSetting(
        uint256 nonce,
        uint8 kind,
        address target,
        uint256 value,
        BridgeTypes.ValidatorSet calldata set,
        BridgeTypes.Sig[] calldata sigs
    ) external onlyRelayer {
        if (kind != BridgeTypes.SET_CAP && kind != BridgeTypes.SET_DAILY_LIMIT && kind != BridgeTypes.SET_MIN_AMOUNT) {
            revert BadKind();
        }
        if (uint160(target) >= BridgeTypes.ASSETS) revert BadAsset();
        _action(nonce, kind, target, value, set, sigs, BridgeTypes.THRESHOLD);
        AssetInfo storage a = assets[uint8(uint160(target))];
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
            wSTEEM.setMinter(q.target);
            wSBD.setMinter(q.target);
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
        if (!isRelayer[msg.sender] && msg.sender != relayer) revert OnlyRelayer();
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
        if (isRelayer[relayer]) {
            isRelayer[relayer] = false;
            --relayerCount;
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

    function tokenOf(uint8 asset) public view returns (WrappedToken) {
        if (asset == BridgeTypes.STEEM) return wSTEEM;
        if (asset == BridgeTypes.SBD) return wSBD;
        revert BadAsset();
    }

    /// @notice True if this minter, or one it replaced, already delivered the withdrawal.
    function delivered(uint256 id) public view returns (bool) {
        return _deliveryIndex[id] != 0 || (previous != address(0) && IBridgeMinterHistory(previous).delivered(id));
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
        s.supplySteem = wSTEEM.totalSupply();
        s.supplySbd = wSBD.totalSupply();
        s.returned = returnsFrom(firstReturn, max);
        s.deliveries = deliveriesFrom(firstDelivery, max);
        s.actions = new ActionView[](nonces.length);
        for (uint256 i; i < nonces.length; ++i) {
            Carried storage c = carried[nonces[i]];
            s.actions[i] = ActionView(nonces[i], c.relayer, c.blockNumber, c.actionHash);
        }
    }

    function netMinted(uint8 asset) external view returns (int256) {
        return _net[asset].sum();
    }

    // --------------------------------------------------------------- internal

    function _span(uint256 start, uint256 max, uint256 length) private pure returns (uint256) {
        if (start >= length) return 0;
        return length - start < max ? length - start : max;
    }

    function _addRelayer(address relayer) private {
        if (relayer == address(0)) revert BadTarget();
        if (!isRelayer[relayer]) {
            isRelayer[relayer] = true;
            ++relayerCount;
            emit RelayerAdded(relayer);
        }
    }

    function _applySetting(uint256 nonce, uint8 kind, address target, uint256 value) private {
        AssetInfo storage a = assets[uint8(uint160(target))];
        if (kind == BridgeTypes.SET_CAP) a.cap = value;
        else if (kind == BridgeTypes.SET_DAILY_LIMIT) a.dailyLimit = value;
        else a.minAmount = value;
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

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {ReentrancyGuard} from "@openzeppelin/contracts/utils/ReentrancyGuard.sol";
import {BridgeTypes} from "./lib/BridgeTypes.sol";
import {SvmBridgeCustody} from "./SvmBridgeCustody.sol";
import {SvmBridgeSets} from "./SvmBridgeSets.sol";
import {SvmBridgeRpcs} from "./SvmBridgeRpcs.sol";
import {SvmBridgeTokens} from "./SvmBridgeTokens.sol";

/// @title The SteemVM side of the bridge: transfers, confirmations, signatures, votes and relayers.
/// It holds no funds (SvmBridgeCustody does), has no owner and can't be upgraded.
///
/// It creates two helpers: SvmBridgeSets (who the validators are and what they weigh) and SvmBridgeRpcs (the
/// shared BNB RPC list). SvmBridgeTokens, deployed just before it, holds the accepted tokens. Everything is
/// counted against the ACTIVE set: the one the BNB contract holds now.
contract SvmBridgeHub is ReentrancyGuard {
    // ------------------------------------------------------------------ types

    enum RelayerStatus {
        None,
        Pending, // asked to join; validators are checking it
        Listed, // confirmed on BNB: gets turns
        Leaving // on its way out: no more turns
    }

    struct Config {
        SvmBridgeCustody custody;
        address gov;
        uint64 remoteChainId;
        address minter;
        SvmBridgeTokens tokens;
        uint256 raiseDelay; // for RPC additions, reward and balance changes
        uint256 unpauseDelay;
        uint256 setInterval; // least time between validator-set updates
        uint256 jailGraceBlocks; // a jailed validator keeps its weight this long
        uint256 relayerMinBalance;
        uint256 relayReward;
    }

    struct Withdrawal {
        uint32 asset;
        address sender;
        address to;
        uint64 createdAt;
        bool delivered;
        address relayer;
        uint256 amount;
        uint256 fee;
    }

    struct ReturnFact {
        address minter;
        uint256 number;
        uint32 asset;
        address sender;
        address to;
        uint256 amount;
    }

    struct ReturnState {
        uint32 asset;
        address to;
        bool paid;
        uint64 finalizedAt;
        address finalizedBy; // its oracle pays first
        uint256 amount;
    }

    struct CarriedFact {
        uint256 number; // withdrawal id or action nonce
        address relayer;
    }

    struct Action {
        uint8 kind;
        address target;
        uint64 createdAt;
        uint64 passedAt; // when it first reached its threshold
        bool applied; // took effect on the hub
        bool carried; // confirmed on BNB
        uint256 value;
    }

    struct RelayerInfo {
        RelayerStatus status;
        address payee;
        uint256 minFee;
        uint256 owed;
        uint256 lastNonce; // latest ADD or REMOVE action confirmed for it
        uint256 openNonce; // the action in progress
    }

    struct Tally {
        bytes32 setHash; // the set `weight` was counted against
        uint16 weight;
        uint64 reachedAt; // when it first reached 7500
        address[] voters;
        mapping(address => bool) voted;
    }

    // ----------------------------------------------------------------- config

    uint256 internal constant ACTION_LIFETIME = 7 days;

    SvmBridgeCustody public immutable custody;
    SvmBridgeSets public immutable sets;
    SvmBridgeRpcs public immutable rpcs;
    SvmBridgeTokens public immutable tokens;
    address public immutable gov;
    uint64 public immutable remoteChainId;
    uint256 public immutable raiseDelay;
    uint256 public immutable unpauseDelay;
    uint256 public immutable setInterval;

    // ------------------------------------------------------------------ state

    address public minter;
    mapping(address => bool) public knownMinter; // current and past, so late returns still count
    bool public paused;
    bool public retired;
    uint64 public pausedAt;
    uint256 public relayerMinBalance;
    uint256 public relayReward;
    uint256 public rewardPool;

    mapping(uint256 id => Withdrawal) internal _withdrawals;
    mapping(address minter => mapping(uint256 number => ReturnState)) internal _returns;
    Action[] internal _actions; // nonce n is element n - 1
    mapping(bytes32 key => uint256 nonce) internal _openAction;
    mapping(bytes32 group => uint256 nonce) internal _lastApplied;

    mapping(bytes32 => Tally) internal _tally; // by signature digest or fact hash
    mapping(bytes32 digest => mapping(address signer => BridgeTypes.Sig)) internal _sigs;

    address[] internal _relayerList;
    mapping(address operator => RelayerInfo) internal _relayers;

    // ----------------------------------------------------------------- events

    event WithdrawalRequested(
        uint256 indexed id, uint32 indexed asset, address indexed sender, address to, uint256 amount, uint256 fee
    );
    event RelayFeeRaised(uint256 indexed id, uint256 fee);
    event Signed(bytes32 indexed digest, address indexed signer, uint256 weight);
    event WithdrawalReady(uint256 indexed id);
    event WithdrawalDelivered(uint256 indexed id, address indexed relayer, uint256 fee);
    event ReturnFinalized(address indexed minter, uint256 indexed number, uint32 asset, address to, uint256 amount);
    event PaidOut(address indexed minter, uint256 indexed number, uint32 asset, address indexed to, uint256 amount);
    event ActionCreated(uint256 indexed nonce, uint8 indexed kind, address target, uint256 value);
    event ActionPassed(uint256 indexed nonce);
    event ActionApplied(uint256 indexed nonce);
    event ActionCarried(uint256 indexed nonce, address indexed relayer);
    event RelayerChanged(address indexed relayer, RelayerStatus status, uint256 minFee, address payee);
    event FeesClaimed(address indexed relayer, address indexed payee, uint256 amount);
    event RewardsFunded(address indexed from, uint256 amount);
    event Paused();
    event Unpaused();
    event Retired();

    // ----------------------------------------------------------------- errors

    error NotValidator();
    error NotRelayer();
    error NotStarted();
    error AlreadyStarted();
    error IsPaused();
    error NotPaused();
    error IsRetired();
    error OnlyGov();
    error BadAmount();
    error BadAction();
    error Unknown();
    error AlreadyDone();
    error TooEarly();
    error Expired();
    error NotPassed();
    error NoChange();

    modifier live() {
        if (retired) revert IsRetired();
        if (sets.activeHash() == 0) revert NotStarted();
        _;
    }

    modifier notPaused() {
        if (paused) revert IsPaused();
        _;
    }

    constructor(Config memory c, SvmBridgeRpcs.Rpc[] memory rpcList) {
        custody = c.custody;
        sets = new SvmBridgeSets(c.jailGraceBlocks);
        rpcs = new SvmBridgeRpcs(rpcList);
        gov = c.gov;
        remoteChainId = c.remoteChainId;
        minter = c.minter;
        knownMinter[c.minter] = true;
        tokens = c.tokens;
        raiseDelay = c.raiseDelay;
        unpauseDelay = c.unpauseDelay;
        setInterval = c.setInterval;
        relayerMinBalance = c.relayerMinBalance;
        relayReward = c.relayReward;
    }

    // ------------------------------------------------------------------ users

    /// @notice Sends a listed token to `to` on BNB Chain (asset 0 = STEEM, 1 = SBD, 2 = SHERPA). For STEEM,
    /// msg.value is the amount plus the relay fee. For the others it is the fee, and the caller first
    /// approves the custody contract, except for wrapped tokens, which are burned.
    /// There is no refund: a signed withdrawal stays valid until it's delivered.
    function bridgeOut(uint32 asset, address to, uint256 amount, uint256 relayFee)
        external
        payable
        live
        notPaused
        nonReentrant
        returns (uint256 id)
    {
        tokens.checkOut(asset, to, amount, minter);
        id = custody.lock{value: msg.value}(asset, msg.sender, amount, relayFee);
        _withdrawals[id] =
            Withdrawal(asset, msg.sender, to, uint64(block.timestamp), false, address(0), amount, relayFee);
        emit WithdrawalRequested(id, asset, msg.sender, to, amount, relayFee);
    }

    function raiseRelayFee(uint256 id) external payable live notPaused nonReentrant {
        Withdrawal storage w = _withdrawals[id];
        if (w.amount == 0) revert Unknown();
        if (w.delivered) revert AlreadyDone();
        if (msg.value == 0) revert BadAmount();
        w.fee += msg.value;
        custody.addFees{value: msg.value}();
        emit RelayFeeRaised(id, w.fee);
    }

    /// @notice Pays a finalized return. The oracles send this; the recipient can too, as a backup.
    function payOut(address minter_, uint256 number) external live notPaused nonReentrant {
        ReturnState storage r = _returns[minter_][number];
        if (r.finalizedAt == 0) revert Unknown();
        if (r.paid) revert AlreadyDone();
        if (msg.sender != r.to && !_isMember(msg.sender)) revert NotValidator();
        r.paid = true;
        custody.release(r.asset, r.to, r.amount);
        emit PaidOut(minter_, number, r.asset, r.to, r.amount);
    }

    /// @notice Adds STEEM to the pool that pays relayers for carrying set updates and settings.
    function fundRewards() external payable {
        if (retired) revert IsRetired();
        rewardPool += msg.value;
        custody.addFees{value: msg.value}();
        emit RewardsFunded(msg.sender, msg.value);
    }

    /// @notice Starts the bridge with the first validator set, once validators holding 90% of the stake
    /// have registered. The set comes from live stake, so it doesn't matter which of them calls.
    function start() external {
        if (sets.activeHash() != 0) revert AlreadyStarted();
        if (retired) revert IsRetired();
        if (sets.operatorOfKey(msg.sender) == address(0)) revert NotValidator();
        sets.start();
    }

    // ------------------------------------------------------------- signatures

    /// @notice Stores the caller's signatures for withdrawals, by id.
    function signWithdrawals(uint256[] calldata ids, BridgeTypes.Sig[] calldata sigs) external live {
        if (ids.length != sigs.length || ids.length == 0) revert BadAmount();
        for (uint256 i; i < ids.length; ++i) {
            if (_withdrawals[ids[i]].amount == 0) revert Unknown();
            if (_sign(withdrawalDigest(ids[i]), sigs[i])) emit WithdrawalReady(ids[i]);
        }
    }

    /// @notice Stores the caller's signature for a pending validator set.
    function signSet(bytes32 setHash, BridgeTypes.Sig calldata sig) external live {
        if (setHash != sets.pendingHash()) revert Unknown();
        _sign(setDigest(setHash), sig);
    }

    /// @notice Signs, and so votes for, an action. If `nonce` is the next free one, this also creates it.
    /// A pause takes effect here as soon as it has 6700 weight.
    function signAction(uint256 nonce, uint8 kind, address target, uint256 value, BridgeTypes.Sig calldata sig)
        external
        live
    {
        if (!_isMember(msg.sender)) revert NotValidator();
        if (nonce == _actions.length + 1) {
            _checkNewAction(kind, target, value);
            _createAction(kind, target, value);
        }
        Action storage a = _action(nonce);
        if (a.kind != kind || a.target != target || a.value != value) revert BadAction();
        if (a.passedAt == 0 && block.timestamp > a.createdAt + ACTION_LIFETIME) revert Expired();
        bytes32 d = _actionDigest(nonce, a);
        _sign(d, sig);
        uint256 need = kind == BridgeTypes.PAUSE ? BridgeTypes.PAUSE_THRESHOLD : BridgeTypes.THRESHOLD;
        if (a.passedAt == 0 && _tally[d].weight >= need) {
            a.passedAt = uint64(block.timestamp);
            emit ActionPassed(nonce);
            if (kind == BridgeTypes.PAUSE) {
                a.applied = true;
                paused = true;
                pausedAt = uint64(block.timestamp);
                custody.cancelRaises();
                emit Paused();
            }
        }
    }

    /// @notice Puts a passed action into effect on the hub.
    function applyVote(uint256 nonce) external live {
        if (!_isMember(msg.sender) && _relayers[msg.sender].status != RelayerStatus.Listed) revert NotValidator();
        Action storage a = _action(nonce);
        if (a.applied) revert AlreadyDone();
        if (a.passedAt == 0) revert NotPassed();
        uint8 kind = a.kind;
        bytes32 group = keccak256(abi.encode(kind, a.target, kind >= BridgeTypes.ADD_RPC ? a.value : 0));
        if (nonce <= _lastApplied[group]) revert AlreadyDone();
        _lastApplied[group] = nonce;
        a.applied = true;
        uint32 asset = uint32(uint160(a.target));

        if (kind == BridgeTypes.UNPAUSE) {
            if (!paused) revert NotPaused();
            // Only votes made after the latest pause count.
            if (a.createdAt < pausedAt) revert Expired();
            if (
                block.timestamp < pausedAt + unpauseDelay
                    && _count(_tally[_actionDigest(nonce, a)], sets.activeHash()) < BridgeTypes.FAST_UNPAUSE_THRESHOLD
            ) revert TooEarly();
            paused = false;
            emit Unpaused();
        } else if (kind == BridgeTypes.SET_CAP) {
            if (paused && a.value > custody.capOf(asset)) revert IsPaused();
            custody.setCap(asset, a.value);
        } else if (kind == BridgeTypes.SET_DAILY_LIMIT) {
            if (paused && a.value > custody.dailyLimitOf(asset)) revert IsPaused();
            custody.setDailyLimit(asset, a.value);
        } else if (kind == BridgeTypes.SET_MIN_AMOUNT) {
            tokens.setMinAmount(asset, a.value);
        } else if (kind == BridgeTypes.SET_TOKEN_OPEN) {
            tokens.setOpen(asset, a.value == 1);
        } else if (kind == BridgeTypes.REMOVE_RPC) {
            rpcs.setActive(bytes32(a.value), false);
        } else {
            if (block.timestamp < a.passedAt + raiseDelay) revert TooEarly();
            if (kind == BridgeTypes.ADD_RPC) rpcs.setActive(bytes32(a.value), true);
            else if (kind == BridgeTypes.SET_RELAYER_MIN_BALANCE) relayerMinBalance = a.value;
            else if (kind == BridgeTypes.SET_RELAY_REWARD) relayReward = a.value;
            else revert BadAction(); // the rest take effect here once confirmed on BNB
        }
        emit ActionApplied(nonce);
    }

    /// @notice Records an RPC address so validators can vote on its id. It isn't used until they do.
    function describeRpc(string calldata provider, string calldata url) external live returns (bytes32 id) {
        if (!_isMember(msg.sender)) revert NotValidator();
        return rpcs.describe(provider, url);
    }

    // ---------------------------------------------------------- confirmations

    /// @notice Confirms returns seen on BNB. At 7500 weight a return is final and can be paid. Nothing is
    /// paid here, so one bad recipient can't block the others.
    function confirmReturns(ReturnFact[] calldata facts) external live {
        if (!_isMember(msg.sender)) revert NotValidator();
        for (uint256 i; i < facts.length; ++i) {
            ReturnFact calldata f = facts[i];
            if (!knownMinter[f.minter] || !tokens.isListed(f.asset) || f.number == 0 || f.amount == 0) {
                revert Unknown();
            }
            ReturnState storage r = _returns[f.minter][f.number];
            if (r.finalizedAt != 0) continue;
            if (!_confirm(keccak256(abi.encode("return", f)))) continue;
            _returns[f.minter][f.number] =
                ReturnState(f.asset, f.to, false, uint64(block.timestamp), msg.sender, f.amount);
            emit ReturnFinalized(f.minter, f.number, f.asset, f.to, f.amount);
        }
    }

    /// @notice Confirms deliveries seen on BNB and credits each relay fee.
    function confirmDeliveries(CarriedFact[] calldata facts) external live {
        if (!_isMember(msg.sender)) revert NotValidator();
        for (uint256 i; i < facts.length; ++i) {
            CarriedFact calldata f = facts[i];
            Withdrawal storage w = _withdrawals[f.number];
            if (w.amount == 0) revert Unknown();
            if (w.delivered) continue;
            if (!_confirm(keccak256(abi.encode("delivery", f)))) continue;
            w.delivered = true;
            w.relayer = f.relayer;
            _relayers[f.relayer].owed += w.fee;
            emit WithdrawalDelivered(f.number, f.relayer, w.fee);
        }
    }

    /// @notice Confirms actions carried to BNB: pays the carrier's reward and updates the relayer list, lists
    /// a new token or, for a finished migration, changes the minter address.
    function confirmActions(CarriedFact[] calldata facts) external live {
        if (!_isMember(msg.sender)) revert NotValidator();
        for (uint256 i; i < facts.length; ++i) {
            CarriedFact calldata f = facts[i];
            Action storage a = _action(f.number);
            if (a.carried) continue;
            if (!_confirm(keccak256(abi.encode("action", f)))) continue;
            a.carried = true;
            _reward(f.relayer);
            emit ActionCarried(f.number, f.relayer);
            if (a.kind == BridgeTypes.ADD_RELAYER || a.kind == BridgeTypes.REMOVE_RELAYER) {
                _relayerCarried(f.number, a);
            } else if (a.kind == BridgeTypes.MIGRATE) {
                minter = a.target;
                knownMinter[a.target] = true;
            } else if (a.kind == BridgeTypes.ADD_TOKEN) {
                uint32 asset = uint32(uint160(a.target));
                (address token, bool home, uint256 cap, uint256 dailyLimit) = tokens.list(asset);
                custody.addAsset(asset, token, home, cap, dailyLimit);
            }
        }
    }

    /// @notice Confirms that BNB now holds the set `setHash`. The old or the new set can confirm, so a
    /// handover can't get stuck when many validators left.
    function confirmSetUpdate(bytes32 setHash, address relayer) external live {
        if (!_isMember(msg.sender) && sets.weightIn(setHash, msg.sender) == 0) revert NotValidator();
        Tally storage t = _tally[keccak256(abi.encode("set", setHash, relayer))];
        if (t.voted[msg.sender]) revert AlreadyDone();
        t.voted[msg.sender] = true;
        t.voters.push(msg.sender);
        if (_count(t, sets.activeHash()) < BridgeTypes.THRESHOLD && _count(t, setHash) < BridgeTypes.THRESHOLD) return;
        sets.activate(setHash); // refuses anything but the next set
        _reward(relayer);
    }

    // --------------------------------------------------------- validator sets

    /// @notice Computes new weights from live stake. Nobody can pass their own numbers. Listed relayers
    /// can call it `setInterval` after the last update; any validator can after twice that.
    function startSetUpdate() external live notPaused {
        bool relayer = _relayers[sets.operatorOf(msg.sender)].status == RelayerStatus.Listed;
        if (!relayer && !_isMember(msg.sender)) revert NotValidator();
        if (block.timestamp < sets.lastChange() + (relayer ? setInterval : 2 * setInterval)) revert TooEarly();
        sets.propose();
    }

    // --------------------------------------------------------------- relayers

    /// @notice Asks to become a relayer, or changes the fee and payee of one. The relayer is always the
    /// validator's own operator address. Oracles check its BNB balance before they approve it.
    function registerRelayer(uint256 minFee, address payee) external live {
        address op = sets.operatorOf(msg.sender);
        if (!_isMember(msg.sender) || !sets.bonded(op)) revert NotValidator();
        RelayerInfo storage r = _relayers[op];
        if (r.status == RelayerStatus.Leaving) revert TooEarly();
        if (r.status == RelayerStatus.None && r.lastNonce == 0 && r.openNonce == 0) _relayerList.push(op);
        bool expired = r.openNonce != 0 && !_open(r.openNonce);
        if (r.status == RelayerStatus.None || (r.status == RelayerStatus.Pending && expired)) {
            r.status = RelayerStatus.Pending;
            r.openNonce = _createAction(BridgeTypes.ADD_RELAYER, op, 0);
        }
        r.minFee = minFee;
        r.payee = payee == address(0) ? op : payee;
        emit RelayerChanged(op, r.status, minFee, r.payee);
    }

    function leaveRelayer() external live {
        address op = sets.operatorOf(msg.sender);
        if (!_isMember(msg.sender)) revert NotValidator();
        _startRemoval(op);
    }

    /// @notice Starts removing a relayer whose validator is jailed or no longer bonded.
    function dropRelayer(address relayer) external live {
        if (!_isMember(msg.sender)) revert NotValidator();
        if (sets.bonded(relayer)) revert BadAction();
        _startRemoval(relayer);
    }

    /// @notice Pays what a relayer has earned to its payee.
    function claimFees(address relayer) external live notPaused nonReentrant {
        RelayerInfo storage r = _relayers[relayer];
        address payee = r.payee == address(0) ? relayer : r.payee;
        if (msg.sender != relayer && msg.sender != payee && sets.operatorOf(msg.sender) != relayer) revert NotRelayer();
        uint256 amount = r.owed;
        if (amount == 0) revert BadAmount();
        r.owed = 0;
        custody.payFee(payee, amount);
        emit FeesClaimed(relayer, payee, amount);
    }

    // -------------------------------------------------------------------- gov

    /// @notice Used by the phase 2 chain upgrade: the hub refuses every write from then on.
    function retire() external {
        if (msg.sender != gov) revert OnlyGov();
        retired = true;
        emit Retired();
    }

    // ------------------------------------------------------------------ reads

    function withdrawalDigest(uint256 id) public view returns (bytes32) {
        Withdrawal storage w = _withdrawals[id];
        return _remoteDigest(BridgeTypes.hashDeliver(id, w.asset, w.to, w.amount));
    }

    function setDigest(bytes32 setHash) public view returns (bytes32) {
        return _remoteDigest(sets.structHash(setHash));
    }

    function actionDigest(uint256 nonce) external view returns (bytes32) {
        return _actionDigest(nonce, _action(nonce));
    }

    function withdrawal(uint256 id) external view returns (Withdrawal memory) {
        return _withdrawals[id];
    }

    function returnState(address minter_, uint256 number) external view returns (ReturnState memory) {
        return _returns[minter_][number];
    }

    function actionCount() external view returns (uint256) {
        return _actions.length;
    }

    function action(uint256 nonce) external view returns (Action memory) {
        return _action(nonce);
    }

    /// @notice Everyone who signed a digest, their signatures, and when it first reached 7500.
    function signaturesOf(bytes32 digest)
        external
        view
        returns (address[] memory signers, BridgeTypes.Sig[] memory sigs, uint64 reachedAt)
    {
        Tally storage t = _tally[digest];
        signers = t.voters;
        reachedAt = t.reachedAt;
        sigs = new BridgeTypes.Sig[](signers.length);
        for (uint256 i; i < signers.length; ++i) {
            sigs[i] = _sigs[digest][signers[i]];
        }
    }

    /// @notice Whether `signer` already signed a digest or confirmed a fact.
    function hasVoted(bytes32 key, address signer) external view returns (bool) {
        return _tally[key].voted[signer];
    }

    function relayers() external view returns (address[] memory list, RelayerInfo[] memory infos) {
        list = _relayerList;
        infos = new RelayerInfo[](list.length);
        for (uint256 i; i < list.length; ++i) {
            infos[i] = _relayers[list[i]];
        }
    }

    // --------------------------------------------------------------- internal

    function _remoteDigest(bytes32 structHash) private view returns (bytes32) {
        return BridgeTypes.digest(BridgeTypes.minterDomain(remoteChainId, minter), structHash);
    }

    function _actionDigest(uint256 nonce, Action storage a) private view returns (bytes32) {
        return _remoteDigest(BridgeTypes.hashAction(nonce, a.kind, a.target, a.value));
    }

    function _action(uint256 nonce) private view returns (Action storage) {
        if (nonce == 0 || nonce > _actions.length) revert Unknown();
        return _actions[nonce - 1];
    }

    function _isMember(address signer) private view returns (bool) {
        (, uint16 weight) = sets.activeWeight(signer);
        return weight != 0;
    }

    /// @dev Weight of a tally's voters in one set.
    function _count(Tally storage t, bytes32 setHash) private view returns (uint256) {
        return sets.count(setHash, t.voters);
    }

    /// @dev Adds the caller to a tally and returns whether it now holds 7500 of the active set. After a set
    /// change the tally is recounted; someone who already voted may call again to trigger that.
    function _vote(Tally storage t) private returns (bool) {
        (bytes32 active, uint16 weight) = sets.activeWeight(msg.sender);
        bool stale = t.setHash != active;
        if (t.voted[msg.sender]) {
            if (!stale) revert AlreadyDone();
        } else {
            t.voted[msg.sender] = true;
            t.voters.push(msg.sender);
            if (!stale) t.weight += weight;
        }
        if (stale) {
            t.setHash = active;
            t.weight = uint16(_count(t, active));
        }
        if (t.weight < BridgeTypes.THRESHOLD) return false;
        if (t.reachedAt == 0) t.reachedAt = uint64(block.timestamp);
        return true;
    }

    function _confirm(bytes32 fact) private returns (bool) {
        if (!_isMember(msg.sender)) revert NotValidator();
        return _vote(_tally[fact]);
    }

    /// @dev Stores a signature. Members of the pending set may sign too: BNB may already hold that set.
    /// Returns whether this signature made it ready.
    function _sign(bytes32 digest, BridgeTypes.Sig calldata sig) private returns (bool) {
        if (!sets.canSign(msg.sender)) revert NotValidator();
        if (BridgeTypes.recover(digest, sig.v, sig.r, sig.s) != msg.sender) revert BridgeTypes.BadSignature();
        Tally storage t = _tally[digest];
        bool before = t.reachedAt != 0;
        _sigs[digest][msg.sender] = sig;
        bool ready = _vote(t);
        emit Signed(digest, msg.sender, t.weight);
        return ready && !before;
    }

    // -- actions

    function _checkNewAction(uint8 kind, address target, uint256 value) private view {
        if (kind == BridgeTypes.PAUSE || kind == BridgeTypes.UNPAUSE) {
            if (target != address(0) || value != 0) revert BadAction();
            if (kind == BridgeTypes.UNPAUSE && !paused) revert NotPaused();
        } else if (kind >= BridgeTypes.SET_CAP && kind <= BridgeTypes.SET_MIN_AMOUNT) {
            if (!tokens.isListed(uint160(target))) revert BadAction();
        } else if (kind == BridgeTypes.ADD_TOKEN) {
            if (!tokens.canList(uint160(target), bytes32(value))) revert BadAction();
        } else if (kind == BridgeTypes.SET_TOKEN_OPEN) {
            if (!tokens.isListed(uint160(target)) || value > 1) revert BadAction();
            if (tokens.isOpen(uint32(uint160(target))) == (value == 1)) revert NoChange();
        } else if (kind == BridgeTypes.MIGRATE) {
            if (target == address(0) || target == minter || value != 0) revert BadAction();
        } else if (kind == BridgeTypes.SET_RELAYER_MIN_BALANCE || kind == BridgeTypes.SET_RELAY_REWARD) {
            if (target != address(0)) revert BadAction();
        } else if (kind == BridgeTypes.ADD_RPC || kind == BridgeTypes.REMOVE_RPC) {
            if (target != address(0) || !rpcs.canSet(bytes32(value), kind == BridgeTypes.ADD_RPC)) revert BadAction();
        } else {
            revert BadAction(); // relayer actions come from registerRelayer, leaveRelayer and dropRelayer
        }
        // One open action per change, so votes don't split.
        uint256 same = _openAction[keccak256(abi.encode(kind, target, value))];
        if (same != 0 && _open(same)) revert AlreadyDone();
    }

    function _createAction(uint8 kind, address target, uint256 value) private returns (uint256 nonce) {
        _actions.push(Action(kind, target, uint64(block.timestamp), 0, false, false, value));
        nonce = _actions.length;
        _openAction[keccak256(abi.encode(kind, target, value))] = nonce;
        emit ActionCreated(nonce, kind, target, value);
    }

    /// @dev Still collecting votes, or passed and not yet in effect.
    function _open(uint256 nonce) private view returns (bool) {
        Action storage a = _actions[nonce - 1];
        if (a.applied || a.carried) return false;
        return a.passedAt != 0 || block.timestamp <= a.createdAt + ACTION_LIFETIME;
    }

    // -- relayers

    function _startRemoval(address op) private {
        RelayerInfo storage r = _relayers[op];
        bool retry = r.status == RelayerStatus.Leaving && !_open(r.openNonce);
        if (r.status != RelayerStatus.Listed && r.status != RelayerStatus.Pending && !retry) revert NotRelayer();
        r.status = RelayerStatus.Leaving;
        r.openNonce = _createAction(BridgeTypes.REMOVE_RELAYER, op, 0);
        emit RelayerChanged(op, r.status, r.minFee, r.payee);
    }

    function _relayerCarried(uint256 nonce, Action storage a) private {
        RelayerInfo storage r = _relayers[a.target];
        if (nonce <= r.lastNonce) return;
        r.lastNonce = nonce;
        if (nonce != r.openNonce) return; // a newer request is in progress
        r.status = a.kind == BridgeTypes.ADD_RELAYER ? RelayerStatus.Listed : RelayerStatus.None;
        emit RelayerChanged(a.target, r.status, r.minFee, r.payee);
    }

    function _reward(address relayer) private {
        uint256 amount = relayReward < rewardPool ? relayReward : rewardPool;
        rewardPool -= amount;
        _relayers[relayer].owed += amount;
    }
}

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import {Test} from "forge-std/Test.sol";
import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {BridgeTypes as T} from "../src/lib/BridgeTypes.sol";
import {IStaking} from "../src/interfaces/IStaking.sol";
import {SvmBridgeCustody} from "../src/SvmBridgeCustody.sol";
import {SvmBridgeHub} from "../src/SvmBridgeHub.sol";
import {SvmBridgeSets} from "../src/SvmBridgeSets.sol";
import {SvmBridgeRpcs} from "../src/SvmBridgeRpcs.sol";
import {SvmBridgeTokens} from "../src/SvmBridgeTokens.sol";
import {BridgeMinter} from "../src/BridgeMinter.sol";
import {BridgeVault} from "../src/BridgeVault.sol";
import {WrappedToken} from "../src/WrappedToken.sol";

contract MockToken is ERC20 {
    uint8 immutable _d;
    bool public takesFee;

    constructor(string memory n, string memory s, uint8 d) ERC20(n, s) {
        _d = d;
    }

    function decimals() public view override returns (uint8) {
        return _d;
    }

    function setFee(bool on) external {
        takesFee = on;
    }

    function _update(address from, address to, uint256 v) internal override {
        super._update(from, to, v);
        if (takesFee && from != address(0) && to != address(0)) super._update(to, address(0), v / 100);
    }

    function mint(address to, uint256 a) external {
        _mint(to, a);
    }
}

/// @dev Stands in for cosmos/evm's staking precompile: same ABI, addresses as strings.
contract MockStaking {
    address[] public ops;
    mapping(address => uint256) public tokens;
    mapping(address => uint8) public status;
    mapping(address => bool) public jailed;
    mapping(address => int64) public unbondingHeight;

    function set(address op, uint256 t, uint8 s) external {
        if (status[op] == 0) ops.push(op);
        tokens[op] = t;
        status[op] = s;
        if (s == 3) jailed[op] = false;
    }

    function jail(address op) external {
        jailed[op] = true;
        status[op] = 2;
        unbondingHeight[op] = int64(int256(block.number));
    }

    function hexOf(address a) public pure returns (string memory) {
        bytes memory out = new bytes(42);
        out[0] = "0";
        out[1] = "x";
        // Mixed case, like the precompile's EIP-55 output.
        bytes memory up = "0123456789ABCDEF";
        bytes memory lo = "0123456789abcdef";
        for (uint256 i; i < 40; ++i) {
            uint256 n = (uint160(a) >> (4 * (39 - i))) & 15;
            out[2 + i] = i % 2 == 0 ? up[n] : lo[n];
        }
        return string(out);
    }

    function validator(address op) public view returns (IStaking.Validator memory v) {
        v.operatorAddress = status[op] == 0 ? "" : hexOf(op);
        v.jailed = jailed[op];
        v.status = status[op];
        v.tokens = tokens[op];
        v.unbondingHeight = unbondingHeight[op];
    }

    function validators(string memory, IStaking.PageRequest calldata)
        external
        view
        returns (IStaking.Validator[] memory out, IStaking.PageResponse memory page)
    {
        uint256 n;
        for (uint256 i; i < ops.length; ++i) {
            if (status[ops[i]] == 3) ++n;
        }
        out = new IStaking.Validator[](n);
        n = 0;
        for (uint256 i; i < ops.length; ++i) {
            if (status[ops[i]] == 3) out[n++] = validator(ops[i]);
        }
        page.total = uint64(n);
    }
}

contract Rejecter {
    receive() external payable {
        revert("no");
    }
}

/// @dev Both chains live in one test EVM. The hub believes the minter is on chain 56, and the minter is
/// deployed with chain ID 56.
abstract contract BaseTest is Test {
    uint64 constant REMOTE = 56;
    uint64 constant LOCAL = 81630;
    uint256 constant ONE = 1e18;
    address constant GOV = 0x7b5Fe22B5446f7C62Ea27B8BD71CeF94e03f3dF2;
    MockStaking constant STAKING = MockStaking(0x0000000000000000000000000000000000000800);

    struct Val {
        address op;
        uint256 opKey;
        address signer;
        uint256 key;
    }

    Val[] vals;
    mapping(address signer => uint256) keyFor;
    MockToken sbd;
    MockToken sherpa;
    SvmBridgeCustody custody;
    SvmBridgeHub hub;
    SvmBridgeSets sets;
    SvmBridgeRpcs rpcs;
    SvmBridgeTokens tokens;
    BridgeMinter minter;
    BridgeVault vault;
    WrappedToken wSTEEM;
    WrappedToken wSBD;
    WrappedToken wSHERPA;
    address alice = makeAddr("alice");
    address bob = makeAddr("bob");
    address relayer;

    function stakeTable() internal virtual returns (uint256[] memory s) {
        s = new uint256[](5); // weights equal stakes: 7499 and 7500 are both reachable
        (s[0], s[1], s[2], s[3], s[4]) = (2500 * ONE, 2500 * ONE, 2500 * ONE, 2499 * ONE, 1 * ONE);
    }

    function setUp() public virtual {
        vm.chainId(LOCAL);
        vm.warp(1_800_000_000);
        vm.roll(700_000);
        vm.etch(address(STAKING), type(MockStaking).runtimeCode);
        uint256[] memory s = stakeTable();
        for (uint256 i; i < s.length; ++i) {
            addValidator(string.concat("val", vm.toString(i)), s[i]);
        }
        deployAll();
        for (uint256 i; i < vals.length; ++i) {
            registerKey(i);
        }
        vm.prank(vals[0].signer);
        hub.start();
        deployMinter();
        vm.deal(alice, 1_000_000 * ONE);
        sbd.mint(alice, 100_000 * ONE);
        sherpa.mint(alice, 10_000_000 * ONE);
        joinRelayer(0);
        relayer = vals[0].op;
    }

    function addValidator(string memory name, uint256 stake) internal returns (uint256 i) {
        Val memory v;
        (v.op, v.opKey) = makeAddrAndKey(string.concat(name, "-op"));
        (v.signer, v.key) = makeAddrAndKey(string.concat(name, "-bridge"));
        keyFor[v.signer] = v.key;
        keyFor[v.op] = v.opKey;
        vals.push(v);
        STAKING.set(v.op, stake, 3);
        return vals.length - 1;
    }

    function rpcList() internal pure returns (SvmBridgeRpcs.Rpc[] memory r) {
        r = new SvmBridgeRpcs.Rpc[](4);
        r[0] = SvmBridgeRpcs.Rpc("one", "https://one.example", true);
        r[1] = SvmBridgeRpcs.Rpc("one", "https://one-b.example", true);
        r[2] = SvmBridgeRpcs.Rpc("two", "https://two.example", true);
        r[3] = SvmBridgeRpcs.Rpc("three", "https://three.example", true);
    }

    function deployAll() internal {
        sbd = new MockToken("SBD", "SBD", 18);
        sherpa = new MockToken("Sherpa", "SHERPA", 18);
        // The four addresses depend on each other, so predict them. "bsc-deployer" is a separate account,
        // as on the real remote chain.
        address hubAddr = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 2);
        address minterAddr = vm.computeCreateAddress(bscDeployer(), vm.getNonce(bscDeployer()));
        T.Token[] memory list = firstTokens();
        address[] memory a = new address[](list.length);
        uint256[] memory caps = new uint256[](list.length);
        uint256[] memory limits = new uint256[](list.length);
        for (uint256 i; i < list.length; ++i) {
            (a[i], caps[i], limits[i]) = (list[i].token, list[i].cap, list[i].dailyLimit);
        }
        custody = new SvmBridgeCustody(hubAddr, GOV, 48 hours, a, caps, limits);
        tokens = new SvmBridgeTokens(hubAddr, custody, REMOTE, minterAddr, list);
        SvmBridgeHub.Config memory c;
        c.custody = custody;
        c.gov = GOV;
        c.remoteChainId = REMOTE;
        c.minter = minterAddr;
        c.tokens = tokens;
        c.raiseDelay = 48 hours;
        c.unpauseDelay = 48 hours;
        c.setInterval = 24 hours;
        c.jailGraceBlocks = 14_400;
        c.relayerMinBalance = 5e15;
        c.relayReward = 2 * ONE;
        hub = new SvmBridgeHub(c, rpcList());
        assertEq(address(hub), hubAddr);
        sets = hub.sets();
        rpcs = hub.rpcs();
    }

    function bscDeployer() internal returns (address) {
        return makeAddr("bsc-deployer");
    }

    function firstTokens() internal view returns (T.Token[] memory t) {
        t = new T.Token[](3);
        t[0] = T.Token(LOCAL, address(0), 18, "STEEM", "STEEM", 25_000 * ONE, 5_000 * ONE, ONE);
        t[1] = T.Token(LOCAL, address(sbd), 18, "Steem Backed Dollars", "SBD", 100 * ONE, 50 * ONE, ONE / 10);
        t[2] = T.Token(LOCAL, address(sherpa), 18, "Sherpa", "SHERPA", 3_000_000 * ONE, 500_000 * ONE, 100 * ONE);
    }

    function deployMinter() internal {
        vm.chainId(REMOTE);
        T.ValidatorSet memory set = activeSet();
        vm.prank(bscDeployer());
        minter = new BridgeMinter(
            set,
            address(hub),
            address(custody),
            LOCAL,
            address(0),
            firstTokens(),
            [uint256(48 hours), 48 hours, 7 days]
        );
        vm.chainId(LOCAL);
        assertEq(address(minter), hub.minter());
        vault = minter.vault();
        wSTEEM = WrappedToken(minter.tokenOf(T.STEEM));
        wSBD = WrappedToken(minter.tokenOf(T.SBD));
        wSHERPA = WrappedToken(minter.tokenOf(T.SHERPA));
    }

    // -- helpers

    function registerKey(uint256 i) internal {
        Val memory v = vals[i];
        bytes32 h = keccak256(abi.encode(T.REGISTER_TYPEHASH, v.op, v.signer, sets.keyNonce(v.op)));
        (uint8 vv, bytes32 r, bytes32 s) = vm.sign(v.opKey, T.digest(sets.domainSeparator(), h));
        vm.prank(v.signer);
        sets.registerBridgeKey(v.op, vv, r, s);
    }

    function setOf(bytes32 h) internal view returns (T.ValidatorSet memory) {
        SvmBridgeSets.SetData memory d = sets.getSet(h);
        return T.ValidatorSet(d.nonce, d.signers, d.weights);
    }

    function activeSet() internal view returns (T.ValidatorSet memory) {
        return setOf(sets.activeHash());
    }

    function sign(address signer, bytes32 digest) internal view returns (T.Sig memory) {
        (uint8 v, bytes32 r, bytes32 s) = vm.sign(keyFor[signer], digest);
        return T.Sig(0, v, r, s);
    }

    /// @dev Signatures over a digest from the given validators, in the order the minter wants.
    function bundle(T.ValidatorSet memory set, bytes32 digest, uint256[] memory who)
        internal
        view
        returns (T.Sig[] memory out)
    {
        out = new T.Sig[](who.length);
        uint256 n;
        for (uint256 i; i < set.signers.length; ++i) {
            for (uint256 k; k < who.length; ++k) {
                if (vals[who[k]].signer != set.signers[i]) continue;
                out[n] = sign(set.signers[i], digest);
                out[n++].index = uint16(i);
            }
        }
        assembly {
            mstore(out, n)
        }
    }

    /// @dev Same, but from what's stored on the hub, as a real relayer does.
    function stored(T.ValidatorSet memory set, bytes32 digest) internal view returns (T.Sig[] memory out) {
        (address[] memory signers, T.Sig[] memory sigs,) = hub.signaturesOf(digest);
        out = new T.Sig[](signers.length);
        uint256 n;
        for (uint256 i; i < set.signers.length; ++i) {
            for (uint256 k; k < signers.length; ++k) {
                if (signers[k] != set.signers[i]) continue;
                out[n] = sigs[k];
                out[n++].index = uint16(i);
            }
        }
        assembly {
            mstore(out, n)
        }
    }

    function all() internal view returns (uint256[] memory w) {
        w = new uint256[](vals.length);
        for (uint256 i; i < w.length; ++i) {
            w[i] = i;
        }
    }

    function who(uint256 a) internal pure returns (uint256[] memory w) {
        w = new uint256[](1);
        w[0] = a;
    }

    function who(uint256 a, uint256 b) internal pure returns (uint256[] memory w) {
        w = new uint256[](2);
        (w[0], w[1]) = (a, b);
    }

    function who(uint256 a, uint256 b, uint256 c) internal pure returns (uint256[] memory w) {
        w = new uint256[](3);
        (w[0], w[1], w[2]) = (a, b, c);
    }

    function who(uint256 a, uint256 b, uint256 c, uint256 d) internal pure returns (uint256[] memory w) {
        w = new uint256[](4);
        (w[0], w[1], w[2], w[3]) = (a, b, c, d);
    }

    function outSteem(address from, address to, uint256 amount, uint256 fee) internal returns (uint256 id) {
        vm.prank(from);
        id = hub.bridgeOut{value: amount + fee}(T.STEEM, to, amount, fee);
    }

    function outSbd(address from, address to, uint256 amount, uint256 fee) internal returns (uint256 id) {
        return outToken(T.SBD, from, to, amount, fee);
    }

    function outToken(uint32 asset, address from, address to, uint256 amount, uint256 fee)
        internal
        returns (uint256 id)
    {
        vm.startPrank(from);
        ERC20(custody.tokenOf(asset)).approve(address(custody), amount);
        id = hub.bridgeOut{value: fee}(asset, to, amount, fee);
        vm.stopPrank();
    }

    function signWithdrawal(uint256 id, uint256[] memory w) internal {
        uint256[] memory ids = new uint256[](1);
        ids[0] = id;
        bytes32 d = hub.withdrawalDigest(id);
        for (uint256 i; i < w.length; ++i) {
            T.Sig[] memory s = new T.Sig[](1);
            s[0] = sign(vals[w[i]].signer, d);
            vm.prank(vals[w[i]].signer);
            hub.signWithdrawals(ids, s);
        }
    }

    function deliver(uint256 id) internal {
        SvmBridgeHub.Withdrawal memory w = hub.withdrawal(id);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.withdrawalDigest(id));
        vm.prank(relayer);
        minter.deliver(id, w.asset, w.to, w.amount, set, s);
    }

    function confirmDelivery(uint256 id, uint256[] memory w) internal {
        SvmBridgeHub.CarriedFact[] memory f = new SvmBridgeHub.CarriedFact[](1);
        f[0] = SvmBridgeHub.CarriedFact(id, relayer);
        for (uint256 i; i < w.length; ++i) {
            vm.prank(vals[w[i]].signer);
            hub.confirmDeliveries(f);
        }
    }

    function sendOut(uint32 asset, address to, uint256 amount) internal returns (uint256 id) {
        id = asset == T.STEEM ? outSteem(alice, to, amount, 0) : outToken(asset, alice, to, amount, 0);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        confirmDelivery(id, who(0, 1, 2));
    }

    function returnFact(uint256 number) internal view returns (SvmBridgeHub.ReturnFact[] memory f) {
        BridgeMinter.Return memory r = minter.returnsFrom(number, 1)[0];
        f = new SvmBridgeHub.ReturnFact[](1);
        f[0] = SvmBridgeHub.ReturnFact(address(minter), number, r.asset, r.sender, r.to, r.amount);
    }

    function confirmReturn(uint256 number, uint256[] memory w) internal {
        SvmBridgeHub.ReturnFact[] memory f = returnFact(number);
        for (uint256 i; i < w.length; ++i) {
            vm.prank(vals[w[i]].signer);
            hub.confirmReturns(f);
        }
    }

    function voteOne(uint256 nonce, uint8 kind, address target, uint256 value, uint256 i) internal {
        bytes32 d = T.digest(
            T.minterDomain(REMOTE, hub.minter()), T.hashAction(nonce, kind, target, value)
        );
        T.Sig memory s = sign(vals[i].signer, d);
        vm.prank(vals[i].signer);
        hub.signAction(nonce, kind, target, value, s);
    }

    /// @dev Creates an action with the first voter and lets the rest sign it.
    function vote(uint8 kind, address target, uint256 value, uint256[] memory w) internal returns (uint256 nonce) {
        nonce = hub.actionCount() + 1;
        for (uint256 i; i < w.length; ++i) {
            voteOne(nonce, kind, target, value, w[i]);
        }
    }

    function voteOpen(uint256 nonce, uint256[] memory w) internal {
        SvmBridgeHub.Action memory a = hub.action(nonce);
        for (uint256 i; i < w.length; ++i) {
            voteOne(nonce, a.kind, a.target, a.value, w[i]);
        }
    }

    /// @dev Carries a passed action to BNB with the signatures stored on the hub.
    function carry(uint256 nonce) internal {
        SvmBridgeHub.Action memory a = hub.action(nonce);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(nonce));
        uint32 asset = uint32(uint160(a.target));
        T.Token memory t = a.kind == T.ADD_TOKEN ? tokens.token(asset).info : firstTokens()[0];
        vm.chainId(REMOTE); // addToken compares the token's home with the chain it's on
        vm.prank(relayer);
        if (a.kind == T.PAUSE) minter.pause(nonce, set, s);
        else if (a.kind == T.UNPAUSE) minter.unpause(nonce, set, s);
        else if (a.kind == T.MIGRATE) minter.migrate(nonce, a.target, set, s);
        else if (a.kind == T.REMOVE_RELAYER) minter.removeRelayer(nonce, a.target, set, s);
        else if (a.kind == T.ADD_TOKEN) minter.addToken(nonce, asset, t, set, s);
        else minter.queueSetting(nonce, a.kind, a.target, a.value, set, s);
        vm.chainId(LOCAL);
    }

    /// @dev Describes a token, votes it in, carries it and confirms that.
    function addToken(T.Token memory t) internal returns (uint32 asset) {
        vm.prank(vals[0].signer);
        asset = tokens.describe(t);
        uint256 n = vote(T.ADD_TOKEN, T.assetTarget(asset), uint256(T.tokenHash(t)), who(0, 1, 2));
        carry(n);
        confirmAction(n, relayer, who(0, 1, 2));
    }

    function pay(uint256 number) internal {
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), number);
    }

    function confirmAction(uint256 nonce, address carrier, uint256[] memory w) internal {
        SvmBridgeHub.CarriedFact[] memory f = new SvmBridgeHub.CarriedFact[](1);
        f[0] = SvmBridgeHub.CarriedFact(nonce, carrier);
        for (uint256 i; i < w.length; ++i) {
            vm.prank(vals[w[i]].signer);
            hub.confirmActions(f);
        }
    }

    /// @dev Full join: ask on the hub, validators approve, the relayer carries its own approval.
    function joinRelayer(uint256 i) internal {
        vm.prank(vals[i].signer);
        hub.registerRelayer(0, address(0));
        uint256 nonce = hub.actionCount();
        voteOpen(nonce, who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(nonce));
        vm.prank(vals[i].op);
        minter.addRelayer(nonce, vals[i].op, set, s);
        confirmAction(nonce, vals[i].op, who(0, 1, 2));
    }

    function statusOf(address op) internal view returns (SvmBridgeHub.RelayerStatus) {
        return infoOf(op).status;
    }

    function infoOf(address op) internal view returns (SvmBridgeHub.RelayerInfo memory r) {
        (address[] memory list, SvmBridgeHub.RelayerInfo[] memory infos) = hub.relayers();
        for (uint256 i; i < list.length; ++i) {
            if (list[i] == op) return infos[i];
        }
    }

    function backed() internal view {
        assertGe(address(custody).balance, custody.locked(T.STEEM) + custody.fees(), "STEEM missing");
        SvmBridgeTokens.Listed[] memory l = tokens.listed();
        for (uint256 i; i < l.length; ++i) {
            SvmBridgeTokens.Row memory r = l[i].row;
            if (r.info.chainId == LOCAL) {
                assertLe(ERC20(r.remoteToken).totalSupply(), custody.locked(l[i].asset), "minted on BNB, not locked");
                if (l[i].asset == T.STEEM) continue;
                assertGe(ERC20(r.svmToken).balanceOf(address(custody)), custody.locked(l[i].asset), "token missing");
            } else {
                assertLe(ERC20(r.svmToken).totalSupply(), vault.locked(r.remoteToken), "minted on SteemVM, not locked");
                assertGe(ERC20(r.remoteToken).balanceOf(address(vault)), vault.locked(r.remoteToken), "vault short");
            }
        }
    }
}

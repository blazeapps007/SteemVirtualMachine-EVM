// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import "./Base.t.sol";
import {Apportion} from "../src/lib/Apportion.sol";
import {BridgeTypes} from "../src/lib/BridgeTypes.sol";

contract SetsTest is BaseTest {
    function start_(address by) internal returns (bytes32) {
        vm.prank(by);
        hub.startSetUpdate();
        return sets.pendingHash();
    }

    function signSet(bytes32 h, uint256[] memory w) internal {
        bytes32 d = hub.setDigest(h);
        for (uint256 i; i < w.length; ++i) {
            T.Sig memory s = sign(vals[w[i]].signer, d);
            vm.prank(vals[w[i]].signer);
            hub.signSet(h, s);
        }
    }

    function carrySet(bytes32 h) internal {
        T.ValidatorSet memory cur = activeSet();
        T.ValidatorSet memory next = setOf(h);
        T.Sig[] memory s = stored(cur, hub.setDigest(h));
        vm.prank(relayer);
        minter.updateValidatorSet(next, cur, s);
    }

    function confirmSet(bytes32 h, uint256[] memory w) internal {
        for (uint256 i; i < w.length; ++i) {
            vm.prank(vals[w[i]].signer);
            hub.confirmSetUpdate(h, relayer);
        }
    }

    function update(uint256[] memory w) internal returns (bytes32 h) {
        h = start_(vals[0].signer);
        signSet(h, w);
        carrySet(h);
        confirmSet(h, w);
        assertEq(sets.activeHash(), h);
        assertEq(minter.setHash(), h);
    }

    function test_stakeChangeUpdatesWeights() public {
        vm.warp(block.timestamp + 24 hours);
        assertFalse(sets.updateNeeded());
        vm.expectRevert(SvmBridgeSets.NoChange.selector);
        vm.prank(vals[0].signer);
        hub.startSetUpdate();
        STAKING.set(vals[4].op, 2_000 * ONE, 3);
        assertTrue(sets.updateNeeded());
        uint256 id = outSteem(alice, bob, 10 * ONE, 0); // open across the change
        signWithdrawal(id, who(0, 1, 2));
        bytes32 h = update(who(0, 1, 2));
        assertEq(activeSet().nonce, 2);
        assertEq(sets.weightIn(h, vals[4].signer), 1667);
        assertEq(sets.weightIn(h, vals[0].signer), 2084);
        // 0+1+2 now weigh only 6250, so one more signature is needed.
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.withdrawalDigest(id));
        vm.expectPartialRevert(BridgeMinter.NotEnoughWeight.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        signWithdrawal(id, who(3));
        deliver(id);
        assertEq(infoOf(relayer).owed, 0);
    }

    function test_smallMoveIsIgnored() public {
        vm.warp(block.timestamp + 24 hours);
        STAKING.set(vals[0].op, 2_550 * ONE, 3); // moves by about 37 points
        assertFalse(sets.updateNeeded());
        STAKING.set(vals[0].op, 2_600 * ONE, 3); // about 74
        assertTrue(sets.updateNeeded());
    }

    function test_whoMayStartAndWhen() public {
        STAKING.set(vals[4].op, 2_000 * ONE, 3);
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[0].signer); // the relayer's bridge key
        hub.startSetUpdate();
        vm.warp(block.timestamp + 24 hours);
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[1].signer); // a validator, not a relayer
        hub.startSetUpdate();
        vm.warp(block.timestamp + 24 hours);
        start_(vals[1].signer);
        // Not again until a day has passed.
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[0].signer);
        hub.startSetUpdate();
    }

    function test_setNeeds7500OfCurrent() public {
        vm.warp(block.timestamp + 24 hours);
        STAKING.set(vals[4].op, 90_000 * ONE, 3);
        bytes32 h = start_(vals[0].signer);
        signSet(h, who(0, 1, 4)); // 5001 of the current set, though val4 dominates the next one
        T.ValidatorSet memory cur = activeSet();
        T.ValidatorSet memory next = setOf(h);
        T.Sig[] memory s = stored(cur, hub.setDigest(h));
        vm.expectRevert(abi.encodeWithSelector(BridgeMinter.NotEnoughWeight.selector, 5001, 7500));
        vm.prank(relayer);
        minter.updateValidatorSet(next, cur, s);
    }

    /// Over 25% of the old weight leaves right after signing. The new set confirms the handover alone.
    function test_handoverWhenOldSetLeft() public {
        vm.warp(block.timestamp + 24 hours);
        addValidator("new0", 9_000 * ONE);
        registerKey(5);
        STAKING.set(vals[2].op, 2_500 * ONE, 1);
        STAKING.set(vals[3].op, 2_499 * ONE, 1);
        bytes32 h = start_(vals[0].signer);
        signSet(h, who(0, 1, 2)); // they still sign before going
        carrySet(h);
        // 0 and 1 hold 5000 of the old set and too little of the new one.
        confirmSet(h, who(0, 1));
        assertEq(activeSet().nonce, 1);
        confirmSet(h, who(5)); // 9000 of 14001, together above 7500 of the new set
        assertEq(activeSet().nonce, 2);
        assertEq(sets.weightIn(h, vals[2].signer), 0);
        // Voting power is gone with the stake.
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        vm.prank(vals[2].signer);
        hub.startSetUpdate();
    }

    /// BNB already holds the next set while the hub hasn't confirmed it. New members can sign meanwhile.
    function test_pendingMembersCanSign() public {
        vm.warp(block.timestamp + 24 hours);
        addValidator("new1", 9_000 * ONE);
        registerKey(5);
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        bytes32 h = start_(vals[0].signer);
        signSet(h, who(0, 1, 2));
        carrySet(h);
        signWithdrawal(id, who(5, 0, 1));
        T.ValidatorSet memory next = setOf(h);
        T.Sig[] memory s = stored(next, hub.withdrawalDigest(id));
        vm.expectPartialRevert(BridgeMinter.NotEnoughWeight.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, next, s); // 9000 + 5000 of 19000 = 7368
        signWithdrawal(id, who(2));
        s = stored(next, hub.withdrawalDigest(id));
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, next, s);
    }

    /// A stuck proposal is replaced after a day. If BNB took the first one after all, it still activates.
    function test_replacedProposalCanStillActivate() public {
        vm.warp(block.timestamp + 24 hours);
        STAKING.set(vals[4].op, 2_000 * ONE, 3);
        bytes32 h1 = start_(vals[0].signer);
        signSet(h1, who(0, 1, 2));
        vm.warp(block.timestamp + 24 hours);
        STAKING.set(vals[4].op, 3_000 * ONE, 3);
        bytes32 h2 = start_(vals[0].signer);
        assertTrue(h1 != h2);
        carrySet(h1);
        confirmSet(h1, who(0, 1, 2));
        assertEq(sets.activeHash(), h1);
        vm.expectRevert(SvmBridgeSets.Unknown.selector); // h2 has a used nonce now
        vm.prank(address(hub));
        sets.activate(h2);
    }

    function test_shortJailKeepsWeight() public {
        vm.warp(block.timestamp + 24 hours);
        STAKING.jail(vals[1].op);
        assertFalse(sets.updateNeeded());
        vm.roll(block.number + 14_399);
        assertFalse(sets.updateNeeded());
        vm.roll(block.number + 1);
        assertTrue(sets.updateNeeded());
        update(who(0, 1, 2)); // still able to sign its own removal
        assertEq(sets.weightIn(sets.activeHash(), vals[1].signer), 0);
    }

    function test_keyRotation() public {
        vm.warp(block.timestamp + 24 hours);
        address old = vals[1].signer;
        uint256 oldKey = vals[1].key;
        (vals[1].signer, vals[1].key) = makeAddrAndKey("rotated");
        keyFor[vals[1].signer] = vals[1].key;
        registerKey(1);
        assertTrue(sets.updateNeeded());
        (address newSigner, uint256 newKey) = (vals[1].signer, vals[1].key);
        (vals[1].signer, vals[1].key) = (old, oldKey);
        update(who(0, 1, 2));
        (vals[1].signer, vals[1].key) = (newSigner, newKey);
        assertEq(sets.weightIn(sets.activeHash(), old), 0);
        assertEq(sets.weightIn(sets.activeHash(), newSigner), 2500);
        sendOut(T.STEEM, bob, 10 * ONE);
    }

    function test_registrationRules() public {
        // Someone else's key can't be claimed.
        Val memory a = vals[0];
        Val memory b = vals[1];
        bytes32 dom = sets.domainSeparator();
        bytes32 h = keccak256(abi.encode(T.REGISTER_TYPEHASH, b.op, a.signer, sets.keyNonce(b.op)));
        (uint8 v, bytes32 r, bytes32 s) = vm.sign(b.opKey, T.digest(dom, h));
        vm.expectRevert(SvmBridgeSets.BadKey.selector);
        vm.prank(a.signer);
        sets.registerBridgeKey(b.op, v, r, s);
        // Without the key itself, the operator's approval is useless.
        (address fresh,) = makeAddrAndKey("fresh");
        h = keccak256(abi.encode(T.REGISTER_TYPEHASH, b.op, fresh, sets.keyNonce(b.op)));
        (v, r, s) = vm.sign(b.opKey, T.digest(dom, h));
        vm.expectRevert(SvmBridgeSets.BadKey.selector);
        vm.prank(bob);
        sets.registerBridgeKey(b.op, v, r, s);
        // Nobody can register for an operator without its signature.
        (v, r, s) = vm.sign(a.key, T.digest(dom, h));
        vm.expectRevert(SvmBridgeSets.BadKey.selector);
        vm.prank(fresh);
        sets.registerBridgeKey(b.op, v, r, s);
        // An old approval can't be replayed.
        (v, r, s) = vm.sign(b.opKey, T.digest(dom, h));
        vm.prank(fresh);
        sets.registerBridgeKey(b.op, v, r, s);
        vm.expectRevert(SvmBridgeSets.BadKey.selector);
        vm.prank(fresh);
        sets.registerBridgeKey(b.op, v, r, s);
        // Another validator's operator address can't be a bridge key.
        h = keccak256(abi.encode(T.REGISTER_TYPEHASH, b.op, a.op, sets.keyNonce(b.op)));
        (v, r, s) = vm.sign(b.opKey, T.digest(dom, h));
        vm.expectRevert(SvmBridgeSets.BadKey.selector);
        vm.prank(a.op);
        sets.registerBridgeKey(b.op, v, r, s);
        // Not a validator at all.
        (address nobody, uint256 nk) = makeAddrAndKey("nobody");
        h = keccak256(abi.encode(T.REGISTER_TYPEHASH, nobody, nobody, 0));
        (v, r, s) = vm.sign(nk, T.digest(dom, h));
        vm.expectRevert(SvmBridgeSets.NotValidator.selector);
        vm.prank(nobody);
        sets.registerBridgeKey(nobody, v, r, s);
    }

    /// An unregistered validator still counts, under its operator address, and can act with that key.
    function test_unregisteredStillCounts() public {
        vm.warp(block.timestamp + 24 hours);
        uint256 i = addValidator("quiet", 10_000 * ONE);
        bytes32 h = update(who(0, 1, 2));
        assertApproxEqAbs(sets.weightIn(h, vals[i].op), 5000, 1); // the smallest validator keeps 1 point
        uint256 total;
        T.ValidatorSet memory set = activeSet();
        for (uint256 k; k < set.weights.length; ++k) {
            total += set.weights[k];
        }
        assertEq(total, 10_000);
        assertEq(sets.operatorOf(vals[i].op), vals[i].op);
    }

    /// A validator that joins with an address already used as someone's bridge key can't break the set.
    function test_operatorAddressAlreadyUsedAsKey() public {
        vm.warp(block.timestamp + 24 hours);
        STAKING.set(vals[1].signer, 5_000 * ONE, 3);
        bytes32 h = start_(vals[0].signer);
        T.ValidatorSet memory s = setOf(h);
        assertEq(s.signers.length, 6);
        for (uint256 i = 1; i < 6; ++i) {
            assertTrue(s.signers[i] > s.signers[i - 1]);
        }
    }

    function test_startNeeds90Percent() public {
        delete vals;
        vm.etch(address(STAKING), type(MockStaking).runtimeCode);
        STAKING.set(makeAddr("val0-op"), 0, 1);
        for (uint256 i = 1; i < 5; ++i) {
            STAKING.set(makeAddr(string.concat("val", vm.toString(i), "-op")), 0, 1);
        }
        addValidator("x0", 8_999 * ONE);
        addValidator("x1", 1_001 * ONE);
        deployAll();
        vm.expectRevert(SvmBridgeHub.NotStarted.selector);
        vm.prank(alice);
        hub.bridgeOut{value: ONE}(T.STEEM, bob, ONE, 0);
        registerKey(0);
        vm.expectRevert(
            abi.encodeWithSelector(SvmBridgeSets.NotEnoughRegistered.selector, 8_999 * ONE, 10_000 * ONE)
        );
        vm.prank(vals[0].signer);
        hub.start();
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        vm.prank(bob);
        hub.start();
        registerKey(1);
        vm.prank(vals[1].signer);
        hub.start();
        vm.expectRevert(SvmBridgeHub.AlreadyStarted.selector);
        vm.prank(vals[1].signer);
        hub.start();
    }

    // -- relayers

    function test_relayerJoinsCarriedByAnother() public {
        vm.prank(vals[1].signer);
        hub.registerRelayer(ONE, bob);
        assertEq(uint8(statusOf(vals[1].op)), uint8(SvmBridgeHub.RelayerStatus.Pending));
        uint256 n = hub.actionCount();
        voteOpen(n, who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(n));
        vm.prank(relayer);
        minter.addRelayer(n, vals[1].op, set, s);
        confirmAction(n, relayer, who(0, 1, 2));
        SvmBridgeHub.RelayerInfo memory r = infoOf(vals[1].op);
        assertEq(uint8(r.status), uint8(SvmBridgeHub.RelayerStatus.Listed));
        assertEq(r.minFee, ONE);
        assertEq(r.payee, bob);
        // Changing the fee needs no new approval.
        vm.prank(vals[1].signer);
        hub.registerRelayer(2 * ONE, address(0));
        assertEq(infoOf(vals[1].op).minFee, 2 * ONE);
        assertEq(infoOf(vals[1].op).payee, vals[1].op);
        assertEq(hub.actionCount(), n);
        assertEq(uint8(statusOf(vals[1].op)), uint8(SvmBridgeHub.RelayerStatus.Listed));
    }

    function test_relayerLeavesAndReturns() public {
        joinRelayer(1);
        vm.prank(vals[1].signer);
        hub.leaveRelayer();
        assertEq(uint8(statusOf(vals[1].op)), uint8(SvmBridgeHub.RelayerStatus.Leaving));
        uint256 n = hub.actionCount();
        voteOpen(n, who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(n));
        vm.prank(relayer);
        minter.removeRelayer(n, vals[1].op, set, s);
        assertFalse(minter.isRelayer(vals[1].op));
        confirmAction(n, relayer, who(0, 1, 2));
        assertEq(uint8(statusOf(vals[1].op)), uint8(SvmBridgeHub.RelayerStatus.None));
        // The old approval can't be used to come back.
        s = stored(set, hub.actionDigest(n - 1));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(vals[1].op);
        minter.addRelayer(n - 1, vals[1].op, set, s);
        joinRelayer(1);
        (address[] memory list,) = hub.relayers();
        assertEq(list.length, 2, "listed once");
    }

    function test_emptyListCanBeRefilled() public {
        vm.prank(vals[0].signer);
        hub.leaveRelayer();
        uint256 n = hub.actionCount();
        voteOpen(n, who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(n));
        vm.prank(relayer);
        minter.removeRelayer(n, relayer, set, s);
        confirmAction(n, relayer, who(0, 1, 2));
        assertEq(minter.relayerCount(), 0);
        joinRelayer(2); // carries its own approval
        assertEq(minter.relayerCount(), 1);
    }

    function test_dropOnlyJailedOrUnbonded() public {
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        vm.prank(vals[1].signer);
        hub.dropRelayer(relayer);
        STAKING.jail(vals[0].op);
        vm.prank(vals[1].signer);
        hub.dropRelayer(relayer);
        assertEq(uint8(statusOf(relayer)), uint8(SvmBridgeHub.RelayerStatus.Leaving));
        vm.expectRevert(SvmBridgeHub.NotValidator.selector); // jailed: can't ask to come back
        vm.prank(vals[0].signer);
        hub.registerRelayer(0, address(0));
    }

    function test_expiredRequestCanBeRepeated() public {
        vm.prank(vals[1].signer);
        hub.registerRelayer(0, address(0));
        uint256 n = hub.actionCount();
        vm.prank(vals[1].signer);
        hub.registerRelayer(0, address(0));
        assertEq(hub.actionCount(), n);
        vm.warp(block.timestamp + 7 days + 1);
        vm.prank(vals[1].signer);
        hub.registerRelayer(0, address(0));
        assertEq(hub.actionCount(), n + 1);
    }

    function test_claimOnlyOwn() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, ONE);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        confirmDelivery(id, who(0, 1, 2));
        vm.expectRevert(SvmBridgeHub.NotRelayer.selector);
        vm.prank(vals[1].signer);
        hub.claimFees(relayer);
        vm.prank(relayer);
        hub.claimFees(relayer);
        vm.expectRevert(SvmBridgeHub.BadAmount.selector);
        vm.prank(relayer);
        hub.claimFees(relayer);
    }

    // -- weights

    function weigh(address[] memory s, uint256[] memory t) external pure returns (address[] memory, uint16[] memory) {
        uint16[] memory w = Apportion.weights(s, t);
        return (s, w);
    }

    function testFuzz_weights(uint256 seed, uint8 count) public view {
        uint256 n = bound(count, 1, 100);
        address[] memory s = new address[](n);
        uint256[] memory t = new uint256[](n);
        uint256 total;
        for (uint256 i; i < n; ++i) {
            s[i] = address(uint160(uint256(keccak256(abi.encode(seed, i)))));
            uint256 r = uint256(keccak256(abi.encode(seed, i, "t")));
            t[i] = 1 + r % (10 ** (1 + r % 26));
            total += t[i];
        }
        uint256[] memory raw = new uint256[](n);
        for (uint256 i; i < n; ++i) {
            raw[i] = t[i];
        }
        (address[] memory out, uint16[] memory w) = this.weigh(s, t);
        uint256 sum;
        for (uint256 i; i < n; ++i) {
            if (i > 0) assertGt(uint160(out[i]), uint160(out[i - 1]));
            assertGt(w[i], 0);
            sum += w[i];
        }
        assertEq(sum, 10_000);
    }

    /// The same cases every oracle client must reproduce.
    function test_vectors() public view {
        string memory path = "../../oracle/evmbridge/vectors.json";
        string memory json = vm.readFile(path);
        for (uint256 i; vm.keyExistsJson(json, string.concat(".apportion[", vm.toString(i), "]")); ++i) {
            string memory k = string.concat(".apportion[", vm.toString(i), "]");
            address[] memory s = vm.parseJsonAddressArray(json, string.concat(k, ".signers"));
            uint256[] memory t = vm.parseJsonUintArray(json, string.concat(k, ".stakes"));
            (address[] memory out, uint16[] memory w) = this.weigh(s, t);
            address[] memory wantS = vm.parseJsonAddressArray(json, string.concat(k, ".sortedSigners"));
            uint256[] memory wantW = vm.parseJsonUintArray(json, string.concat(k, ".weights"));
            for (uint256 j; j < out.length; ++j) {
                assertEq(out[j], wantS[j]);
                assertEq(w[j], wantW[j]);
            }
        }
    }

    /// @dev The same digests in Go, Python, JS and here.
    function test_digestVectors() public view {
        string memory json = vm.readFile("../../oracle/evmbridge/vectors.json");
        uint256 id = vm.parseJsonUint(json, ".digests.id");
        uint256 amount = vm.parseJsonUint(json, ".digests.amount");
        uint256 nonce = vm.parseJsonUint(json, ".digests.nonce");
        address to = vm.parseJsonAddress(json, ".digests.to");
        address signer = vm.parseJsonAddress(json, ".digests.signer");
        bytes32 dom = BridgeTypes.minterDomain(
            vm.parseJsonUint(json, ".digests.remoteChainId"), vm.parseJsonAddress(json, ".digests.minter")
        );
        bytes32 d = BridgeTypes.digest(
            dom, BridgeTypes.hashDeliver(id, uint32(vm.parseJsonUint(json, ".digests.asset")), to, amount)
        );
        assertEq(d, vm.parseJsonBytes32(json, ".digests.deliverDigest"));
        assertEq(
            BridgeTypes.recover(
                d,
                uint8(vm.parseJsonUint(json, ".digests.sigV")),
                vm.parseJsonBytes32(json, ".digests.sigR"),
                vm.parseJsonBytes32(json, ".digests.sigS")
            ),
            signer
        );
        assertEq(
            BridgeTypes.digest(
                dom,
                BridgeTypes.hashAction(nonce, uint8(vm.parseJsonUint(json, ".digests.kind")), address(1), amount)
            ),
            vm.parseJsonBytes32(json, ".digests.actionDigest")
        );
        BridgeTypes.Token memory t = BridgeTypes.Token({
            chainId: uint64(vm.parseJsonUint(json, ".token.chainId")),
            token: vm.parseJsonAddress(json, ".token.token"),
            decimals: uint8(vm.parseJsonUint(json, ".token.decimals")),
            name: vm.parseJsonString(json, ".token.name"),
            symbol: vm.parseJsonString(json, ".token.symbol"),
            cap: vm.parseJsonUint(json, ".token.cap"),
            dailyLimit: vm.parseJsonUint(json, ".token.dailyLimit"),
            minAmount: vm.parseJsonUint(json, ".token.minAmount")
        });
        assertEq(BridgeTypes.tokenHash(t), vm.parseJsonBytes32(json, ".token.hash"));
        uint256[] memory w = vm.parseJsonUintArray(json, ".digests.setWeights");
        BridgeTypes.ValidatorSet memory set;
        set.nonce = uint64(nonce);
        set.signers = vm.parseJsonAddressArray(json, ".digests.setSigners");
        set.weights = new uint16[](w.length);
        for (uint256 i; i < w.length; ++i) {
            set.weights[i] = uint16(w[i]);
        }
        assertEq(BridgeTypes.setHash(set), vm.parseJsonBytes32(json, ".digests.setHash"));
        assertEq(
            BridgeTypes.digest(dom, BridgeTypes.hashSetStruct(set)), vm.parseJsonBytes32(json, ".digests.setDigest")
        );
    }
}

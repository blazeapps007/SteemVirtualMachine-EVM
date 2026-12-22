// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import "./Base.t.sol";

contract VotesTest is BaseTest {
    address constant A0 = address(0); // asset 0 as a target

    function cap() internal view returns (uint256 c) {
        c = minter.assetInfo(T.STEEM).cap;
    }

    function apply_(uint256 nonce) internal {
        vm.prank(vals[0].signer);
        hub.applyVote(nonce);
    }

    function test_capStopsLocking() public {
        for (uint256 i; i < 5; ++i) {
            outSteem(alice, bob, 5_000 * ONE, 0);
        }
        vm.expectRevert(SvmBridgeCustody.CapExceeded.selector);
        vm.prank(alice);
        hub.bridgeOut{value: ONE}(T.STEEM, bob, ONE, 0);
    }

    function test_mintDailyLimitIsNet() public {
        sendOut(T.STEEM, bob, 5_000 * ONE);
        uint256 id = outSteem(alice, bob, 100 * ONE, 0);
        signWithdrawal(id, who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.withdrawalDigest(id));
        vm.expectRevert(BridgeMinter.DailyLimitExceeded.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 100 * ONE, set, s);
        // A return frees room at once: only the net counts.
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 100 * ONE, alice);
        deliver(id);
        // Nothing is lost when over the limit: the next day it goes through.
        id = outSteem(alice, bob, 100 * ONE, 0);
        signWithdrawal(id, who(0, 1, 2));
        s = stored(set, hub.withdrawalDigest(id));
        vm.expectRevert(BridgeMinter.DailyLimitExceeded.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 100 * ONE, set, s);
        vm.warp(block.timestamp + 25 hours);
        deliver(id);
    }

    function test_custodyReleaseLimit() public {
        sendOut(T.STEEM, bob, 5_000 * ONE);
        vm.warp(block.timestamp + 25 hours);
        sendOut(T.STEEM, bob, 5_000 * ONE);
        vm.warp(block.timestamp + 25 hours);
        vm.startPrank(bob);
        minter.returnTokens(T.STEEM, 5_000 * ONE, alice);
        minter.returnTokens(T.STEEM, 1_000 * ONE, alice);
        vm.stopPrank();
        confirmReturn(1, who(0, 1, 2));
        confirmReturn(2, who(0, 1, 2));
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        vm.expectRevert(SvmBridgeCustody.DailyLimitExceeded.selector);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 2);
        // Still 24 hours after the release, never less.
        vm.warp(block.timestamp + 24 hours);
        vm.expectRevert(SvmBridgeCustody.DailyLimitExceeded.selector);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 2);
        vm.warp(block.timestamp + 1 hours);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 2);
    }

    function test_raiseCapWaits48h() public {
        uint256 n = vote(T.SET_CAP, A0, 50_000 * ONE, who(0, 1, 3));
        assertEq(hub.action(n).passedAt, 0);
        vm.expectRevert(SvmBridgeHub.NotPassed.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(n);
        voteOpen(n, who(4));
        apply_(n);
        carry(n);
        assertEq(custody.capOf(T.STEEM), 25_000 * ONE);
        assertEq(cap(), 25_000 * ONE);
        vm.warp(block.timestamp + 48 hours - 1);
        assertEq(custody.capOf(T.STEEM), 25_000 * ONE);
        vm.expectRevert(BridgeMinter.NotReady.selector);
        vm.prank(relayer);
        minter.applySetting(n);
        vm.warp(block.timestamp + 1);
        vm.prank(relayer);
        minter.applySetting(n);
        assertEq(cap(), 50_000 * ONE);
        assertEq(custody.capOf(T.STEEM), 50_000 * ONE);
        assertEq(custody.capOf(T.SBD), 100 * ONE); // the other asset is untouched
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(n);
    }

    function test_lowerIsImmediateAndDropsWaitingRaise() public {
        uint256 up = vote(T.SET_DAILY_LIMIT, A0, 9_000 * ONE, who(0, 1, 2));
        apply_(up);
        carry(up);
        uint256 down = vote(T.SET_DAILY_LIMIT, A0, 1_000 * ONE, who(0, 1, 2));
        apply_(down);
        carry(down);
        assertEq(custody.dailyLimitOf(T.STEEM), 1_000 * ONE);
        vm.warp(block.timestamp + 72 hours);
        assertEq(custody.dailyLimitOf(T.STEEM), 1_000 * ONE);
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.applySetting(up);
        uint256 limit = minter.assetInfo(T.STEEM).dailyLimit;
        assertEq(limit, 1_000 * ONE);
    }

    /// An old signed change that nobody carried can't undo a newer one.
    function test_oldActionCantReplaceNewer() public {
        uint256 old = vote(T.SET_CAP, A0, 20_000 * ONE, who(0, 1, 2));
        uint256 newer = vote(T.SET_CAP, A0, 10_000 * ONE, who(0, 1, 2));
        carry(newer);
        apply_(newer);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(old));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.queueSetting(old, T.SET_CAP, A0, 20_000 * ONE, set, s);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(old);
    }

    function test_capBelowSupplyOnlyStopsNewTransfers() public {
        sendOut(T.STEEM, bob, 4_000 * ONE);
        uint256 n = vote(T.SET_CAP, A0, 1_000 * ONE, who(0, 1, 2));
        apply_(n);
        carry(n);
        vm.expectRevert(SvmBridgeCustody.CapExceeded.selector);
        vm.prank(alice);
        hub.bridgeOut{value: ONE}(T.STEEM, bob, ONE, 0);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 4_000 * ONE, alice);
        confirmReturn(1, who(0, 1, 2));
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        assertEq(custody.locked(T.STEEM), 0);
    }

    function test_pauseStopsEverythingButRecording() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        uint256 id = outSteem(alice, bob, 10 * ONE, ONE);
        uint256 raise = vote(T.SET_CAP, A0, 50_000 * ONE, who(0, 1, 2));
        apply_(raise);
        carry(raise);
        uint256 p = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        assertTrue(hub.paused());
        carry(p);
        assertTrue(minter.paused());

        // Still recorded:
        signWithdrawal(id, who(0, 1, 2));
        confirmReturn(1, who(0, 1, 2));
        assertGt(hub.returnState(address(minter), 1).finalizedAt, 0);
        // Stopped:
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.withdrawalDigest(id));
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(relayer);
        minter.updateValidatorSet(set, set, s);
        vm.expectRevert(SvmBridgeHub.IsPaused.selector);
        vm.prank(alice);
        hub.bridgeOut{value: 10 * ONE}(T.STEEM, bob, 10 * ONE, 0);
        vm.startPrank(vals[0].signer);
        vm.expectRevert(SvmBridgeHub.IsPaused.selector);
        hub.payOut(address(minter), 1);
        vm.expectRevert(SvmBridgeHub.IsPaused.selector);
        hub.startSetUpdate();
        vm.expectRevert(SvmBridgeHub.IsPaused.selector);
        hub.claimFees(relayer);
        vm.stopPrank();
        // Waiting raises are cancelled on both chains, even after the bridge resumes.
        vm.warp(block.timestamp + 49 hours);
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(relayer);
        minter.applySetting(raise);
        uint256 u = vote(T.UNPAUSE, address(0), 0, who(0, 1, 2));
        apply_(u);
        carry(u);
        assertFalse(hub.paused());
        assertFalse(minter.paused());
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(relayer);
        minter.applySetting(raise);
        assertEq(custody.capOf(T.STEEM), 25_000 * ONE);
        // Work resumes with the same signatures.
        deliver(id);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        backed();
    }

    function test_unpauseWaitsOr90Percent() public {
        uint256 p = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        carry(p);
        uint256 u = vote(T.UNPAUSE, address(0), 0, who(0, 1, 2));
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(u);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(u));
        vm.expectRevert(abi.encodeWithSelector(BridgeMinter.NotEnoughWeight.selector, 7500, 9000));
        vm.prank(relayer);
        minter.unpause(u, set, s);
        voteOpen(u, who(3)); // 9999
        apply_(u);
        carry(u);
        assertFalse(hub.paused());
        assertFalse(minter.paused());
    }

    function test_oldPauseAndUnpauseSignaturesAreUseless() public {
        uint256 p1 = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        carry(p1);
        uint256 u1 = vote(T.UNPAUSE, address(0), 0, who(0, 1, 2, 3));
        apply_(u1);
        carry(u1);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(p1));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.pause(p1, set, s);
        uint256 p2 = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        carry(p2);
        s = stored(set, hub.actionDigest(u1));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.unpause(u1, set, s);
        assertTrue(hub.paused() && minter.paused());
    }

    /// Votes to unpause made before a newer pause don't lift it.
    function test_repauseRestartsTheWait() public {
        uint256 p = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        carry(p);
        uint256 u = vote(T.UNPAUSE, address(0), 0, who(0, 1, 2));
        vm.warp(block.timestamp + 47 hours);
        uint256 p2 = vote(T.PAUSE, address(0), 0, who(0, 1, 2));
        carry(p2);
        vm.warp(block.timestamp + 2 hours);
        vm.expectRevert(SvmBridgeHub.Expired.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(u);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(u));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.unpause(u, set, s);
    }

    /// 67% can pause, but not with a nonce so high that nobody could unpause afterwards.
    function test_hugeNonceRefused() public {
        T.ValidatorSet memory set = activeSet();
        uint256 nonce = type(uint256).max;
        bytes32 d = T.digest(minter.domainSeparator(), T.hashAction(nonce, T.PAUSE, address(0), 0));
        T.Sig[] memory s = bundle(set, d, who(0, 1, 2));
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        vm.prank(relayer);
        minter.pause(nonce, set, s);
    }

    function test_votesExpire() public {
        uint256 n = vote(T.PAUSE, address(0), 0, who(0, 1));
        vm.warp(block.timestamp + 7 days + 1);
        bytes32 d = hub.actionDigest(n);
        T.Sig memory s = sign(vals[2].signer, d);
        vm.expectRevert(SvmBridgeHub.Expired.selector);
        vm.prank(vals[2].signer);
        hub.signAction(n, T.PAUSE, address(0), 0, s);
        assertFalse(hub.paused());
        vote(T.PAUSE, address(0), 0, who(0, 1, 2)); // a new one can start
        assertTrue(hub.paused());
    }

    function test_oneOpenActionPerChange() public {
        vote(T.PAUSE, address(0), 0, who(0));
        uint256 n = hub.actionCount() + 1;
        bytes32 d = T.digest(minter.domainSeparator(), T.hashAction(n, T.PAUSE, address(0), 0));
        T.Sig memory s = sign(vals[1].signer, d);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[1].signer);
        hub.signAction(n, T.PAUSE, address(0), 0, s);
    }

    function test_cantVoteTwiceOrOnOtherContent() public {
        uint256 n = vote(T.SET_CAP, A0, 5 * ONE, who(0));
        bytes32 d = hub.actionDigest(n);
        T.Sig memory s = sign(vals[0].signer, d);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[0].signer);
        hub.signAction(n, T.SET_CAP, A0, 5 * ONE, s);
        s = sign(vals[1].signer, d);
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        vm.prank(vals[1].signer);
        hub.signAction(n, T.SET_CAP, A0, 6 * ONE, s);
        vm.expectRevert(T.BadSignature.selector);
        vm.prank(vals[2].signer);
        hub.signAction(n, T.SET_CAP, A0, 5 * ONE, s); // somebody else's signature
    }

    function test_rpcList() public {
        vm.prank(vals[0].signer);
        bytes32 id = hub.describeRpc("four", "https://four.example");
        assertFalse(rpcs.list()[4].active);
        uint256 n = vote(T.ADD_RPC, address(0), uint256(id), who(0, 1, 2));
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(n);
        vm.warp(block.timestamp + 48 hours);
        apply_(n);
        assertTrue(rpcs.list()[4].active);
        assertEq(rpcs.providersWithout(0), 4);
        // Removing is immediate, down to three providers.
        bytes32 two = keccak256(abi.encode("two", "https://two.example"));
        n = vote(T.REMOVE_RPC, address(0), uint256(two), who(0, 1, 2));
        apply_(n);
        assertEq(rpcs.providersWithout(0), 3);
        assertFalse(rpcs.canSet(id, false));
        // One of a provider's two addresses can still go.
        assertTrue(rpcs.canSet(keccak256(abi.encode("one", "https://one.example")), false));
        vm.startPrank(vals[0].signer);
        vm.expectRevert(SvmBridgeRpcs.BadRpc.selector);
        hub.describeRpc("five", "http://plain.example");
        vm.stopPrank();
    }

    function test_hubOnlySettings() public {
        uint256 n = vote(T.SET_RELAYER_MIN_BALANCE, address(0), 7e15, who(0, 1, 2));
        vm.warp(block.timestamp + 48 hours);
        apply_(n);
        assertEq(hub.relayerMinBalance(), 7e15);
        n = vote(T.SET_MIN_AMOUNT, A0, 5 * ONE, who(0, 1, 2));
        apply_(n);
        carry(n);
        assertEq(tokens.token(T.STEEM).minAmount, 5 * ONE);
        assertEq(minter.assetInfo(T.STEEM).minAmount, 5 * ONE);
    }

    function test_onlyGovChangesController() public {
        vm.prank(GOV);
        custody.setController(address(this));
        assertEq(custody.controller(), address(this));
        vm.prank(GOV);
        hub.retire();
        vm.expectRevert(SvmBridgeHub.IsRetired.selector);
        vm.prank(alice);
        hub.bridgeOut{value: ONE}(T.STEEM, bob, ONE, 0);
        vm.expectRevert(SvmBridgeHub.IsRetired.selector);
        hub.fundRewards{value: 1}();
        // The counter carries on under a new controller.
        vm.deal(address(this), ONE);
        assertEq(custody.lock{value: ONE}(T.STEEM, address(this), ONE, 0), custody.lastId());
    }

    function test_rewards() public {
        vm.deal(address(this), 3 * ONE);
        hub.fundRewards{value: 3 * ONE}();
        uint256 n = vote(T.SET_CAP, A0, 5 * ONE, who(0, 1, 2));
        carry(n);
        confirmAction(n, relayer, who(0, 1, 2));
        assertEq(infoOf(relayer).owed, 2 * ONE);
        n = vote(T.SET_CAP, A0, 4 * ONE, who(0, 1, 2));
        carry(n);
        confirmAction(n, relayer, who(0, 1, 2));
        assertEq(infoOf(relayer).owed, 3 * ONE); // the pool only had 1 left
        assertEq(hub.rewardPool(), 0);
    }

    // -- migration

    function test_migrateWhilePaused() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        uint256 open = outSteem(alice, bob, 10 * ONE, 0);
        signWithdrawal(open, who(0, 1, 2));
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 5 * ONE, alice); // not confirmed yet
        carry(vote(T.PAUSE, address(0), 0, who(0, 1, 2)));

        BridgeMinter next = replacement();
        uint256 n = vote(T.MIGRATE, address(next), 0, who(0, 1, 2));
        carry(n);
        vm.warp(block.timestamp + 7 days - 1);
        vm.expectRevert(BridgeMinter.NotReady.selector);
        vm.prank(relayer);
        minter.applySetting(n);
        vm.warp(block.timestamp + 1);
        vm.prank(relayer);
        minter.applySetting(n);
        assertEq(wSTEEM.minter(), address(next));
        assertEq(minter.migratedTo(), address(next));
        confirmAction(n, relayer, who(0, 1, 2));
        assertEq(hub.minter(), address(next));
        assertEq(next.setHash(), minter.setHash());
        assertTrue(next.isRelayer(relayer));
        assertEq(next.highestNonce(), n);

        // A delivery made by the old contract can't be repeated on the new one.
        BridgeMinter old = minter;
        minter = next;
        assertTrue(next.delivered(1));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = bundle(set, hub.withdrawalDigest(1), who(0, 1, 2));
        vm.expectRevert(BridgeMinter.AlreadyDelivered.selector);
        vm.prank(relayer);
        next.deliver(1, T.STEEM, bob, 100 * ONE, set, s);
        // The open withdrawal is signed again for the new contract and delivered.
        signWithdrawal(open, who(0, 1, 2));
        deliver(open);
        assertEq(wSTEEM.balanceOf(bob), 105 * ONE);
        // A return from the old contract still counts.
        BridgeMinter.Return memory back = old.returnsFrom(1, 1)[0];
        SvmBridgeHub.ReturnFact[] memory f = new SvmBridgeHub.ReturnFact[](1);
        f[0] = SvmBridgeHub.ReturnFact(address(old), 1, back.asset, back.sender, back.to, back.amount);
        for (uint256 i; i < 3; ++i) {
            vm.prank(vals[i].signer);
            hub.confirmReturns(f);
        }
        assertGt(hub.returnState(address(old), 1).finalizedAt, 0);
        // The old contract can do nothing more.
        s = bundle(set, T.digest(old.domainSeparator(), T.hashAction(200, T.PAUSE, address(0), 0)), who(0, 1, 2));
        vm.expectRevert(BridgeMinter.Migrated.selector);
        vm.prank(relayer);
        old.pause(200, set, s);
    }

    function replacement() internal returns (BridgeMinter next) {
        T.ValidatorSet memory none;
        vm.chainId(REMOTE);
        next = new BridgeMinter(
            none,
            address(hub),
            address(custody),
            LOCAL,
            address(minter),
            new T.Token[](0),
            [uint256(48 hours), 48 hours, 7 days]
        );
        vm.chainId(LOCAL);
    }

    /// The replacement takes over what is there when the migration ends, not when it was deployed.
    function test_replacementTakesOverLaterChanges() public {
        MockToken usdt = new MockToken("Tether USD", "USDT", 18);
        usdt.mint(alice, 1_000 * ONE);
        BridgeMinter next = replacement();
        uint256 n = vote(T.MIGRATE, address(next), 0, who(0, 1, 2));
        carry(n);
        uint32 id = addToken(T.Token(REMOTE, address(usdt), 18, "Tether USD", "USDT", 1_000 * ONE, 500 * ONE, ONE));
        vm.startPrank(alice);
        usdt.approve(address(vault), 1_000 * ONE);
        minter.depositTokens(id, 300 * ONE, bob);
        vm.stopPrank();
        vm.expectRevert(BridgeMinter.OnlyPrevious.selector);
        next.adopt();
        vm.warp(block.timestamp + 7 days);
        vm.prank(relayer);
        minter.applySetting(n);
        assertEq(next.assetIds().length, 4);
        assertEq(address(next.vault()), address(vault));
        assertEq(vault.controller(), address(next));
        assertEq(next.assetInfo(id).cap, 1_000 * ONE);
        vm.expectRevert(BridgeVault.OnlyController.selector);
        vm.prank(alice);
        minter.depositTokens(id, 10 * ONE, bob); // the old one is out
        vm.prank(alice);
        next.depositTokens(id, 200 * ONE, bob); // same approval as before
        assertEq(vault.locked(address(usdt)), 500 * ONE);
        // A token listed afterwards still lands where SteemVM expects it.
        confirmAction(n, relayer, who(0, 1, 2));
        minter = next;
        MockToken late = new MockToken("Late", "LATE", 18);
        id = addToken(T.Token(LOCAL, address(late), 18, "Late", "LATE", ONE, ONE, 1));
        assertEq(next.tokenOf(id), tokens.token(id).remoteToken);
    }

    function test_replacementMustNameThisContract() public {
        BridgeMinter mine = minter;
        minter = replacement(); // replaces mine
        BridgeMinter wrong = replacement(); // replaces the other one
        minter = mine;
        uint256 n = vote(T.MIGRATE, address(wrong), 0, who(0, 1, 2));
        carry(n);
        vm.warp(block.timestamp + 7 days);
        vm.expectRevert(BridgeMinter.OnlyPrevious.selector);
        vm.prank(relayer);
        minter.applySetting(n);
        assertEq(wSTEEM.minter(), address(minter));
    }

    // -- attack drill

    /// Someone holds 7500 of copied bridge keys. They get at most one day's limit on each side before the
    /// owners' own oracles pause, and can't lift the pause for 48 hours.
    function test_attackDrill() public {
        for (uint256 i; i < 4; ++i) {
            sendOut(T.STEEM, bob, 5_000 * ONE);
            vm.warp(block.timestamp + 25 hours);
        }
        address thief = makeAddr("thief");
        T.ValidatorSet memory set = activeSet();
        uint256[] memory stolen = who(0, 1, 2);
        uint256 got;
        for (uint256 i; i < 10; ++i) {
            uint256 fakeId = 1_000_000 + i;
            T.Sig[] memory s = bundle(
                set, T.digest(minter.domainSeparator(), T.hashDeliver(fakeId, T.STEEM, thief, 1_000 * ONE)), stolen
            );
            vm.prank(relayer);
            try minter.deliver(fakeId, T.STEEM, thief, 1_000 * ONE, set, s) {
                got += 1_000 * ONE;
            } catch {}
        }
        assertEq(got, 5_000 * ONE, "unbacked mint is capped at one day's limit");

        // Fake returns drain at most a day's limit of real STEEM, enforced by custody.
        for (uint256 i; i < 10; ++i) {
            SvmBridgeHub.ReturnFact[] memory f = new SvmBridgeHub.ReturnFact[](1);
            f[0] = SvmBridgeHub.ReturnFact(address(minter), 500 + i, T.STEEM, thief, thief, 1_000 * ONE);
            for (uint256 k; k < 3; ++k) {
                vm.prank(vals[k].signer);
                hub.confirmReturns(f);
            }
            vm.prank(vals[0].signer);
            try hub.payOut(address(minter), 500 + i) {} catch {}
        }
        assertEq(thief.balance, 5_000 * ONE, "release is capped at one day's limit");

        // The owners' oracles still hold the same keys and pause.
        carry(vote(T.PAUSE, address(0), 0, who(0, 1, 2)));
        uint256 u = vote(T.UNPAUSE, address(0), 0, stolen);
        set = activeSet();
        T.Sig[] memory us = stored(set, hub.actionDigest(u));
        vm.warp(block.timestamp + 48 hours - 1);
        vm.expectRevert(SvmBridgeHub.TooEarly.selector);
        vm.prank(vals[0].signer);
        hub.applyVote(u);
        vm.expectRevert(abi.encodeWithSelector(BridgeMinter.NotEnoughWeight.selector, 7500, 9000));
        vm.prank(relayer);
        minter.unpause(u, set, us);
    }
}

/// Weights 6699 / 1 / 3300, to test the pause threshold exactly.
contract PauseThresholdTest is BaseTest {
    function stakeTable() internal pure override returns (uint256[] memory s) {
        s = new uint256[](3);
        (s[0], s[1], s[2]) = (6699 * ONE, ONE, 3300 * ONE);
    }

    function test_6699cannot_6700can() public {
        T.ValidatorSet memory set = activeSet();
        uint256 n = vote(T.PAUSE, address(0), 0, who(0));
        assertFalse(hub.paused());
        T.Sig[] memory s = stored(set, hub.actionDigest(n));
        vm.expectRevert(abi.encodeWithSelector(BridgeMinter.NotEnoughWeight.selector, 6699, 6700));
        vm.prank(relayer);
        minter.pause(n, set, s);
        voteOpen(n, who(1));
        assertTrue(hub.paused());
        s = stored(set, hub.actionDigest(n));
        vm.prank(relayer);
        minter.pause(n, set, s);
        assertTrue(minter.paused());
    }
}

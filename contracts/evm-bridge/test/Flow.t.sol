// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import "./Base.t.sol";
import {IERC20Errors} from "@openzeppelin/contracts/interfaces/draft-IERC6093.sol";

contract FlowTest is BaseTest {
    function test_startState() public view {
        assertEq(activeSet().nonce, 1);
        assertEq(sets.weightIn(sets.activeHash(), vals[3].signer), 2499);
        assertEq(minter.setHash(), sets.activeHash());
        assertEq(wSTEEM.symbol(), "wSTEEM");
        assertEq(wSTEEM.name(), "Wrapped STEEM");
        assertEq(wSBD.symbol(), "wSBD");
        assertEq(wSBD.decimals(), 18);
        assertTrue(minter.isRelayer(relayer));
        assertEq(uint8(statusOf(relayer)), uint8(SvmBridgeHub.RelayerStatus.Listed));
    }

    /// @dev What the oracles read, in one request.
    function test_snapshot() public {
        sendOut(T.STEEM, bob, 10 * ONE);
        sendOut(T.SBD, bob, 2 * ONE);
        vm.startPrank(bob);
        minter.returnTokens(T.STEEM, 3 * ONE, alice);
        minter.returnTokens(T.STEEM, 4 * ONE, alice);
        vm.stopPrank();
        uint256[] memory nonces = new uint256[](2);
        nonces[0] = vote(T.SET_MIN_AMOUNT, T.assetTarget(T.STEEM), 2 * ONE, who(0, 1, 2));
        nonces[1] = 99;
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory sigs = stored(set, hub.actionDigest(nonces[0]));
        vm.prank(relayer);
        minter.queueSetting(nonces[0], T.SET_MIN_AMOUNT, T.assetTarget(T.STEEM), 2 * ONE, set, sigs);

        BridgeMinter.Snapshot memory s = minter.snapshot(2, 0, 50, nonces);
        assertEq(s.setNonce, 1);
        assertEq(s.setHash, minter.setHash());
        assertEq(s.assets.length, 3);
        assertEq(s.assets[0].amount, 3 * ONE);
        assertEq(s.assets[1].amount, 2 * ONE);
        assertEq(s.assets[1].token, address(wSBD));
        assertEq(s.returned.length, 1);
        assertEq(s.returned[0].amount, 4 * ONE);
        assertEq(s.deliveries.length, 2);
        assertEq(s.deliveries[1].asset, T.SBD);
        assertEq(s.actions[0].relayer, relayer);
        assertEq(s.actions[0].nonce, nonces[0]);
        assertEq(s.actions[1].relayer, address(0));
        assertEq(minter.snapshot(1, 1, 1, nonces).returned.length, 1);
        assertEq(minter.snapshot(3, 2, 50, nonces).deliveries.length, 0);
    }

    function test_steemRoundTrip() public {
        uint256 before = alice.balance;
        uint256 id = outSteem(alice, bob, 100 * ONE, 3 * ONE);
        assertEq(id, 1);
        assertEq(before - alice.balance, 103 * ONE);
        assertEq(custody.locked(T.STEEM), 100 * ONE);
        assertEq(custody.fees(), 3 * ONE);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        assertEq(wSTEEM.balanceOf(bob), 100 * ONE);
        backed();
        confirmDelivery(id, who(0, 1, 2));
        assertTrue(hub.withdrawal(id).delivered);
        assertEq(infoOf(relayer).owed, 3 * ONE);
        vm.prank(vals[0].signer);
        hub.claimFees(relayer);
        assertEq(relayer.balance, 3 * ONE);
        assertEq(custody.fees(), 0);

        vm.prank(bob);
        uint256 number = minter.returnTokens(T.STEEM, 40 * ONE, alice);
        assertEq(number, 1);
        assertEq(wSTEEM.balanceOf(bob), 60 * ONE);
        confirmReturn(1, who(0, 1, 3)); // 7499
        assertEq(hub.returnState(address(minter), 1).finalizedAt, 0);
        vm.expectRevert(SvmBridgeHub.Unknown.selector);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        confirmReturn(1, who(4)); // 7500
        SvmBridgeHub.ReturnState memory r = hub.returnState(address(minter), 1);
        assertGt(r.finalizedAt, 0);
        assertEq(r.finalizedBy, vals[4].signer);
        before = alice.balance;
        vm.prank(vals[4].signer);
        hub.payOut(address(minter), 1);
        assertEq(alice.balance - before, 40 * ONE);
        assertEq(custody.locked(T.STEEM), 60 * ONE);
        assertEq(wSTEEM.totalSupply(), 60 * ONE);
        backed();
    }

    function test_sbdRoundTrip() public {
        uint256 before = sbd.balanceOf(alice);
        uint256 id = outSbd(alice, bob, 20 * ONE, ONE);
        assertEq(custody.locked(T.SBD), 20 * ONE);
        assertEq(custody.fees(), ONE);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        assertEq(wSBD.balanceOf(bob), 20 * ONE);
        assertEq(wSTEEM.totalSupply(), 0);
        vm.prank(bob);
        minter.returnTokens(T.SBD, 20 * ONE, alice);
        confirmReturn(1, who(0, 1, 2));
        vm.prank(alice); // the recipient can pay itself out, as a backup
        hub.payOut(address(minter), 1);
        assertEq(sbd.balanceOf(alice), before);
        assertEq(custody.locked(T.SBD), 0);
        backed();
    }

    function test_deliverNeeds7500() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.ValidatorSet memory set = activeSet();
        bytes32 d = hub.withdrawalDigest(id);
        T.Sig[] memory low = bundle(set, d, who(0, 1, 3));
        vm.expectRevert(abi.encodeWithSelector(BridgeMinter.NotEnoughWeight.selector, 7499, 7500));
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, low);
        T.Sig[] memory enough = bundle(set, d, who(0, 1, 3, 4));
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, enough);
        assertEq(wSTEEM.balanceOf(bob), 10 * ONE);
    }

    function test_readyAt7500Only() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        signWithdrawal(id, who(0, 1, 3));
        (,, uint64 at) = hub.signaturesOf(hub.withdrawalDigest(id));
        assertEq(at, 0);
        signWithdrawal(id, who(4));
        (,, at) = hub.signaturesOf(hub.withdrawalDigest(id));
        assertEq(at, block.timestamp);
    }

    function test_secondDeliveryFails() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.withdrawalDigest(id));
        uint256 g = gasleft();
        vm.expectRevert(BridgeMinter.AlreadyDelivered.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        assertLt(g - gasleft(), 60_000, "the loser should waste little gas");
    }

    function test_sameSignerCantCountTwice() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory one = bundle(set, hub.withdrawalDigest(id), who(0));
        T.Sig[] memory s = new T.Sig[](3);
        (s[0], s[1], s[2]) = (one[0], one[0], one[0]);
        vm.expectRevert(BridgeMinter.BadSignatureOrder.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
    }

    function test_changedFieldsFail() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = bundle(set, hub.withdrawalDigest(id), who(0, 1, 2));
        vm.startPrank(relayer);
        vm.expectRevert(T.BadSignature.selector);
        minter.deliver(id, T.STEEM, alice, 10 * ONE, set, s);
        vm.expectRevert(T.BadSignature.selector);
        minter.deliver(id, T.STEEM, bob, 11 * ONE, set, s);
        vm.expectRevert(T.BadSignature.selector);
        minter.deliver(id, T.SBD, bob, 10 * ONE, set, s);
        vm.expectRevert(T.BadSignature.selector);
        minter.deliver(id + 1, T.STEEM, bob, 10 * ONE, set, s);
        set.weights[0] += 1;
        vm.expectRevert(BridgeMinter.WrongSet.selector);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        vm.stopPrank();
    }

    function test_signatureUselessOnOtherChainOrContract() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = bundle(set, hub.withdrawalDigest(id), who(0, 1, 2));
        uint256[3] memory delays = [uint256(1), 1, 1];
        vm.chainId(REMOTE);
        BridgeMinter otherContract =
            new BridgeMinter(set, address(hub), address(custody), LOCAL, address(0), firstTokens(), delays);
        uint256 n = hub.actionCount() + 1;
        bytes32 join = T.digest(otherContract.domainSeparator(), T.hashAction(n, T.ADD_RELAYER, relayer, 0));
        otherContractRelayer(otherContract, n, set, bundle(set, join, who(0, 1, 2)));
        vm.expectRevert(T.BadSignature.selector);
        vm.prank(relayer);
        otherContract.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        assertTrue(otherContract.domainSeparator() != minter.domainSeparator());
        assertTrue(T.minterDomain(97, address(minter)) != minter.domainSeparator());
    }

    function otherContractRelayer(BridgeMinter m, uint256 n, T.ValidatorSet memory set, T.Sig[] memory s) internal {
        vm.prank(relayer);
        m.addRelayer(n, relayer, set, s);
    }

    function test_highSRefused() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = bundle(set, hub.withdrawalDigest(id), who(0, 1, 2));
        s[0].s = bytes32(0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141 - uint256(s[0].s));
        s[0].v = s[0].v == 27 ? 28 : 27;
        vm.expectRevert(T.BadSignature.selector);
        vm.prank(relayer);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
    }

    function test_payoutOnceAndOnlyByValidatorOrRecipient() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 50 * ONE, alice);
        confirmReturn(1, who(0, 1, 2));
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        vm.prank(bob);
        hub.payOut(address(minter), 1);
        vm.prank(vals[1].signer);
        hub.payOut(address(minter), 1);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[2].signer);
        hub.payOut(address(minter), 1);
    }

    /// A recipient that refuses STEEM only blocks its own payout, not the confirmation or other people's.
    function test_badRecipientBlocksOnlyItself() public {
        Rejecter bad = new Rejecter();
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.startPrank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, address(bad));
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        vm.stopPrank();
        confirmReturn(1, who(0, 1, 2));
        confirmReturn(2, who(0, 1, 2));
        vm.expectRevert(SvmBridgeCustody.TransferFailed.selector);
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        uint256 before = alice.balance;
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 2);
        assertEq(alice.balance - before, 10 * ONE);
        assertEq(custody.locked(T.STEEM), 90 * ONE);
    }

    /// Different facts for one return number are counted apart, so a lie can't borrow honest votes.
    function test_conflictingFactsCountApart() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        SvmBridgeHub.ReturnFact[] memory lie = returnFact(1);
        lie[0].to = bob;
        vm.prank(vals[0].signer);
        hub.confirmReturns(lie);
        vm.prank(vals[1].signer);
        hub.confirmReturns(lie);
        confirmReturn(1, who(2, 3, 4));
        assertEq(hub.returnState(address(minter), 1).finalizedAt, 0);
        confirmReturn(1, who(0, 1));
        assertEq(hub.returnState(address(minter), 1).to, alice);
    }

    function test_doubleConfirmRefused() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        confirmReturn(1, who(0));
        SvmBridgeHub.ReturnFact[] memory f = returnFact(1);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(vals[0].signer);
        hub.confirmReturns(f);
    }

    function test_strangersCantReport() public {
        sendOut(T.STEEM, bob, 100 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, 10 * ONE, alice);
        SvmBridgeHub.ReturnFact[] memory f = returnFact(1);
        SvmBridgeHub.CarriedFact[] memory c = new SvmBridgeHub.CarriedFact[](1);
        c[0] = SvmBridgeHub.CarriedFact(1, bob);
        uint256[] memory ids = new uint256[](1);
        ids[0] = 1;
        T.Sig[] memory s = new T.Sig[](1);
        bytes32 h = sets.activeHash();
        vm.startPrank(bob);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.confirmReturns(f);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.signWithdrawals(ids, s);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.signAction(99, T.PAUSE, address(0), 0, s[0]);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.startSetUpdate();
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.registerRelayer(0, bob);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.leaveRelayer();
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.dropRelayer(relayer);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.applyVote(1);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.describeRpc("evil", "https://evil.example");
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        hub.confirmSetUpdate(h, bob);
        vm.expectRevert(SvmBridgeHub.OnlyGov.selector);
        hub.retire();
        vm.expectRevert(SvmBridgeSets.OnlyHub.selector);
        sets.start();
        vm.expectRevert(SvmBridgeSets.OnlyHub.selector);
        sets.propose();
        vm.expectRevert(SvmBridgeSets.OnlyHub.selector);
        sets.activate(h);
        vm.expectRevert(SvmBridgeRpcs.OnlyHub.selector);
        rpcs.setActive(0, true);
        vm.expectRevert(SvmBridgeRpcs.OnlyHub.selector);
        rpcs.describe("evil", "https://evil.example");
        vm.stopPrank();
        SvmBridgeHub.CarriedFact[] memory unknown = new SvmBridgeHub.CarriedFact[](1);
        unknown[0] = SvmBridgeHub.CarriedFact(outSteem(alice, bob, ONE, 0), bob);
        vm.expectRevert(SvmBridgeHub.NotValidator.selector);
        vm.prank(bob);
        hub.confirmDeliveries(unknown);
    }

    function test_strangersCantTouchCustody() public {
        vm.deal(bob, 10 * ONE);
        vm.startPrank(bob);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.lock{value: 1}(0, bob, 1, 0);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.release(0, bob, 1);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.payFee(bob, 1);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.addFees{value: 1}();
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.setCap(0, 1);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.setDailyLimit(0, 1);
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.cancelRaises();
        vm.expectRevert(SvmBridgeCustody.OnlyController.selector);
        custody.addAsset(7, address(sbd), true, 1, 1);
        vm.expectRevert(SvmBridgeTokens.OnlyHub.selector);
        tokens.list(0);
        vm.expectRevert(SvmBridgeTokens.OnlyHub.selector);
        tokens.setOpen(0, false);
        vm.expectRevert(SvmBridgeTokens.OnlyHub.selector);
        tokens.setMinAmount(0, 1);
        T.Token memory t = firstTokens()[1];
        vm.expectRevert(SvmBridgeTokens.NotValidator.selector);
        tokens.describe(t);
        vm.expectRevert(SvmBridgeCustody.OnlyGov.selector);
        custody.setController(bob);
        (bool ok,) = address(custody).call{value: 1}("");
        assertFalse(ok, "custody must not take stray STEEM");
        vm.stopPrank();
    }

    /// On BNB the public can only send tokens to SteemVM.
    function test_strangersOnMinter() public {
        T.ValidatorSet memory set = activeSet();
        uint256 id = outSteem(alice, bob, 10 * ONE, 0);
        T.Sig[] memory s = bundle(set, hub.withdrawalDigest(id), who(0, 1, 2));
        vm.startPrank(bob);
        bytes4 no = BridgeMinter.OnlyRelayer.selector;
        vm.expectRevert(no);
        minter.deliver(id, T.STEEM, bob, 10 * ONE, set, s);
        vm.expectRevert(no);
        minter.updateValidatorSet(set, set, s);
        vm.expectRevert(no);
        minter.queueSetting(9, T.SET_CAP, address(0), 1, set, s);
        vm.expectRevert(no);
        minter.addToken(9, 3, firstTokens()[0], set, s);
        vm.expectRevert(BridgeMinter.OnlyPrevious.selector);
        minter.adopt();
        vm.expectRevert(BridgeVault.OnlyController.selector);
        vault.lock(address(sbd), alice, 1);
        vm.expectRevert(BridgeVault.OnlyController.selector);
        vault.release(address(sbd), bob, 1);
        vm.expectRevert(BridgeVault.OnlyController.selector);
        vault.setController(bob);
        vm.expectRevert(BridgeVault.OnlyController.selector);
        vault.createWrapped(9, "x", "x", 18);
        vm.expectRevert(no);
        minter.applySetting(9);
        vm.expectRevert(no);
        minter.migrate(9, address(this), set, s);
        vm.expectRevert(no);
        minter.pause(9, set, s);
        vm.expectRevert(no);
        minter.unpause(9, set, s);
        vm.expectRevert(no);
        minter.removeRelayer(9, relayer, set, s);
        vm.expectRevert(no);
        minter.addRelayer(9, alice, set, s);
        vm.expectRevert(T.BadSignature.selector); // may carry its own approval, but has none
        minter.addRelayer(9, bob, set, s);
        vm.expectRevert(WrappedToken.OnlyMinter.selector);
        wSTEEM.mint(bob, 1);
        vm.expectRevert(WrappedToken.OnlyMinter.selector);
        wSTEEM.burn(alice, 1);
        vm.expectRevert(WrappedToken.OnlyMinter.selector);
        wSTEEM.setMinter(bob);
        vm.expectRevert(abi.encodeWithSelector(IERC20Errors.ERC20InsufficientBalance.selector, bob, 0, 5 * ONE));
        minter.returnTokens(T.STEEM, 5 * ONE, bob); // burns only the caller's own tokens
        vm.stopPrank();
    }

    function test_badRecipientsRefused() public {
        address[6] memory bad =
            [address(0), address(minter), address(wSTEEM), address(wSBD), address(wSHERPA), address(vault)];
        for (uint256 i; i < 6; ++i) {
            vm.expectRevert(SvmBridgeTokens.BadRecipient.selector);
            vm.prank(alice);
            hub.bridgeOut{value: 10 * ONE}(T.STEEM, bad[i], 10 * ONE, 0);
        }
        sendOut(T.STEEM, bob, 100 * ONE);
        address[5] memory badBack = [address(0), address(hub), address(custody), address(minter), address(wSTEEM)];
        for (uint256 i; i < 5; ++i) {
            vm.expectRevert(BridgeMinter.BadRecipient.selector);
            vm.prank(bob);
            minter.returnTokens(T.STEEM, 10 * ONE, badBack[i]);
        }
    }

    function test_amountRules() public {
        vm.startPrank(alice);
        vm.expectRevert(SvmBridgeTokens.BadAmount.selector);
        hub.bridgeOut{value: ONE - 1}(T.STEEM, bob, ONE - 1, 0); // dust
        vm.expectRevert(SvmBridgeTokens.BadAmount.selector);
        hub.bridgeOut{value: 5_001 * ONE}(T.STEEM, bob, 5_001 * ONE, 0); // could never be delivered
        vm.expectRevert(SvmBridgeCustody.BadAmount.selector);
        hub.bridgeOut{value: 10 * ONE}(T.STEEM, bob, 10 * ONE, 1); // fee not sent
        vm.expectRevert(SvmBridgeTokens.BadToken.selector);
        hub.bridgeOut{value: 10 * ONE}(3, bob, 10 * ONE, 0); // no such asset
        vm.stopPrank();
    }

    function test_raiseFee() public {
        uint256 id = outSteem(alice, bob, 10 * ONE, ONE);
        vm.prank(alice);
        hub.raiseRelayFee{value: 2 * ONE}(id);
        assertEq(hub.withdrawal(id).fee, 3 * ONE);
        signWithdrawal(id, who(0, 1, 2));
        deliver(id);
        confirmDelivery(id, who(0, 1, 2));
        assertEq(infoOf(relayer).owed, 3 * ONE);
        vm.expectRevert(SvmBridgeHub.AlreadyDone.selector);
        vm.prank(alice);
        hub.raiseRelayFee{value: ONE}(id);
    }

    function testFuzz_roundTrip(uint256 amount, uint256 back) public {
        amount = bound(amount, ONE, 5_000 * ONE);
        back = bound(back, ONE, amount);
        sendOut(T.STEEM, bob, amount);
        vm.prank(bob);
        minter.returnTokens(T.STEEM, back, alice);
        confirmReturn(1, who(0, 1, 2));
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1);
        assertEq(custody.locked(T.STEEM), amount - back);
        assertEq(wSTEEM.totalSupply(), amount - back);
        backed();
    }
}

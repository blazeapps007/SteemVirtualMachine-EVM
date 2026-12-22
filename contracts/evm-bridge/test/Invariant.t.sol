// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import "./Base.t.sol";

/// Random mixes of transfers both ways, returns, payouts, repeats, stake changes, limits and time.
/// However they interleave, minted must never exceed locked and custody must hold what it owes.
contract InvariantTest is BaseTest {
    uint256 public delivered;
    uint256 public paidOut;
    uint256[] openIds;
    uint256 confirmed;

    function setUp() public override {
        super.setUp();
        bytes4[] memory f = new bytes4[](7);
        f[0] = this.doOut.selector;
        f[1] = this.doDeliver.selector;
        f[2] = this.doReturn.selector;
        f[3] = this.doConfirm.selector;
        f[4] = this.doPay.selector;
        f[5] = this.doTime.selector;
        f[6] = this.doLimit.selector;
        targetSelector(FuzzSelector(address(this), f));
        targetContract(address(this));
    }

    function doOut(uint256 amount, bool useSbd, uint256 fee) public {
        fee = bound(fee, 0, 5 * ONE);
        if (useSbd) openIds.push(outSbd(alice, bob, bound(amount, ONE / 10, 50 * ONE), fee));
        else openIds.push(outSteem(alice, bob, bound(amount, ONE, 5_000 * ONE), fee));
    }

    function doDeliver(uint256 pick) public {
        if (openIds.length == 0) return;
        uint256 id = openIds[pick % openIds.length]; // may already be delivered: must then fail
        if (!minter.delivered(id)) {
            (address[] memory signers,,) = hub.signaturesOf(hub.withdrawalDigest(id));
            if (signers.length == 0) signWithdrawal(id, who(0, 1, 2));
        }
        deliver(id);
        ++delivered;
        confirmDelivery(id, who(0, 1, 2));
    }

    function doReturn(uint256 amount, bool useSbd) public {
        WrappedToken t = useSbd ? wSBD : wSTEEM;
        uint256 have = t.balanceOf(bob);
        amount = bound(amount, useSbd ? ONE / 10 : ONE, useSbd ? 50 * ONE : 5_000 * ONE);
        if (amount > have) return;
        vm.prank(bob);
        minter.returnTokens(useSbd ? T.SBD : T.STEEM, amount, alice);
    }

    function doConfirm() public {
        if (confirmed == minter.returnCount()) return;
        confirmReturn(++confirmed, who(0, 1, 2));
    }

    function doPay(uint256 pick) public {
        if (confirmed == 0) return;
        vm.prank(vals[0].signer);
        hub.payOut(address(minter), 1 + pick % confirmed); // may repeat: must then fail
        ++paidOut;
    }

    function doTime(uint256 t) public {
        vm.warp(block.timestamp + bound(t, 1 minutes, 30 hours));
    }

    function doLimit(uint256 value, bool useCap) public {
        value = bound(value, 1_000 * ONE, 30_000 * ONE);
        uint256 n = vote(useCap ? T.SET_CAP : T.SET_DAILY_LIMIT, address(0), value, who(0, 1, 2));
        vm.prank(vals[0].signer);
        hub.applyVote(n);
    }

    function invariant_alwaysBacked() public view {
        backed();
        uint256 fees = hub.rewardPool();
        (address[] memory list, SvmBridgeHub.RelayerInfo[] memory infos) = hub.relayers();
        for (uint256 i; i < list.length; ++i) {
            fees += infos[i].owed;
        }
        for (uint256 i = 1; i <= custody.lastId(); ++i) {
            SvmBridgeHub.Withdrawal memory w = hub.withdrawal(i);
            if (!w.delivered) fees += w.fee;
        }
        assertEq(custody.fees(), fees, "fees don't add up");
    }

    function afterInvariant() public view {
        assertGe(delivered + paidOut + custody.lastId(), 1); // the run did something
    }
}

// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

import "./Base.t.sol";

/// The token list: SHERPA from the start, and tokens from either chain added by vote.
contract TokensTest is BaseTest {
    MockToken usdt;
    MockToken extra;

    function setUp() public override {
        super.setUp();
        usdt = new MockToken("Tether USD", "USDT", 6); // on BNB
        usdt.mint(alice, 1_000_000e6);
        extra = new MockToken("Extra", "XTR", 8); // on SteemVM
        extra.mint(alice, 1_000e8);
    }

    function usdtRow() internal view returns (T.Token memory) {
        return T.Token(REMOTE, address(usdt), 6, "Tether USD", "USDT", 10_000e6, 2_000e6, 1e6);
    }

    function extraRow() internal view returns (T.Token memory) {
        return T.Token(LOCAL, address(extra), 8, "Extra", "XTR", 500e8, 100e8, 1e8);
    }

    function describe(T.Token memory t) internal returns (uint32) {
        vm.prank(vals[0].signer);
        return tokens.describe(t);
    }

    function deposit(uint32 id, uint256 amount, address to) internal returns (uint256 number) {
        vm.startPrank(alice);
        usdt.approve(address(vault), amount);
        number = minter.depositTokens(id, amount, to);
        vm.stopPrank();
    }

    function setOpen(uint32 id, bool open) internal returns (uint256 n) {
        n = vote(T.SET_TOKEN_OPEN, T.assetTarget(id), open ? 1 : 0, who(0, 1, 2));
        carry(n);
        vm.prank(vals[0].signer);
        hub.applyVote(n);
    }

    // -- the first tokens

    function test_firstTokens() public view {
        SvmBridgeTokens.Listed[] memory l = tokens.listed();
        assertEq(l.length, 3);
        for (uint32 i; i < 3; ++i) {
            assertEq(l[i].asset, i);
            assertTrue(l[i].row.open);
            assertEq(l[i].row.remoteToken, minter.tokenOf(i), "predicted address");
            assertEq(l[i].row.info.cap, custody.capOf(i));
            assertEq(l[i].row.info.cap, minter.assetInfo(i).cap);
        }
        assertEq(tokens.remoteVault(), address(vault));
        assertEq(wSHERPA.symbol(), "wSHERPA");
        assertEq(wSHERPA.name(), "SteemVM Sherpa");
        assertEq(l[2].row.svmToken, address(sherpa));
        assertEq(wSHERPA.minter(), address(minter));
    }

    /// @dev The names holders see. Permit signatures use them too.
    function test_firstTokenNames() public view {
        assertEq(wSTEEM.name(), "SteemVM STEEM");
        assertEq(wSTEEM.symbol(), "wSTEEM");
        assertEq(wSTEEM.decimals(), 18);
        assertEq(wSBD.name(), "SteemVM Steem Backed Dollars");
        assertEq(wSBD.symbol(), "wSBD");
        assertEq(wSBD.decimals(), 18);
        assertEq(wSHERPA.name(), "SteemVM Sherpa");
        assertEq(wSHERPA.symbol(), "wSHERPA");
        assertEq(wSHERPA.decimals(), 18);
        WrappedToken[3] memory w = [wSTEEM, wSBD, wSHERPA];
        for (uint256 i; i < 3; ++i) {
            (, string memory domainName,,,,,) = w[i].eip712Domain();
            assertEq(domainName, w[i].name());
        }
    }

    /// @dev A permit label holds 31 bytes. A longer name must not stop a listing that validators voted for.
    function test_longTokenNames() public {
        T.Token[4] memory t = [extraRow(), usdtRow(), extraRow(), usdtRow()];
        t[0].name = "12345678901234567890123"; // 31 bytes with "SteemVM "
        t[1].name = "123456789012345678901234"; // 32
        t[2].name = "1234567890123456789012345678901234567890123456789012345678901234"; // 64, the most allowed
        t[2].token = address(new MockToken("Long", "LONG", 8));
        t[3].name = t[2].name;
        t[3].symbol = "SIXTEENCHARACTER";
        t[3].token = address(new MockToken("Long", "LONG", 6));
        for (uint256 i; i < 4; ++i) {
            uint32 id = addToken(t[i]);
            SvmBridgeTokens.Row memory r = tokens.token(id);
            WrappedToken w = WrappedToken(t[i].chainId == REMOTE ? r.svmToken : r.remoteToken);
            assertEq(w.name(), string.concat("SteemVM ", t[i].name));
            (, string memory label,,,,,) = w.eip712Domain();
            assertEq(label, i == 0 ? w.name() : w.symbol());
            if (t[i].chainId != REMOTE) assertEq(address(w), minter.tokenOf(id), "predicted address");

            (address owner, uint256 key) = makeAddrAndKey("permit owner");
            bytes32 permitHash = keccak256(
                abi.encode(
                    keccak256("Permit(address owner,address spender,uint256 value,uint256 nonce,uint256 deadline)"),
                    owner, bob, 5, 0, block.timestamp
                )
            );
            (uint8 v, bytes32 rr, bytes32 ss) =
                vm.sign(key, keccak256(abi.encodePacked(hex"1901", w.DOMAIN_SEPARATOR(), permitHash)));
            w.permit(owner, bob, 5, block.timestamp, v, rr, ss);
            assertEq(w.allowance(owner, bob), 5);
        }
    }

    function test_sherpaRoundTrip() public {
        sendOut(T.SHERPA, bob, 250_000 * ONE);
        assertEq(wSHERPA.balanceOf(bob), 250_000 * ONE);
        assertEq(sherpa.balanceOf(address(custody)), 250_000 * ONE);
        vm.prank(bob);
        minter.returnTokens(T.SHERPA, 100_000 * ONE, bob);
        confirmReturn(1, who(0, 1, 2));
        pay(1);
        assertEq(sherpa.balanceOf(bob), 100_000 * ONE);
        assertEq(custody.locked(T.SHERPA), wSHERPA.totalSupply());
        // Its limits are its own.
        assertEq(custody.netReleased(T.STEEM), 0);
        backed();
    }

    function test_firstListMustMatchCustody() public {
        T.Token[] memory l = firstTokens();
        l[2].cap += 1;
        vm.expectRevert(SvmBridgeTokens.BadToken.selector);
        new SvmBridgeTokens(address(hub), custody, REMOTE, address(minter), l);
        l = firstTokens();
        l[2].token = address(extra);
        vm.expectRevert(SvmBridgeTokens.BadToken.selector);
        new SvmBridgeTokens(address(hub), custody, REMOTE, address(minter), l);
    }

    // -- a token from SteemVM

    function test_listTokenFromSteemVM() public {
        uint32 id = describe(extraRow());
        assertEq(id, 3);
        assertFalse(tokens.isListed(id));
        uint256 h = uint256(T.tokenHash(extraRow()));
        uint256 n = vote(T.ADD_TOKEN, T.assetTarget(id), h, who(0, 1, 3)); // 7499
        assertEq(hub.action(n).passedAt, 0);
        voteOne(n, T.ADD_TOKEN, T.assetTarget(id), h, 4); // 7500
        assertGt(hub.action(n).passedAt, 0);
        vm.expectRevert(SvmBridgeTokens.BadToken.selector); // not before BNB has it
        vm.prank(alice);
        hub.bridgeOut(id, bob, 10e8, 0);
        carry(n);
        confirmAction(n, relayer, who(0, 1, 2));

        SvmBridgeTokens.Row memory r = tokens.token(id);
        assertTrue(r.listed && r.open);
        assertEq(r.remoteToken, minter.tokenOf(id));
        WrappedToken w = WrappedToken(r.remoteToken);
        assertEq(w.symbol(), "wXTR");
        assertEq(w.decimals(), 8);
        sendOut(id, bob, 100e8);
        assertEq(w.balanceOf(bob), 100e8);
        vm.prank(bob);
        minter.returnTokens(id, 40e8, bob);
        confirmReturn(1, who(0, 1, 2));
        pay(1);
        assertEq(extra.balanceOf(bob), 40e8);
        backed();
    }

    // -- a token from BNB

    function test_listTokenFromBNB() public {
        uint32 id = addToken(usdtRow());
        assertEq(minter.tokenOf(id), address(usdt));
        WrappedToken w = WrappedToken(tokens.token(id).svmToken);
        assertEq(w.symbol(), "wUSDT");
        assertEq(w.decimals(), 6);
        assertEq(w.minter(), address(custody));

        uint256 number = deposit(id, 500e6, bob);
        assertEq(vault.locked(address(usdt)), 500e6);
        assertEq(w.totalSupply(), 0); // not before 7500 confirmed it
        confirmReturn(number, who(0, 1, 2));
        pay(number);
        assertEq(w.balanceOf(bob), 500e6);
        backed();

        // Back home: burned here without an approval, released there.
        vm.prank(bob);
        uint256 out = hub.bridgeOut(id, alice, 200e6, 0);
        assertEq(w.totalSupply(), 300e6);
        uint256 had = usdt.balanceOf(alice);
        signWithdrawal(out, who(0, 1, 2));
        deliver(out);
        confirmDelivery(out, who(0, 1, 2));
        assertEq(usdt.balanceOf(alice) - had, 200e6);
        assertEq(vault.locked(address(usdt)), 300e6);
        backed();

        BridgeMinter.Snapshot memory s = minter.snapshot(1, 0, 10, new uint256[](0));
        assertEq(s.assets[3].amount, 300e6);
        assertEq(s.assets[3].token, address(usdt));
    }

    function test_eachFunctionOnlyForItsTokens() public {
        uint32 id = addToken(usdtRow());
        vm.startPrank(alice);
        vm.expectRevert(BridgeMinter.BadAsset.selector);
        minter.returnTokens(id, 5e6, bob);
        vm.expectRevert(BridgeMinter.BadAsset.selector);
        minter.depositTokens(T.SHERPA, 500 * ONE, bob);
        vm.expectRevert(BridgeMinter.BadAsset.selector);
        minter.depositTokens(77, 500 * ONE, bob);
        vm.stopPrank();
    }

    function test_vaultLimits() public {
        uint32 id = addToken(usdtRow());
        vm.expectRevert(BridgeMinter.BadAmount.selector);
        minter.depositTokens(id, 2_001e6, bob); // could never be paid out in a day
        for (uint256 i; i < 5; ++i) {
            deposit(id, 2_000e6, bob);
        }
        vm.expectRevert(BridgeMinter.CapExceeded.selector);
        minter.depositTokens(id, 1e6, bob);
        // SteemVM mints at most a day's limit, net.
        confirmReturn(1, who(0, 1, 2));
        confirmReturn(2, who(0, 1, 2));
        pay(1);
        vm.expectRevert(SvmBridgeCustody.DailyLimitExceeded.selector);
        pay(2);
        vm.warp(block.timestamp + 25 hours);
        pay(2);
        backed();
    }

    function test_feeOnTransferRefused() public {
        uint32 id = addToken(usdtRow());
        usdt.setFee(true);
        vm.startPrank(alice);
        usdt.approve(address(vault), 100e6);
        vm.expectRevert(BridgeVault.BadAmount.selector);
        minter.depositTokens(id, 100e6, bob);
        sherpa.setFee(true);
        sherpa.approve(address(custody), 500 * ONE);
        vm.expectRevert(SvmBridgeCustody.BadAmount.selector);
        hub.bridgeOut(T.SHERPA, bob, 500 * ONE, 0);
        vm.stopPrank();
    }

    // -- closing

    /// Closing stops new transfers away from home. Everything on its way, and the way home, goes on.
    function test_closeSherpa() public {
        sendOut(T.SHERPA, bob, 1_000 * ONE);
        uint256 waiting = outToken(T.SHERPA, alice, bob, 500 * ONE, 0);
        setOpen(T.SHERPA, false);
        vm.startPrank(alice);
        sherpa.approve(address(custody), 500 * ONE);
        vm.expectRevert(SvmBridgeTokens.Closed.selector);
        hub.bridgeOut(T.SHERPA, bob, 500 * ONE, 0);
        vm.stopPrank();
        signWithdrawal(waiting, who(0, 1, 2));
        deliver(waiting);
        vm.prank(bob);
        minter.returnTokens(T.SHERPA, 1_500 * ONE, alice);
        confirmReturn(1, who(0, 1, 2));
        pay(1);
        assertEq(custody.locked(T.SHERPA), 0);
        setOpen(T.SHERPA, true);
        sendOut(T.SHERPA, bob, 500 * ONE);
        backed();
    }

    function test_closeTokenFromBNB() public {
        uint32 id = addToken(usdtRow());
        deposit(id, 500e6, bob);
        confirmReturn(1, who(0, 1, 2));
        uint256 n = setOpen(id, false);
        vm.expectRevert(BridgeMinter.Closed.selector);
        minter.depositTokens(id, 100e6, bob);
        pay(1);
        vm.prank(bob);
        uint256 out = hub.bridgeOut(id, alice, 500e6, 0);
        signWithdrawal(out, who(0, 1, 2));
        deliver(out);
        assertEq(vault.locked(address(usdt)), 0);
        // Reopened, the old vote can't close it again.
        setOpen(id, true);
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        this.carryExternal(n);
    }

    function carryExternal(uint256 n) external {
        carry(n);
    }

    function test_noVoteWithoutChange() public {
        vm.expectRevert(SvmBridgeHub.NoChange.selector);
        this.voteExternal(T.SET_TOKEN_OPEN, T.assetTarget(T.SHERPA), 1);
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        this.voteExternal(T.SET_TOKEN_OPEN, T.assetTarget(T.SHERPA), 2);
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        this.voteExternal(T.SET_CAP, address(uint160(uint256(1 << 32))), 1); // would be asset 0 if cut to 32 bits
    }

    function voteExternal(uint8 kind, address target, uint256 value) external {
        voteOne(hub.actionCount() + 1, kind, target, value, 0);
    }

    // -- what can't be listed

    function test_badDescriptions() public {
        T.Token memory t = extraRow();
        t.decimals = 18; // the contract says 8
        refuse(t);
        t = extraRow();
        t.token = bob; // no contract
        vm.prank(vals[0].signer);
        vm.expectRevert();
        tokens.describe(t);
        t = usdtRow();
        t.chainId = 1; // neither chain
        refuse(t);
        t = usdtRow();
        t.token = address(0);
        refuse(t);
        t = usdtRow();
        t.symbol = "";
        refuse(t);
        t = usdtRow();
        t.dailyLimit = t.cap + 1;
        refuse(t);
        refuse(firstTokens()[2]); // listed already
        t = usdtRow();
        t.token = address(wSHERPA); // a wrapped token of this bridge
        refuse(t);
        uint32 id = addToken(usdtRow());
        t = extraRow();
        (t.token, t.decimals) = (tokens.token(id).svmToken, 6);
        refuse(t);
    }

    function refuse(T.Token memory t) internal {
        vm.prank(vals[0].signer);
        vm.expectRevert(SvmBridgeTokens.BadToken.selector);
        tokens.describe(t);
    }

    /// The hash covers every field, so a relayer can't change what validators signed.
    function test_relayerCantChangeTheToken() public {
        uint32 id = describe(usdtRow());
        uint256 n = vote(T.ADD_TOKEN, T.assetTarget(id), uint256(T.tokenHash(usdtRow())), who(0, 1, 2));
        T.ValidatorSet memory set = activeSet();
        T.Sig[] memory s = stored(set, hub.actionDigest(n));
        T.Token memory t = usdtRow();
        t.cap *= 2;
        vm.chainId(REMOTE);
        vm.startPrank(relayer);
        vm.expectRevert(T.BadSignature.selector);
        minter.addToken(n, id, t, set, s);
        vm.expectRevert(T.BadSignature.selector);
        minter.addToken(n, id + 1, usdtRow(), set, s);
        minter.addToken(n, id, usdtRow(), set, s);
        vm.expectRevert(BridgeMinter.StaleNonce.selector);
        minter.addToken(n, id, usdtRow(), set, s);
        vm.stopPrank();
    }

    function test_voteNeedsTheDescribedHash() public {
        uint32 id = describe(usdtRow());
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        this.voteExternal(T.ADD_TOKEN, T.assetTarget(id), 1);
        vm.expectRevert(SvmBridgeHub.BadAction.selector);
        this.voteExternal(T.ADD_TOKEN, T.assetTarget(id + 1), uint256(T.tokenHash(usdtRow())));
    }

    /// BNB checks the real contract: a wrong number of decimals never gets listed.
    function test_wrongDecimalsStopOnBNB() public {
        T.Token memory t = usdtRow();
        t.decimals = 18;
        uint32 id = describe(t);
        uint256 n = vote(T.ADD_TOKEN, T.assetTarget(id), uint256(T.tokenHash(t)), who(0, 1, 2));
        vm.expectRevert(BridgeMinter.BadAsset.selector);
        this.carryExternal(n);
    }

    /// The same token described twice: whichever gets there first wins, the other is refused.
    function test_sameTokenTwice() public {
        T.Token memory a = usdtRow();
        T.Token memory b = usdtRow();
        b.cap /= 2;
        uint32 ia = describe(a);
        uint32 ib = describe(b);
        uint256 na = vote(T.ADD_TOKEN, T.assetTarget(ia), uint256(T.tokenHash(a)), who(0, 1, 2));
        uint256 nb = vote(T.ADD_TOKEN, T.assetTarget(ib), uint256(T.tokenHash(b)), who(0, 1, 2));
        carry(nb);
        vm.expectRevert(BridgeMinter.BadAsset.selector);
        this.carryExternal(na);
        confirmAction(nb, relayer, who(0, 1, 2));
        assertTrue(tokens.isListed(ib));
        assertFalse(tokens.isListed(ia));
        assertEq(custody.capOf(ib), b.cap);
    }

    function test_notListedWhilePaused() public {
        uint32 id = describe(usdtRow());
        uint256 n = vote(T.ADD_TOKEN, T.assetTarget(id), uint256(T.tokenHash(usdtRow())), who(0, 1, 2));
        carry(vote(T.PAUSE, address(0), 0, who(0, 1, 2)));
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        this.carryExternal(n);
        vm.warp(block.timestamp + 48 hours);
        carry(vote(T.UNPAUSE, address(0), 0, who(0, 1, 2)));
        carry(n);
        assertEq(minter.tokenOf(id), address(usdt));
    }

    // -- limits of a token added later

    function test_laterTokenLimits() public {
        uint32 id = addToken(extraRow());
        uint256 n = vote(T.SET_CAP, T.assetTarget(id), 900e8, who(0, 1, 2));
        carry(n);
        vm.prank(vals[0].signer);
        hub.applyVote(n);
        assertEq(custody.capOf(id), 500e8);
        carry(vote(T.PAUSE, address(0), 0, who(0, 1, 2))); // cancels the raise on both chains
        vm.warp(block.timestamp + 48 hours);
        assertEq(custody.capOf(id), 500e8);
        vm.expectRevert(BridgeMinter.IsPaused.selector);
        vm.prank(relayer);
        minter.applySetting(n);
    }
}

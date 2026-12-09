package types

import sdk "github.com/cosmos/cosmos-sdk/types"

// BurnAddress is the public burn address: 0x000000000000000000000000000000000000dEaD,
// steem1qqqqqqqqqqqqqqqqqqqqqqqqqqqqph4drjc8dh in bech32 (the same 20 bytes). It
// is an ordinary account that nobody holds a key for, so a plain MetaMask transfer, a
// Keplr send, an ERC-20 transfer of a native coin pair and a contract call can all pay
// it. Every EndBlock, SweepBlackHole moves whatever it holds into STEEMBLACKHOLE and
// burns it with the rest of the black hole's balance.
//
// The black hole itself can't be the public address: it is a module account, which
// x/bank blocks as a recipient and cosmos/evm refuses to credit from the EVM.
var BurnAddress = sdk.AccAddress(append(make([]byte, 18), 0xde, 0xad))

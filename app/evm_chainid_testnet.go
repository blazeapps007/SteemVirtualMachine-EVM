//go:build bridgetestnet

package app

// EVMChainID of the bridge testnet, a copy of mainnet state
// (contracts/evm-bridge/testnet). It must differ from mainnet's: otherwise a
// transaction signed on one would be valid on the other. Only a build with the
// bridgetestnet tag has it, and such a binary refuses to run mainnet.
const EVMChainID uint64 = 81631

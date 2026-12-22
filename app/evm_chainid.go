//go:build !bridgetestnet

package app

// EVMChainID is this chain's fixed EIP-155 chain ID. It is used both by the
// consensus-side chain config (cosmosChainIDToEVMChainID) and as the default
// for app.toml's [evm] evm-chain-id (cmd/steemvmd/cmd/config.go) — the
// JSON-RPC server reads the latter, so the two MUST agree or wallets get
// "incorrect chain-id" errors.
const EVMChainID uint64 = 81630

// Package evmbridge holds what every EVM-bridge oracle client shares: the
// contract ABIs and the test vectors (see docs/evm-bridge/SPEC.md).
package evmbridge

import _ "embed"

var (
	//go:embed abi/Hub.json
	HubABI []byte
	//go:embed abi/Votes.json
	VotesABI []byte
	//go:embed abi/Fees.json
	FeesABI []byte
	//go:embed abi/Sets.json
	SetsABI []byte
	//go:embed abi/Rpcs.json
	RpcsABI []byte
	//go:embed abi/Tokens.json
	TokensABI []byte
	//go:embed abi/Custody.json
	CustodyABI []byte
	//go:embed abi/Vault.json
	VaultABI []byte
	//go:embed abi/Minter.json
	MinterABI []byte
	//go:embed abi/Token.json
	TokenABI []byte
	//go:embed abi/Proxy.json
	ProxyABI []byte
	// Code has the SHA-256 of every upgradable contract's code, as built for this release.
	//go:embed code.json
	Code []byte
	// ProxyCode is the size and the SHA-256 of BridgeProxy's creation code.
	//go:embed proxy.json
	ProxyCode []byte
	// Published has the bridge of each chain by its EVM chain ID: the hub that every oracle of this release uses, and
	// the transactions that created its contracts. The deployment tool writes the entry.
	//go:embed published.json
	Published []byte
	//go:embed vectors.json
	Vectors []byte
)

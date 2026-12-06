package cmd

import (
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	cosmosevmkeyring "github.com/cosmos/evm/crypto/keyring"
	srvflags "github.com/cosmos/evm/server/flags"
	"github.com/spf13/cobra"
)

// A running node needs no account keys: consensus uses priv_validator_key.json, and
// commands that sign (tx, keys) are separate processes. So it gets an empty keyring.

// isNodeStart reports whether cmd is "steemvmd start".
func isNodeStart(cmd *cobra.Command) bool {
	return cmd.Name() == "start" && cmd.Parent() != nil && cmd.Parent() == cmd.Root()
}

// withoutNodeKeys replaces the context's keyring with an empty in-memory one.
func withoutNodeKeys(clientCtx client.Context) client.Context {
	return clientCtx.WithKeyring(keyring.NewInMemory(clientCtx.Codec, cosmosevmkeyring.Option()))
}

// defaultInsecureUnlockOff turns off upstream's default for nodes whose app.toml
// does not set allow-insecure-unlock.
func defaultInsecureUnlockOff(startCmd *cobra.Command) {
	if f := startCmd.Flags().Lookup(srvflags.JSONRPCAllowInsecureUnlock); f != nil {
		f.DefValue = "false"
		if err := f.Value.Set("false"); err != nil {
			panic(err)
		}
	}
}

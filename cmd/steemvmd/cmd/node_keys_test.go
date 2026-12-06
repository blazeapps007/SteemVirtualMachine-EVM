package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/cosmos/cosmos-sdk/server"
	cosmosevmhd "github.com/cosmos/evm/crypto/hd"
	srvflags "github.com/cosmos/evm/server/flags"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// A running node must hold no account key, even when its home has an unencrypted
// keyring that client.toml selects. Other commands still see the keys.
func TestNodeStartHasNoKeys(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config", "client.toml"),
		[]byte("chain-id = \"test\"\nkeyring-backend = \"test\"\noutput = \"text\"\nnode = \"tcp://localhost:26657\"\nbroadcast-mode = \"sync\"\n"), 0o600))

	keys := func(args ...string) []*keyring.Record {
		root := NewRootCmd()
		ctx := context.WithValue(context.Background(), client.ClientContextKey, &client.Context{})
		ctx = context.WithValue(ctx, server.ServerContextKey, server.NewDefaultContext())
		root.PersistentFlags().String(flags.FlagHome, home, "")
		root.PersistentFlags().String(flags.FlagLogLevel, "info", "")
		root.PersistentFlags().String(flags.FlagLogFormat, "plain", "")
		root.PersistentFlags().Bool("trace", false, "")
		var cmd *cobra.Command
		cmd, _, err := root.Find(args)
		require.NoError(t, err)
		cmd.SetContext(ctx)
		require.NoError(t, cmd.ParseFlags([]string{"--" + flags.FlagHome, home}))
		require.NoError(t, root.PersistentPreRunE(cmd, nil))

		clientCtx, err := client.GetClientQueryContext(cmd) // what "start" itself calls
		require.NoError(t, err)
		if args[0] == "keys" {
			_, _, err = clientCtx.Keyring.NewMnemonic("val", keyring.English, "m/44'/60'/0'/0/0", "", cosmosevmhd.EthSecp256k1)
			require.NoError(t, err)
		}
		list, err := clientCtx.Keyring.List()
		require.NoError(t, err)
		return list
	}

	require.Len(t, keys("keys", "list"), 1)
	require.Empty(t, keys("start"))
	require.DirExists(t, filepath.Join(home, "keyring-test"), "the key on disk is untouched")
}

func TestInsecureUnlockIsOffByDefault(t *testing.T) {
	start, _, err := NewRootCmd().Find([]string{"start"})
	require.NoError(t, err)
	on, err := start.Flags().GetBool(srvflags.JSONRPCAllowInsecureUnlock)
	require.NoError(t, err)
	require.False(t, on)
}

package evmbridge

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// An operator funds the bridge key from a wallet (0x) or with steemvmd (steem1).
func TestAddressCommandPrintsBothForms(t *testing.T) {
	op, err := crypto.ToECDSA(append(make([]byte, 31), 1))
	require.NoError(t, err)
	br, err := crypto.ToECDSA(append(make([]byte, 31), 2))
	require.NoError(t, err)
	var out strings.Builder
	require.NoError(t, Command(t.Context(), Config{OperatorKey: op, BridgeKey: br}, []string{"address"}, &out))
	require.Equal(t, "operator   0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf = steem10e0525sfrf53yh2aljmm3sn9jq5njk7lj48rdt\n"+
		"bridge key 0x2B5AD5c4795c026514f8317c7a215E218DcCD6cF = steem19dddt3retspx298cx9785g27yxxue4k009m4rm\n", out.String())
}

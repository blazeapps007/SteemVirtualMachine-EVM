//go:build !bridgetestnet

package app

import "testing"

// The normal build must always be mainnet's chain ID.
func TestEVMChainIDIsMainnet(t *testing.T) {
	if EVMChainID != 81630 {
		t.Fatalf("EVMChainID = %d, want 81630", EVMChainID)
	}
}

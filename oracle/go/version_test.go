package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The image validators get has to be the release this code calls itself.
func TestVersionIsTheComposeImage(t *testing.T) {
	compose, err := os.ReadFile("../../docker-compose.yml")
	require.NoError(t, err)
	require.Contains(t, string(compose), "${ORACLE_GO_IMAGE:-steemblazer/steemvm-oracle-go:"+version+"}")
}

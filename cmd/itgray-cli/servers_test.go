package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLatencyDoesNotIgnoreArguments(t *testing.T) {
	cmd, _, err := newServerCmd().Find([]string{"test-latency"})
	require.NoError(t, err)
	require.NoError(t, cmd.ValidateArgs(nil))
	require.NoError(t, cmd.ValidateArgs([]string{"demo"}))
	require.Error(t, cmd.ValidateArgs([]string{""}))
	require.Error(t, cmd.ValidateArgs([]string{"demo", "other"}))
}

package main

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHelpDoesNotLoadCredentials(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run(t.Context(), []string{"--help"}, &out, slog.New(slog.DiscardHandler), new(slog.LevelVar)))
	require.Contains(t, out.String(), "transfer login")
	require.Contains(t, out.String(), "INITIAL_SYNC=new (default)")
}

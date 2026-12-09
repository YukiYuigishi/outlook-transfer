package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestHelpDoesNotLoadCredentials(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--help"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "transfer login") {
		t.Fatal("missing login command")
	}
	if !strings.Contains(out.String(), "INITIAL_SYNC=new (default)") {
		t.Fatal("unexpected initial sync default in help")
	}
}

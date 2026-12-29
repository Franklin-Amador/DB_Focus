package server

import (
	"bufio"
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestWireValueFormat(t *testing.T) {
	for _, c := range []struct {
		val  interface{}
		oid  int32
		text string
	}{
		{1, 23, "1"},
		{3000000000, 20, "3000000000"},
		{-3000000000, 20, "-3000000000"},
		{1000000.0, 701, "1000000"},
		{3.5, 701, "3.5"},
		{"hola", 25, "hola"},
	} {
		if got := oidForValue(c.val); got != c.oid {
			t.Errorf("oidForValue(%v) = %d, want %d", c.val, got, c.oid)
		}
		if got := formatValue(c.val); got != c.text {
			t.Errorf("formatValue(%v) = %q, want %q", c.val, got, c.text)
		}
	}
}

func TestFieldSizeLimit(t *testing.T) {
	if err := checkFieldSize(100, 1000); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]int{{0, math.MaxInt32}, {math.MaxInt32 - 10, 100}} {
		if checkFieldSize(c[0], c[1]) == nil {
			t.Errorf("checkFieldSize(%d, %d) accepted an oversized field", c[0], c[1])
		}
	}
}

func TestOversizedMessageRejected(t *testing.T) {
	// A header announcing 64 MiB must fail before the payload is read.
	raw := []byte{'Q', 0x04, 0, 0, 4}
	rw := bufio.NewReadWriter(bufio.NewReader(bytes.NewReader(raw)), nil)
	if _, _, err := readMessage(rw); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("got %v", err)
	}
}

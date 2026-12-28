package server

import "testing"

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

package executor

import (
	"testing"

	"dbf/internal/catalog"
	"dbf/internal/storage"
)

// The stored text of a CHECK keeps a leading minus sign, also after a reload.
func TestCheckKeepsLeadingMinus(t *testing.T) {
	dir := t.TempDir()
	open := func() (*Executor, *storage.PebbleStorage) {
		st, err := storage.NewPebbleStorage(dir)
		if err != nil {
			t.Fatal(err)
		}
		cat := catalog.New()
		if err := st.LoadAll(cat); err != nil {
			t.Fatal(err)
		}
		return New(cat, st), st
	}
	verify := func(e *Executor) {
		t.Helper()
		if _, err := run(e, "INSERT INTO c VALUES (1000)"); err == nil {
			t.Error("1000 accepted")
		}
		if _, err := run(e, "INSERT INTO c VALUES (5)"); err != nil {
			t.Errorf("5 rejected: %v", err)
		}
	}
	e, st := open()
	if _, err := run(e, "CREATE TABLE c (n INT CHECK (-n > -100))"); err != nil {
		t.Fatal(err)
	}
	verify(e)
	st.Close()
	e, st = open()
	defer st.Close()
	verify(e)
}

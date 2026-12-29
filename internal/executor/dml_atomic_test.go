package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dbf/internal/catalog"
	"dbf/internal/parser"
)

func setupExec(t *testing.T, stmts ...string) *Executor {
	t.Helper()
	e := New(catalog.New(), nil)
	for _, q := range stmts {
		if _, err := run(e, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	return e
}

func expectRows(t *testing.T, e *Executor, sql, want string) {
	t.Helper()
	r, err := run(e, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	if got := render(r); got != want {
		t.Errorf("%s: got %q, want %q", sql, got, want)
	}
}

// A statement whose WHERE fails on any row changes nothing and fires nothing.
func TestFailingWhereChangesNothing(t *testing.T) {
	const bad = " WHERE CAST(v AS INT) > 1"
	setup := []string{
		"CREATE TABLE a (id INT PRIMARY KEY, v TEXT, n INT)",
		"INSERT INTO a VALUES (1, '10', 0), (2, '5', 0), (3, 'x', 0)",
		"CREATE TABLE log (m TEXT)",
		"CREATE TABLE kid (aid INT REFERENCES a(id) ON DELETE CASCADE ON UPDATE CASCADE)",
		"INSERT INTO kid VALUES (1)",
		"CREATE TRIGGER bu BEFORE UPDATE ON a FOR EACH ROW BEGIN INSERT INTO log VALUES ('bu') END",
		"CREATE TRIGGER bd BEFORE DELETE ON a FOR EACH ROW BEGIN INSERT INTO log VALUES ('bd') END",
		"CREATE TRIGGER au AFTER UPDATE ON a FOR EACH ROW BEGIN INSERT INTO log VALUES ('au') END",
	}
	for _, q := range []string{"UPDATE a SET n = 9" + bad, "UPDATE a SET id = 7" + bad, "DELETE FROM a" + bad} {
		e := setupExec(t, setup...)
		if _, err := run(e, q); err == nil {
			t.Fatalf("%s: no error", q)
		}
		expectRows(t, e, "SELECT * FROM a", "id,v,n|1,10,0|2,5,0|3,x,0")
		expectRows(t, e, "SELECT * FROM kid", "aid|1")
		expectRows(t, e, "SELECT * FROM log", "m")
	}
}

// Every validation runs before the first change, cascades included.
func TestRejectedUpdateChangesNothing(t *testing.T) {
	e := setupExec(t,
		"CREATE TABLE p (id INT PRIMARY KEY, n INT CHECK (n < 10), u INT UNIQUE)",
		"INSERT INTO p VALUES (1, 1, 1), (2, 2, 2)",
		"CREATE TABLE c (pid INT REFERENCES p(id) ON UPDATE CASCADE)",
		"INSERT INTO c VALUES (1)",
	)
	for _, q := range []string{
		"UPDATE p SET id = 5, n = 50 WHERE id = 1",
		"UPDATE p SET id = 5, u = 2 WHERE id = 1",
	} {
		if _, err := run(e, q); err == nil {
			t.Fatalf("%s: no error", q)
		}
		expectRows(t, e, "SELECT * FROM p", "id,n,u|1,1,1|2,2,2")
		expectRows(t, e, "SELECT * FROM c", "pid|1")
	}
	if _, err := run(e, "UPDATE p SET id = 5 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	expectRows(t, e, "SELECT * FROM c", "pid|5")
}

func TestSelfCascade(t *testing.T) {
	e := setupExec(t,
		"CREATE TABLE t (id INT PRIMARY KEY, boss INT REFERENCES t(id) ON DELETE CASCADE ON UPDATE CASCADE)",
		"INSERT INTO t VALUES (1, NULL), (2, 1), (3, NULL)",
		"UPDATE t SET id = 10 WHERE id = 1",
	)
	expectRows(t, e, "SELECT * FROM t", "id,boss|10,NULL|2,10|3,NULL")
	if _, err := run(e, "DELETE FROM t WHERE id >= 2"); err != nil {
		t.Fatal(err)
	}
	expectRows(t, e, "SELECT * FROM t", "id,boss")
}

// execTimed runs one statement under a deadline.
func execTimed(e *Executor, sql string, timeout time.Duration) (time.Duration, error) {
	stmt, err := parser.NewParser(sql).ParseStatement()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	_, err = e.Execute(ctx, stmt)
	return time.Since(start), err
}

func slowExec(t *testing.T) (e *Executor, cond string) {
	t.Helper()
	e = setupExec(t,
		"CREATE TABLE s (id INT, v TEXT, n INT)",
		"INSERT INTO s VALUES (1, '"+strings.Repeat("a", 900000)+"', 0)",
	)
	return e, "v LIKE '%" + strings.Repeat("a", 900) + "b'"
}

// Expression evaluation honours the deadline, and without one the LIKE work
// budget still ends the query.
func TestExpensiveLikeIsBounded(t *testing.T) {
	e, cond := slowExec(t)
	sql := "SELECT (" + cond + ") AS a"
	for _, c := range []string{"b", "c", "d", "e", "f", "g", "h"} {
		sql += ", (" + cond + ") AS " + c
	}
	sql += " FROM s"

	d, err := execTimed(e, sql, 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || d > time.Second {
		t.Errorf("deadline: %v after %v", err, d)
	}
	for _, q := range []string{
		sql,
		"SELECT id FROM s WHERE (" + cond + ") = TRUE OR (" + cond + ") = TRUE OR (" + cond + ") = TRUE",
		"UPDATE s SET n = 1 WHERE (" + cond + ") = FALSE AND (" + cond + ") = FALSE",
		"DELETE FROM s WHERE (" + cond + ") = FALSE AND (" + cond + ") = FALSE",
	} {
		d, err := execTimed(e, q, time.Minute)
		if !errors.Is(err, errLikeWork) || d > 15*time.Second {
			t.Errorf("%.40s: %v after %v", q, err, d)
		}
	}
	for _, q := range []string{
		"UPDATE s SET n = 1 WHERE (" + cond + ") = FALSE",
		"DELETE FROM s WHERE (" + cond + ") = FALSE",
	} {
		d, err := execTimed(e, q, 100*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) || d > time.Second {
			t.Errorf("%.40s: %v after %v", q, err, d)
		}
	}
	expectRows(t, e, "SELECT id, n FROM s", "id,n|1,0")
}

package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"dbf/internal/ast"
	"dbf/internal/catalog"
	"dbf/internal/parser"
)

// triggerChain builds tables t0..tN where a BEFORE UPDATE trigger on each one
// runs fanOut updates of the next. Every update filters with cond.
func triggerChain(t *testing.T, n, fanOut int, value, cond string) *Executor {
	t.Helper()
	e := setupExec(t)
	for i := 0; i <= n; i++ {
		for _, q := range []string{
			fmt.Sprintf("CREATE TABLE t%d (v TEXT, n INT)", i),
			fmt.Sprintf("INSERT INTO t%d VALUES ('%s', 0)", i, value),
		} {
			if _, err := run(e, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < n; i++ {
		body := strings.Repeat(fmt.Sprintf("UPDATE t%d SET n = 1 WHERE %s; ", i+1, cond), fanOut)
		q := fmt.Sprintf("CREATE TRIGGER g%d BEFORE UPDATE ON t%d FOR EACH ROW BEGIN %s END", i, i, body)
		if _, err := run(e, q); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// Nested statements share one budget: a chain of triggers cannot multiply it,
// and an exhausted budget stops the main write.
func TestTriggerChainSharesOneBudget(t *testing.T) {
	like := "(v LIKE '%" + strings.Repeat("a", 100) + "b') = FALSE" // ~90M steps
	for _, c := range []struct {
		name, value, cond string
		fanOut            int
		want              error
	}{
		{"like", strings.Repeat("a", 900000), like, 1, errLikeWork},
		{"fan out", "x", "n + 0 >= 0", 8, errWorkLimit},
		{"fan out without expressions", "x", "n >= 0", 8, errWorkLimit},
	} {
		e := triggerChain(t, 14, c.fanOut, c.value, c.cond)
		d, err := execTimed(e, "UPDATE t0 SET n = 1 WHERE "+c.cond, time.Minute)
		if !errors.Is(err, c.want) || d > 15*time.Second {
			t.Errorf("%s: %v after %v", c.name, err, d)
		}
		expectRows(t, e, "SELECT n FROM t0", "n|0")
	}
}

// The second evaluation under the write lock is charged to the statement, and a
// row already selected stays selected when it fails.
func TestReevaluationIsCharged(t *testing.T) {
	e := setupExec(t,
		"CREATE TABLE r (v TEXT, n INT)",
		"INSERT INTO r VALUES ('1', 0)",
	)
	table, err := e.catalog.GetTable("r", "")
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := parser.NewParser("DELETE FROM r WHERE CAST(v AS INT) = 1").ParseStatement()
	if err != nil {
		t.Fatal(err)
	}
	where := stmt.(*ast.Delete).Where
	ctx := newBudget(context.Background())
	b := ctx.Value(budgetKey{}).(*queryBudget)
	m, err := matchRows(ctx, table, where)
	if err != nil {
		t.Fatal(err)
	}
	table.Rows[0][0] = "x" // changed by someone else: the CAST now fails
	before := b.work
	set := func(row []interface{}) { row[1] = 7 }
	if n := e.performUpdate(ctx, table, where, m, set); n != 1 {
		t.Fatalf("updated %d rows", n)
	}
	if b.work >= before {
		t.Error("reevaluation was not charged")
	}
	b.work = 0
	if n := e.performDelete(ctx, table, where, m); n != 1 {
		t.Fatalf("deleted %d rows with an exhausted budget", n)
	}
}

// Triggers and cascades of ordinary writes behave as always.
func TestOrdinaryWritesWithTriggers(t *testing.T) {
	e := setupExec(t,
		"CREATE TABLE p (id INT PRIMARY KEY, n INT)",
		"CREATE TABLE k (pid INT REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE)",
		"CREATE TABLE log (m TEXT)",
		"INSERT INTO p VALUES (1, 0), (2, 0)",
		"INSERT INTO k VALUES (1), (2)",
		"CREATE TRIGGER bu BEFORE UPDATE ON p FOR EACH ROW BEGIN INSERT INTO log VALUES ('bu') END",
		"CREATE TRIGGER au AFTER UPDATE ON p FOR EACH ROW BEGIN INSERT INTO log VALUES ('au') END",
		"CREATE TRIGGER bd BEFORE DELETE ON p FOR EACH ROW BEGIN INSERT INTO log VALUES ('bd') END",
		"UPDATE p SET id = 10 WHERE id + 0 = 1",
		"DELETE FROM p WHERE id * 1 = 2",
	)
	expectRows(t, e, "SELECT * FROM p", "id,n|10,0")
	expectRows(t, e, "SELECT * FROM k", "pid|10")
	expectRows(t, e, "SELECT * FROM log", "m|bu|au|bd")
}

func TestLargeUpdateWithExpression(t *testing.T) {
	e := setupExec(t, "CREATE TABLE big (id INT, name TEXT, n INT)")
	table, err := e.catalog.GetTable("big", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50000; i++ {
		table.Rows = append(table.Rows, []interface{}{i, "some ordinary name of a row", 0})
	}
	for _, q := range []string{
		"UPDATE big SET n = 2 WHERE (upper(name) LIKE '%ROW%') = TRUE",
		"UPDATE big SET n = 1 WHERE id * 2 >= 0 AND length(name) + id > 0",
	} {
		r, err := run(e, q)
		if err != nil || r.Tag != "UPDATE 50000" {
			t.Fatalf("%s: %v %v", q, r, err)
		}
	}
}

// Ignoring the deadline after the first change is local to that statement: the
// next one of the same script still honours it.
func TestDeadlineStillAppliesToNextStatement(t *testing.T) {
	e := New(catalog.New(), nil)
	for _, q := range []string{
		"CREATE TABLE a (n INT)",
		"CREATE TABLE log (m TEXT)",
		"INSERT INTO a VALUES (1)",
		"CREATE TRIGGER b BEFORE UPDATE ON a FOR EACH ROW BEGIN INSERT INTO log VALUES ('b') END",
	} {
		if _, err := run(e, q); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	stmt, _ := parser.NewParser("UPDATE a SET n = 2").ParseStatement()
	if _, err := e.Execute(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := e.Execute(ctx, stmt); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

package executor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"dbf/internal/catalog"
	"dbf/internal/parser"
)

// run executes every statement of sql and returns the last result.
func run(e *Executor, sql string) (*Result, error) {
	p := parser.NewParser(sql)
	var last *Result
	for !p.AtEOF() {
		stmt, err := p.ParseStatement()
		if err != nil {
			return nil, err
		}
		if stmt == nil {
			break
		}
		if last, err = e.Execute(context.Background(), stmt); err != nil {
			return nil, err
		}
	}
	return last, nil
}

func newScalarExec(t *testing.T) *Executor {
	t.Helper()
	e := New(catalog.New(), nil)
	for _, q := range []string{
		"CREATE TABLE productos (id INT, nombre TEXT, precio INT, cat INT)",
		"INSERT INTO productos VALUES (1, 'pan', 3, 1), (2, 'leche', 5, 2), (3, 'nada', NULL, 1)",
		"CREATE TABLE cats (cid INT, titulo TEXT)",
		"INSERT INTO cats VALUES (1, 'A'), (2, 'B')",
		"CREATE VIEW dobles AS SELECT nombre, precio * 2 AS d FROM productos",
	} {
		if _, err := run(e, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	return e
}

// render formats a result as "col,col|v,v|v,v".
func render(r *Result) string {
	parts := []string{strings.Join(r.Columns, ",")}
	for _, row := range r.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			if v == nil {
				cells[i] = "NULL"
			} else {
				cells[i] = fmt.Sprint(v)
			}
		}
		parts = append(parts, strings.Join(cells, ","))
	}
	return strings.Join(parts, "|")
}

func TestScalarSelect(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"SELECT 1 AS uno", "uno|1"},
		{"SELECT 'hola' AS x", "x|hola"},
		{"SELECT 1 + 1 AS s", "s|2"},
		{"SELECT precio * 2 AS d FROM productos", "d|6|10|NULL"},
		{"SELECT 1", "expr1|1"},
		{"SELECT 1 + 1", "expr1|2"},
		{"SELECT 1;", "expr1|1"},
		{"SELECT 2 + 3 * 4 AS a, (2 + 3) * 4 AS b", "a,b|14,20"},
		{"SELECT -5 AS a, -(2+3) AS b, +4 AS c, 2 - -3 AS d, 2 -1 AS e", "a,b,c,d,e|-5,-5,4,5,1"},
		{"SELECT 1.5*2 AS a", "a|3"},
		{"SELECT 7/2 AS a, 7/2.0 AS b, 7 % 3 AS c", "a,b,c|3,3.5,1"},
		{"SELECT NULL+1 AS a, -NULL AS b, 'x' || NULL AS c, NULL AS d", "a,b,c,d|NULL,NULL,NULL,NULL"},
		{"SELECT 'a'||'b' AS a, 'v' || 1 + 1 AS b, 'n' || 1000000.5 AS c", "a,b,c|ab,v2,n1000000.5"},
		{"SELECT TRUE AS a, false AS b", "a,b|true,false"},
		{"SELECT 'it''s' AS a", "a|it's"},
		{"SELECT 1 uno, 2 AS count", "uno,count|1,2"},
		{"SELECT nombre, precio*2 AS d, 'x' AS k FROM productos", "nombre,d,k|pan,6,x|leche,10,x|nada,NULL,x"},
		{"SELECT precio * 2 doble FROM productos WHERE id = 1", "doble|6"},
		{"SELECT precio*2 AS d FROM productos ORDER BY d DESC", "d|10|6|NULL"},
		{"SELECT precio*2 AS d FROM productos WHERE id < 3 ORDER BY d DESC", "d|10|6"},
		{"SELECT precio*2 AS precio FROM productos WHERE id < 3 ORDER BY precio DESC", "precio|10|6"},
		{"SELECT id + 0 AS n FROM productos ORDER BY n LIMIT 2", "n|1|2"},
		{"SELECT id + 0 AS n FROM productos ORDER BY n LIMIT 1 OFFSET 1", "n|2"},
		{"SELECT DISTINCT cat * 10 AS c FROM productos", "c|10|20"},
		{"SELECT p.precio + c.cid AS s, c.titulo FROM productos p JOIN cats c ON p.cat = c.cid WHERE p.id < 3", "s,titulo|4,A|7,B"},
		{"SELECT d + 1 AS e FROM (SELECT precio * 2 AS d FROM productos WHERE id = 1) t", "e|7"},
		{"SELECT d FROM (SELECT 1 + 2 AS d) t", "d|3"},
		{"SELECT nombre, d FROM dobles WHERE nombre = 'pan'", "nombre,d|pan,6"},
		{"WITH c AS (SELECT precio + 1 AS q FROM productos WHERE id = 2) SELECT q * 2 AS r FROM c", "r|12"},
		{"SELECT 1 AS n UNION SELECT 2 UNION SELECT 1", "n|1|2"},
		{"SELECT 1 AS n UNION ALL SELECT 2 ORDER BY n DESC", "n|2|1"},
		{"SELECT COUNT(*), 'x' AS k FROM productos", "COUNT(*),k|3,x"},
		{"SELECT cat * 100 AS c, COUNT(*) AS n FROM productos GROUP BY cat ORDER BY c DESC", "c,n|200,1|100,2"},
		{"SELECT precio * 2 AS d, COUNT(*) AS n FROM productos WHERE id = 1", "d,n|6,1"},
		{"SELECT 'x' AS k, COUNT(*) AS n FROM productos GROUP BY ALL", "k,n|x,3"},
		{"SELECT id + 1 AS s, ROW_NUMBER() OVER (ORDER BY id) AS rn FROM productos QUALIFY rn = 1", "s,rn|2,1"},
		{"SELECT 1 AS a WHERE 1 = 1", "a|1"},
		{"SELECT 1 AS a ORDER BY a LIMIT 5", "a|1"},
		{"SELECT nombre FROM productos WHERE EXISTS (SELECT 1) AND id = 1", "nombre|pan"},
		{"SELECT nombre FROM productos WHERE id IN (SELECT 1 + 1)", "nombre|leche"},
	}
	e := newScalarExec(t)
	for _, c := range cases {
		r, err := run(e, c.sql)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got := render(r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.want)
		}
	}
}

func TestScalarSelectErrors(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"SELECT 1/0 AS a", "division by zero"},
		{"SELECT 5%0 AS a", "division by zero"},
		{"SELECT 1.5/0 AS a", "division by zero"},
		{"SELECT 9223372036854775807 + 1 AS a", "integer out of range"},
		{"SELECT 3037000500 * 3037000500 AS a", "integer out of range"},
		{"SELECT 'a' * 2 AS a", "invalid input"},
		{"SELECT nada + 1 AS a", "column nada not found"},
		{"SELECT nada + 1 AS a FROM productos", "column nada not found"},
		{"SELECT nada + 1 AS a FROM productos WHERE id = 99", "column nada not found"},
		{"SELECT 1 AS a, nada FROM productos", "column nada not found"},
		{"SELECT nada + 1 AS a, COUNT(*) FROM productos", "column nada not found"},
		{"SELECT precio * 2 AS d, COUNT(*) FROM productos GROUP BY ALL", "GROUP BY ALL"},
	}
	e := newScalarExec(t)
	for _, c := range cases {
		_, err := run(e, c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got error %v, want %q", c.sql, err, c.want)
		}
	}
}

func TestScalarSelectDoesNotMutateTable(t *testing.T) {
	e := newScalarExec(t)
	snapshot := func() string {
		r, err := run(e, "SELECT * FROM productos")
		if err != nil {
			t.Fatal(err)
		}
		return render(r)
	}
	before := snapshot()
	for i := 0; i < 2; i++ {
		r, err := run(e, "SELECT id, nombre, precio, cat, precio * 2 AS d FROM productos ORDER BY d")
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Rows[0]) != 5 {
			t.Fatalf("unexpected row width %d", len(r.Rows[0]))
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("table changed: %q -> %q", before, after)
	}
}

// Expressions the scalar parser does not cover keep the historical behaviour,
// which DBeaver relies on.
func TestUnsupportedExpressionsUnchanged(t *testing.T) {
	e := newScalarExec(t)
	for _, c := range []struct{ sql, want string }{
		{"SELECT id, CAST(precio AS date) AS x FROM productos WHERE id = 1", "id,x|1,NULL"},
		{"SELECT precio::regclass AS x FROM productos WHERE id = 1", "x|3"},
		{"SELECT id, desconocida(nombre) AS x FROM productos WHERE id = 1", "id,x|1,pan"},
		{"SELECT id, pg_catalog.upper(nombre) AS x FROM productos WHERE id = 1", "id,x|1,pan"},
		{"SELECT nombre::pg_catalog.text FROM productos WHERE id = 1", "nombre|pan"},
		{"SELECT 'r'::\"char\" AS x", "x|r"},
	} {
		r, err := run(e, c.sql)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got := render(r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.want)
		}
	}
}

func TestScalarSelectInRoutineBody(t *testing.T) {
	e := newScalarExec(t)
	if _, err := run(e, "CREATE PROCEDURE p(n INT) AS BEGIN SELECT n * 2 AS d; END; CALL p(21)"); err != nil {
		t.Fatal(err)
	}
	r, err := run(e, "CALL p(21)")
	if err != nil {
		t.Fatal(err)
	}
	if got := render(r); got != "d|42" {
		t.Fatalf("got %q", got)
	}
	for _, q := range []string{
		"CREATE TABLE log (v INT)",
		"CREATE TRIGGER tg AFTER INSERT ON cats FOR EACH ROW BEGIN SELECT NEW.cid + 1 AS x; INSERT INTO log VALUES (NEW.cid); END",
		"INSERT INTO cats VALUES (7, 'G')",
	} {
		if _, err := run(e, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
}

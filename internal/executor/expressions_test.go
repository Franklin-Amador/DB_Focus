package executor

import (
	"strings"
	"testing"
	"time"
)

func newExprExec(t *testing.T) *Executor {
	t.Helper()
	e := newScalarExec(t)
	for _, q := range []string{
		"CREATE TABLE art (id INT, nombre TEXT, precio INT, dec TEXT, activo BOOL)",
		"INSERT INTO art VALUES (1, 'Mouse', 20, '2.675', TRUE), (2, 'Monitor', 180, '-3.5', FALSE), (3, NULL, NULL, NULL, NULL)",
	} {
		if _, err := run(e, q); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	return e
}

func TestExpressions(t *testing.T) {
	cases := []struct{ sql, want string }{
		// CASE
		{"SELECT CASE WHEN precio > 50 THEN 'caro' ELSE 'barato' END AS k FROM art", "k|barato|caro|barato"},
		{"SELECT CASE WHEN precio > 50 THEN 'caro' END AS k FROM art", "k|NULL|caro|NULL"},
		{"SELECT CASE id WHEN 1 THEN 'uno' WHEN 2 THEN 'dos' ELSE 'otro' END FROM art", "case|uno|dos|otro"},
		{"SELECT CASE nombre WHEN NULL THEN 'n' ELSE 'e' END AS k FROM art WHERE id = 3", "k|e"},
		{"SELECT CASE WHEN precio IS NULL THEN 'n' WHEN precio IS NOT NULL THEN 'v' END AS k FROM art", "k|v|v|n"},
		{"SELECT CASE WHEN id IN (1, 3) THEN 'si' ELSE 'no' END AS k FROM art", "k|si|no|si"},
		{"SELECT CASE WHEN id NOT IN (1, NULL) THEN 'si' ELSE 'no' END AS k FROM art", "k|no|no|no"},
		{"SELECT CASE WHEN precio BETWEEN 10 AND 50 THEN 1 ELSE 0 END AS a, CASE WHEN precio NOT BETWEEN 10 AND 50 THEN 1 ELSE 0 END AS b FROM art", "a,b|1,0|0,1|0,0"},
		{"SELECT CASE WHEN nombre LIKE 'Mo%' THEN 1 ELSE 0 END AS a, CASE WHEN nombre ILIKE '%ON_TOR' THEN 1 ELSE 0 END AS b FROM art", "a,b|1,0|1,1|0,0"},
		{"SELECT CASE WHEN NOT precio > 50 THEN 'x' ELSE 'y' END AS k FROM art", "k|x|y|y"},
		{"SELECT CASE WHEN (precio > 50 OR id = 1) AND activo THEN 'x' ELSE 'y' END AS k FROM art", "k|x|y|y"},
		{"SELECT CASE WHEN (precio + 1) * 2 = 42 THEN 'x' ELSE 'y' END AS k FROM art WHERE id = 1", "k|x"},
		{"SELECT CASE WHEN precio = 0 THEN 0 ELSE 10 / precio END AS d FROM art WHERE id < 3", "d|0|0"},
		{"SELECT CASE WHEN id = 1 THEN 0 ELSE 10 / (id - 1) END AS d FROM art WHERE id = 1", "d|0"},
		// CAST
		{"SELECT CAST('42' AS int) + 1 AS a, '7'::numeric / 2 AS b", "a,b|43,3.5"},
		{"SELECT CAST(dec AS int) AS a, dec::float AS b, CAST(dec AS numeric(10,2)) AS c FROM art WHERE id = 2", "a,b,c|-4,-3.5,-3.5"},
		{"SELECT CAST(precio AS TEXT) || '$' AS a, precio::varchar(1) AS b, nombre::character varying(3) AS c FROM art WHERE id = 2", "a,b,c|180$,1,Mon"},
		{"SELECT CAST(0 AS boolean) AS a, 'yes'::bool AS b, TRUE::int AS c, NULL::int AS d", "a,b,c,d|false,true,1,NULL"},
		{"SELECT precio::bigint, activo::text FROM art WHERE id = 1", "precio,activo|20,true"},
		{"SELECT CAST(nombre AS TEXT) FROM art WHERE id = 1", "nombre|Mouse"},
		{"SELECT '5'::int", "int4|5"},
		// Functions
		{"SELECT upper(nombre), lower(nombre), length(nombre) FROM art WHERE id = 1", "upper,lower,length|MOUSE,mouse,5"},
		{"SELECT char_length('año') AS a, upper('año') AS b, substring('año feliz', 2, 3) AS c, substr('año', 2) AS d", "a,b,c,d|3,AÑO,ño ,ño"},
		{"SELECT substring('hola', 0, 2) AS a, substring('hola', -5, 3) AS b, substring('hola', 9) AS c, substr('hola', 2, 9223372036854775807) AS d", "a,b,c,d|h,,,ola"},
		{"SELECT trim('  x  ') || '|' AS a, ltrim('  x') AS b, rtrim('x  ') || '.' AS c", "a,b,c|x|,x,x."},
		{"SELECT concat('a', NULL, 1, 'b') AS a, replace('aaa', 'a', 'bb') AS b, replace('abc', '', 'x') AS c", "a,b,c|a1b,bbbbbb,abc"},
		{"SELECT coalesce(nombre, 'sin') FROM art", "coalesce|Mouse|Monitor|sin"},
		{"SELECT coalesce(1, 1/0) AS a, nullif(1, 1) AS b, nullif(2, 1) AS c", "a,b,c|1,NULL,2"},
		{"SELECT abs(-5) AS a, round(2.5) AS b, round(-2.5) AS c, round(2.675, 2) AS d, round(1234, -2) AS e", "a,b,c,d,e|5,3,-3,2.68,1200"},
		{"SELECT ceil(1.2) AS a, ceiling(-1.2) AS b, floor(-1.2) AS c, floor(7) AS d, mod(7, 3) AS e", "a,b,c,d,e|2,-1,-2,7,1"},
		{"SELECT greatest(1, NULL, 3, 2) AS a, least(4, NULL, 2) AS b, greatest(NULL) AS c", "a,b,c|3,2,NULL"},
		{"SELECT upper(NULL) AS a, length(NULL) AS b, round(NULL, 2) AS c, replace('a', NULL, 'b') AS d", "a,b,c,d|NULL,NULL,NULL,NULL"},
		{"SELECT upper(concat(lower(nombre), '-', CAST(id AS text))) AS x FROM art WHERE id = 1", "x|MOUSE-1"},
		{"SELECT precio + length(nombre) AS x FROM art WHERE id = 1", "x|25"},
		{"SELECT upper(nombre) FROM art ORDER BY upper DESC", "upper|MOUSE|MONITOR|NULL"},
		{"SELECT upper(nombre) AS n, COUNT(*) AS c FROM art WHERE id = 1 GROUP BY nombre", "n,c|MOUSE,1"},
		{"SELECT u FROM (SELECT upper(nombre) AS u FROM art) t WHERE u = 'MOUSE'", "u|MOUSE"},
		// WHERE
		{"SELECT id FROM art WHERE upper(nombre) = 'MOUSE'", "id|1"},
		{"SELECT id FROM art WHERE precio * 2 > 100", "id|2"},
		{"SELECT id FROM art WHERE precio * 2 > 1", "id|1|2"},
		{"SELECT id FROM art WHERE length(nombre) BETWEEN 6 AND 8", "id|2"},
		{"SELECT id FROM art WHERE lower(nombre) IN ('mouse', 'x') OR (precio + 0 = 180 AND id = 2)", "id|1|2"},
		{"SELECT id FROM art WHERE precio::text = '20'", "id|1"},
		{"SELECT id FROM art WHERE CASE WHEN precio > 50 THEN 1 ELSE 0 END = 1", "id|2"},
		{"SELECT id FROM art WHERE (id + 1) * 2 = 4 AND (nombre = 'Mouse' OR id = 9)", "id|1"},
		{"SELECT id FROM art WHERE 1 = 1 AND id = 3", "id|3"},
		{"SELECT a.id FROM art a JOIN cats c ON a.id = c.cid WHERE a.precio * 2 < 100", "id|1"},
	}
	e := newExprExec(t)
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
	before, _ := run(e, "SELECT * FROM art")
	if got := render(before); got != "id,nombre,precio,dec,activo|1,Mouse,20,2.675,true|2,Monitor,180,-3.5,false|3,NULL,NULL,NULL,NULL" {
		t.Errorf("table changed: %s", got)
	}
}

func TestExpressionWrites(t *testing.T) {
	e := newExprExec(t)
	for _, q := range []string{
		"UPDATE art SET precio = 1 WHERE upper(nombre) = 'MOUSE'",
		"DELETE FROM art WHERE precio * 2 > 100",
		"CREATE TABLE c (n INT CHECK (n * 2 > 10), m TEXT)",
		"INSERT INTO c VALUES (6, 'a')",
		"INSERT INTO c (m) VALUES ('null passes')",
		"CREATE PROCEDURE q(x TEXT) AS BEGIN SELECT upper(x) AS u; END",
	} {
		if _, err := run(e, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	r, err := run(e, "SELECT id, precio FROM art")
	if err != nil || render(r) != "id,precio|1,1|3,NULL" {
		t.Fatalf("got %v %v", r, err)
	}
	if _, err := run(e, "INSERT INTO c VALUES (1, 'b')"); err == nil {
		t.Fatal("CHECK with an expression was not enforced")
	}
	if r, err = run(e, "CALL q('ab')"); err != nil || render(r) != "u|AB" {
		t.Fatalf("procedure: %v %v", r, err)
	}
}

func TestNow(t *testing.T) {
	e := newExprExec(t)
	for _, q := range []string{"SELECT now()", "SELECT NOW() AS now", "SELECT CURRENT_TIMESTAMP AS now"} {
		r, err := run(e, q)
		if err != nil || r.Columns[0] != "now" || !strings.HasPrefix(r.Rows[0][0].(string), time.Now().Format("2006-")) {
			t.Errorf("%s: %v %v", q, r, err)
		}
	}
	r, err := run(e, "SELECT CURRENT_DATE AS d")
	if err != nil || len(r.Rows[0][0].(string)) != 10 {
		t.Errorf("current_date: %v %v", r, err)
	}
}

func TestExpressionErrors(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"SELECT CAST('abc' AS int)", "invalid input syntax for type int4"},
		{"SELECT '3.5'::int", "invalid input syntax for type int4"},
		{"SELECT 'x'::boolean", "type boolean"},
		{"SELECT 1.5::boolean", "cannot cast"},
		{"SELECT 40000::smallint", "integer out of range"},
		{"SELECT upper('a', 'b') AS x", "wrong number of arguments"},
		{"SELECT coalesce() AS x", "wrong number of arguments"},
		{"SELECT upper(nombre, 1) FROM art WHERE id = 99", "wrong number of arguments"},
		{"SELECT substring('a', 1, -1) AS x", "negative substring length"},
		{"SELECT CASE WHEN 5 THEN 1 END AS x", "type boolean"},
		{"SELECT upper(nada) FROM art", "column nada not found"},
		{"SELECT precio + inventada(nombre) FROM art", "function inventada does not exist"},
		{"SELECT id FROM art WHERE precio * 2 > nombre", "only literals"},
		{"SELECT id FROM art WHERE nada + 1 > 2", "column nada not found"},
	}
	e := newExprExec(t)
	for _, c := range cases {
		_, err := run(e, c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got error %v, want %q", c.sql, err, c.want)
		}
	}
}

// Hostile inputs must fail quickly and leave the executor usable.
func TestExpressionLimits(t *testing.T) {
	const n = 100000
	rep := strings.Repeat
	double := "SELECT 'xxxxxxxxxxxxxxxx' AS s"
	for i := 0; i < 40; i++ {
		double = "SELECT s || s AS s FROM (" + double + ") t"
	}
	big := "SELECT '" + rep("a", 1<<19) + "' AS s"
	wide := "SELECT concat(s" + rep(",s", 100) + ") AS x FROM (" + big + ") t"
	replaced := "SELECT replace(s, 'a', s) AS x FROM (" + big + ") t"
	// 130 columns of 512 KiB each exceed the 64 MiB a query may keep.
	cols := "SELECT concat(s) AS c0"
	for i := 1; i < 130; i++ {
		cols += ", concat(s) AS c" + strings.Repeat("x", i)
	}
	cols += " FROM (" + big + ") t"

	const deep = "expression too deeply nested"
	cases := []struct{ name, sql, want string }{
		{"parens", "SELECT " + rep("(", n) + "1" + rep(")", n) + " AS x", deep},
		{"minus", "SELECT " + rep("- ", n) + "1 AS x", deep},
		{"sum", "SELECT 1" + rep("+1", n) + " AS x", deep},
		{"casts", "SELECT 1" + rep("::int", n) + " AS x", deep},
		{"not", "SELECT CASE WHEN " + rep("NOT ", n) + "TRUE THEN 1 END", deep},
		{"case", "SELECT " + rep("CASE WHEN TRUE THEN ", n) + "1" + rep(" END", n), deep},
		{"calls", "SELECT " + rep("abs(", n) + "1" + rep(")", n) + " AS x", deep},
		{"cast calls", "SELECT " + rep("CAST(", n) + "1" + rep(" AS int)", n) + " AS x", deep},
		{"case condition", "SELECT CASE WHEN 1=1" + rep(" AND 1=1", n) + " THEN 1 END", deep},
		{"where parens", "SELECT id FROM art WHERE " + rep("(", n) + "id = 1" + rep(")", n), deep},
		{"where minus", "SELECT id FROM art WHERE " + rep("- ", n) + "id > 1", deep},
		{"where chain", "SELECT id FROM art WHERE id = 1" + rep(" OR id = 1", n), deep},
		{"where sum", "SELECT id FROM art WHERE id" + rep("+1", n) + " > 1", deep},
		{"subqueries", "SELECT id FROM art WHERE id IN (" + rep("SELECT id FROM art WHERE id IN (", 5000) + "1" + rep(")", 5001), deep},
		{"derived tables", rep("SELECT * FROM (", 5000) + "SELECT 1" + rep(") t", 5000), deep},
		{"junk", "SELECT " + rep("! ", n) + "1 FROM art", ""},
		{"doubling", double, "string value too long"},
		{"concat", wide, "string value too long"},
		{"replace", replaced, "string value too long"},
		{"total", cols, "query result too large"},
	}
	e := newExprExec(t)
	for _, c := range cases {
		start := time.Now()
		_, err := run(e, c.sql)
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got error %.200v, want %q", c.name, err, c.want)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", c.name, d)
		}
	}
	if r, err := run(e, "SELECT 1 + 1 AS s"); err != nil || render(r) != "s|2" {
		t.Fatalf("executor unusable after hostile input: %v %v", r, err)
	}
}

// Nested parentheses and calls that end up unsupported must not backtrack
// exponentially.
func TestBacktrackingStaysLinear(t *testing.T) {
	rep := strings.Repeat
	e := newExprExec(t)
	for _, q := range []string{
		"SELECT id, " + rep("upper(", 150) + "desconocida(1)" + rep(")", 150) + " AS x FROM art",
		"SELECT " + rep("(", 150) + "1 ~ 2" + rep(")", 150) + " AS x",
		"SELECT id FROM art WHERE " + rep("(", 150) + "id = 1" + rep(" AND id = 1)", 150),
	} {
		start := time.Now()
		_, _ = run(e, q)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%.60s...: took %v", q, d)
		}
	}
}

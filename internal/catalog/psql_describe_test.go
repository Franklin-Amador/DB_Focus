package catalog

import (
	"fmt"
	"strings"
	"testing"

	"dbf/internal/ast"
	"dbf/internal/constants"
)

func psqlTestCatalog(t *testing.T) *Catalog {
	t.Helper()
	c := New()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.CreateTable("productos", []Column{
		{Name: "id", Type: "INT", Identity: true},
		{Name: "nombre", Type: "VARCHAR", NotNull: true},
		{Name: "estado", Type: "TEXT", DefaultKind: "string", DefaultValue: "nuevo"},
	}, []Constraint{
		{Type: constants.ConstraintPrimaryKey, ColumnName: "id"},
		{Type: constants.ConstraintUnique, ColumnName: "nombre"},
		{Type: constants.ConstraintCheck, ColumnName: "id", CheckExpr: "id > 0"},
	}))
	must(c.CreateTable("pedidos", []Column{{Name: "producto_id", Type: "INT"}}, []Constraint{
		{Type: constants.ConstraintForeignKey, ColumnName: "producto_id", ReferencedTable: "productos", ReferencedCol: "id", OnDelete: "CASCADE"},
	}))
	must(c.CreateView("vista", []Column{{Name: "nombre", Type: "TEXT"}}, &ast.Select{}))
	must(c.CreateTrigger(&Trigger{Name: "tg", Timing: "AFTER", Event: "INSERT", Table: "pedidos", ForEachRow: true, BodyText: "DELETE FROM productos"}))
	return c
}

// psqlQuery answers a query and renders its rows as "v,v|v,v", checking that
// every row has the width psql expects.
func psqlQuery(t *testing.T, c *Catalog, width int, query string) string {
	t.Helper()
	r, ok := c.HandleSystemQueryForDatabase(query, "public")
	if !ok {
		t.Fatalf("not handled: %s", query)
	}
	if len(r.Columns) != width {
		t.Fatalf("%s: %d columns, want %d", query, len(r.Columns), width)
	}
	var rows []string
	for _, row := range r.Rows {
		if len(row) != width {
			t.Fatalf("%s: row of %d values", query, len(row))
		}
		cells := make([]string, len(row))
		for i, v := range row {
			if v != nil {
				cells[i] = fmt.Sprint(v)
			}
		}
		rows = append(rows, strings.Join(cells, ","))
	}
	return strings.Join(rows, "|")
}

func TestPsqlDescribeQueries(t *testing.T) {
	c := psqlTestCatalog(t)
	lookup := func(name string) string {
		return "SELECT c.oid,\n  n.nspname,\n  c.relname\nFROM pg_catalog.pg_class c\n     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace\nWHERE c.relname OPERATOR(pg_catalog.~) '^(" + name + ")$' COLLATE pg_catalog.default\n  AND pg_catalog.pg_table_is_visible(c.oid)\nORDER BY 2, 3;"
	}
	oid := func(name string) string { return fmt.Sprint(relationOID("public", name)) }
	if got, want := psqlQuery(t, c, 3, lookup("productos")), oid("productos")+",public,productos"; got != want {
		t.Fatalf("lookup: got %q, want %q", got, want)
	}
	if got := psqlQuery(t, c, 3, lookup("noexiste")); got != "" {
		t.Fatalf("unknown relation: got %q", got)
	}

	p, o := "'"+oid("productos")+"'", "'"+oid("pedidos")+"'"
	cases := []struct {
		width       int
		query, want string
	}{
		{15, "SELECT c.relchecks, c.relkind, c.relhasindex, c.relhasrules FROM pg_catalog.pg_class c WHERE c.oid = " + p, "1,r,t,f,t,f,f,f,f,,0,,p,d,heap"},
		{15, "SELECT c.relchecks, c.relkind, c.relhasindex, c.relhasrules FROM pg_catalog.pg_class c WHERE c.oid = '" + oid("vista") + "'", "0,v,f,f,f,f,f,f,f,,0,,p,n,heap"},
		{7, "SELECT a.attname,\n pg_catalog.format_type(a.atttypid, a.atttypmod), a.attgenerated FROM pg_catalog.pg_attribute a WHERE a.attrelid = " + p,
			"id,integer,,t,,d,|nombre,character varying,,t,,,|estado,text,'nuevo',f,,,"},
		{12, "SELECT c2.relname, i.indisprimary, i.indisunique, i.indisclustered FROM pg_catalog.pg_class c WHERE c.oid = " + p,
			"productos_pkey,t,t,f,t,CREATE UNIQUE INDEX productos_pkey ON public.productos USING btree (id),PRIMARY KEY (id),p,f,f,f,0|" +
				"productos_nombre_key,f,t,f,t,CREATE UNIQUE INDEX productos_nombre_key ON public.productos USING btree (nombre),UNIQUE (nombre),u,f,f,f,0"},
		{2, "SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)\nFROM pg_catalog.pg_constraint r\nWHERE r.conrelid = " + p + " AND r.contype = 'c'", "productos_id_check,CHECK (id > 0)"},
		{4, "SELECT true as sametable, conname, x FROM pg_catalog.pg_constraint r WHERE r.conrelid = " + o,
			"t,pedidos_producto_id_fkey,FOREIGN KEY (producto_id) REFERENCES productos(id) ON DELETE CASCADE,pedidos"},
		{3, "SELECT conname, conrelid::pg_catalog.regclass AS ontable, x FROM pg_catalog.pg_constraint c WHERE confrelid = " + p,
			"pedidos_producto_id_fkey,pedidos,FOREIGN KEY (producto_id) REFERENCES productos(id) ON DELETE CASCADE"},
		{5, "SELECT t.tgname, pg_catalog.pg_get_triggerdef(t.oid, true), t.tgenabled FROM pg_catalog.pg_trigger t WHERE t.tgrelid = " + o,
			"tg,CREATE TRIGGER tg AFTER INSERT ON public.pedidos FOR EACH ROW BEGIN DELETE FROM productos END,O,f,"},
		{6, "SELECT pol.polname, pol.polpermissive, x FROM pg_catalog.pg_policy pol WHERE pol.polrelid = " + p, ""},
		{9, "SELECT oid, stxrelid::pg_catalog.regclass, x FROM pg_catalog.pg_statistic_ext WHERE stxrelid = " + p, ""},
		{3, "SELECT pubname\n , NULL\n , NULL\nFROM pg_catalog.pg_publication p", ""},
		{1, "SELECT c.oid::pg_catalog.regclass\nFROM pg_catalog.pg_class c, pg_catalog.pg_inherits i\nWHERE c.oid = i.inhparent AND i.inhrelid = " + p, ""},
		{4, "SELECT c.oid::pg_catalog.regclass, c.relkind, x FROM pg_catalog.pg_class c, pg_catalog.pg_inherits i WHERE i.inhparent = " + p, ""},
		{5, "SELECT n.nspname as \"Schema\",\n c.relname as \"Name\",\n CASE c.relkind WHEN 'r' THEN 'table' END as \"Type\" FROM pg_catalog.pg_class c WHERE c.relkind IN ('i','I','')",
			"public,productos_nombre_key,index,postgres,productos|public,productos_pkey,index,postgres,productos"},
		{2, "SELECT n.nspname AS \"Name\",\n pg_catalog.pg_get_userbyid(n.nspowner) AS \"Owner\"\nFROM pg_catalog.pg_namespace n", "public,postgres"},
		{9, "SELECT\n d.datname as \"Name\",\n pg_catalog.pg_get_userbyid(d.datdba) as \"Owner\",\n x FROM pg_catalog.pg_database d", "postgres,postgres,UTF8,libc,C,C,,,"},
		{5, "SELECT n.nspname as \"Schema\",\n p.proname as \"Name\",\n pg_catalog.pg_get_function_result(p.oid) as \"Result data type\" FROM pg_catalog.pg_proc p", ""},
	}
	for _, tc := range cases {
		if got := psqlQuery(t, c, tc.width, tc.query); got != tc.want {
			t.Errorf("%.60s: got %q, want %q", tc.query, got, tc.want)
		}
	}
}

// Queries written by other clients keep their generic answers.
func TestPsqlDescribeLeavesOtherClientsAlone(t *testing.T) {
	c := psqlTestCatalog(t)
	for _, q := range []string{
		"SELECT c.oid,c.* FROM pg_catalog.pg_class c WHERE c.relnamespace=2200",
		"SELECT c.relname, a.* FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON a.attrelid=c.oid",
		"SELECT n.nspname FROM pg_catalog.pg_namespace n",
	} {
		if _, ok := c.handlePsqlQuery(q, "public"); ok {
			t.Errorf("psql handler took %q", q)
		}
	}
}

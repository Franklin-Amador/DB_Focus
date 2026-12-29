package catalog

// This file answers the catalog queries psql 17 sends for \d, \d name, \di,
// \dn, \l and \df (see describe.c). psql reads the answers by position and
// crashes on a wrong column count, so each one returns exactly the columns of
// its query. Queries are recognised by their exact psql prefix, which keeps
// DBeaver and pgAdmin on the generic routes.

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"dbf/internal/constants"
)

var (
	psqlRelPattern    = regexp.MustCompile(`(?i)c\.relname OPERATOR\(pg_catalog\.~\) '([^']*)'`)
	psqlSchemaPattern = regexp.MustCompile(`(?i)n\.nspname OPERATOR\(pg_catalog\.~\) '([^']*)'`)
	psqlOIDLiteral    = regexp.MustCompile(`'(\d+)'`)
)

// psqlRelation is a snapshot of a table or view.
type psqlRelation struct {
	schema, name string
	view         bool
	columns      []Column
	constraints  []Constraint
	indexes      []psqlIndex
}

type psqlIndex struct {
	name            string
	columns         []string
	primary, unique bool
	contype         string // "p", "u" or "" for a plain index
}

// handlePsqlQuery answers a psql describe query, reporting ok=false for any
// other statement. searchPath is the session's schema.
func (c *Catalog) handlePsqlQuery(query, searchPath string) (*SystemResult, bool) {
	q := strings.ToUpper(strings.Join(strings.Fields(query), " "))
	if !strings.HasPrefix(q, "SELECT ") || !strings.Contains(q, "PG_CATALOG.") {
		return nil, false
	}
	has := func(prefix string) bool { return strings.HasPrefix(q, prefix) }
	// rel is the relation named by the query's quoted oid, or an empty one.
	rel := func() psqlRelation {
		if m := psqlOIDLiteral.FindStringSubmatch(query); m != nil {
			for _, r := range c.psqlRelations() {
				if strconv.Itoa(int(relationOID(r.schema, r.name))) == m[1] {
					return r
				}
			}
		}
		return psqlRelation{}
	}

	switch {
	case has("SELECT C.OID, N.NSPNAME, C.RELNAME FROM PG_CATALOG.PG_CLASS C "):
		return c.psqlLookup(query, searchPath), true
	case has("SELECT C.RELCHECKS, C.RELKIND, C.RELHASINDEX, "):
		return c.psqlDetails(rel()), true
	case has("SELECT A.ATTNAME, PG_CATALOG.FORMAT_TYPE(A.ATTTYPID, A.ATTTYPMOD), ") && strings.Contains(q, "A.ATTGENERATED"):
		return psqlColumns(rel(), q), true
	case has("SELECT PG_CATALOG.PG_GET_VIEWDEF("):
		return c.psqlViewDefinition(rel()), true
	case has("SELECT C2.RELNAME, I.INDISPRIMARY, I.INDISUNIQUE, "):
		return psqlIndexes(rel()), true
	case has("SELECT R.CONNAME, PG_CATALOG.PG_GET_CONSTRAINTDEF(R.OID, TRUE) FROM PG_CATALOG.PG_CONSTRAINT R "):
		return psqlChecks(rel()), true
	case has("SELECT TRUE AS SAMETABLE, CONNAME, "):
		return psqlForeignKeys(rel(), searchPath), true
	case has("SELECT CONNAME, CONRELID::PG_CATALOG.REGCLASS AS ONTABLE, "):
		return c.psqlReferencedBy(rel(), searchPath), true
	case has("SELECT T.TGNAME, PG_CATALOG.PG_GET_TRIGGERDEF(T.OID, "):
		return c.psqlTriggers(rel()), true
	// Features the engine does not have: no rows, but the right shape.
	case has("SELECT POL.POLNAME, POL.POLPERMISSIVE, "):
		return psqlResult(6, nil), true
	case has("SELECT OID, STXRELID::PG_CATALOG.REGCLASS, "):
		return psqlResult(9, nil), true
	case has("SELECT PUBNAME") && strings.Contains(q, "PG_CATALOG.PG_PUBLICATION"):
		return psqlResult(3, nil), true
	case has("SELECT C.OID::PG_CATALOG.REGCLASS FROM PG_CATALOG.PG_CLASS C, PG_CATALOG.PG_INHERITS I "):
		return psqlResult(1, nil), true
	case has("SELECT C.OID::PG_CATALOG.REGCLASS, C.RELKIND, ") && strings.Contains(q, "PG_CATALOG.PG_INHERITS"):
		return psqlResult(4, nil), true
	// Listings.
	case has(`SELECT N.NSPNAME AS "SCHEMA", C.RELNAME AS "NAME", CASE C.RELKIND `) && strings.Contains(q, "C.RELKIND IN ('I',"):
		return c.psqlIndexList(query, searchPath), true
	case has(`SELECT N.NSPNAME AS "NAME", PG_CATALOG.PG_GET_USERBYID(N.NSPOWNER) AS "OWNER"`):
		return c.psqlSchemaList(), true
	case has(`SELECT D.DATNAME AS "NAME", PG_CATALOG.PG_GET_USERBYID(D.DATDBA) AS "OWNER", `):
		return c.psqlDatabaseList(), true
	case has(`SELECT N.NSPNAME AS "SCHEMA", P.PRONAME AS "NAME", PG_CATALOG.PG_GET_FUNCTION_RESULT(P.OID)`):
		return c.psqlFunctionList(searchPath), true
	}
	return nil, false
}

// psqlResult builds a result of the given width. psql prints listing headers
// from the column names and looks some describe columns up by name too.
func psqlResult(width int, rows [][]interface{}, names ...string) *SystemResult {
	cols := make([]string, width)
	for i := range cols {
		cols[i] = "col" + strconv.Itoa(i+1)
		if i < len(names) {
			cols[i] = names[i]
		}
	}
	return &SystemResult{Columns: cols, Rows: rows, Tag: fmt.Sprintf("SELECT %d", len(rows))}
}

func pgBool(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

// psqlRelations snapshots every table and view, ordered by schema and name.
func (c *Catalog) psqlRelations() []psqlRelation {
	var out []psqlRelation
	c.mu.RLock()
	for schema, tables := range c.tables {
		if IsSystemSchema(schema) {
			continue
		}
		for name, t := range tables {
			if isSystemTable(name) || strings.HasPrefix(name, "pg_") {
				continue
			}
			t.mu.RLock()
			r := psqlRelation{
				schema:      schema,
				name:        name,
				columns:     append([]Column(nil), t.Columns...),
				constraints: append([]Constraint(nil), t.Constraints...),
			}
			for idxName, idx := range t.Indexes {
				r.indexes = append(r.indexes, psqlIndex{name: idxName, columns: idx.ColumnNames, unique: idx.Unique})
			}
			t.mu.RUnlock()
			names := constraintNames(name, r.constraints)
			for i, con := range r.constraints {
				switch con.Type {
				case constants.ConstraintPrimaryKey:
					r.indexes = append(r.indexes, psqlIndex{name: names[i], columns: []string{con.ColumnName}, primary: true, unique: true, contype: "p"})
				case constants.ConstraintUnique:
					r.indexes = append(r.indexes, psqlIndex{name: names[i], columns: []string{con.ColumnName}, unique: true, contype: "u"})
				}
			}
			sort.Slice(r.indexes, func(i, j int) bool {
				a, b := r.indexes[i], r.indexes[j]
				if a.primary != b.primary {
					return a.primary
				}
				return a.name < b.name
			})
			out = append(out, r)
		}
	}
	for schema, views := range c.views {
		for name, v := range views {
			out = append(out, psqlRelation{schema: schema, name: name, view: true, columns: append([]Column(nil), v.Columns...)})
		}
	}
	c.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].schema != out[j].schema {
			return out[i].schema < out[j].schema
		}
		return out[i].name < out[j].name
	})
	return out
}

// constraintNames returns each constraint's name, deriving PostgreSQL's
// default (t_pkey, t_col_fkey, ...) for unnamed ones.
func constraintNames(table string, cons []Constraint) []string {
	names := make([]string, len(cons))
	used := map[string]int{}
	for i, con := range cons {
		name := con.Name
		if name == "" {
			switch con.Type {
			case constants.ConstraintPrimaryKey:
				name = table + "_pkey"
			case constants.ConstraintUnique:
				name = table + "_" + con.ColumnName + "_key"
			case constants.ConstraintForeignKey:
				name = table + "_" + con.ColumnName + "_fkey"
			default:
				name = table + "_check"
				if con.ColumnName != "" {
					name = table + "_" + con.ColumnName + "_check"
				}
			}
			if n := used[name]; n > 0 {
				used[name]++
				name += strconv.Itoa(n)
			} else {
				used[name] = 1
			}
		}
		names[i] = name
	}
	return names
}

// visibleSchemas is the search_path: the session schema, then public.
func visibleSchemas(searchPath string) []string {
	s := resolveDatabaseSchema(searchPath)
	if s == "public" {
		return []string{s}
	}
	return []string{s, "public"}
}

// qualifiedName writes a relation name as regclass would.
func qualifiedName(schema, name, searchPath string) string {
	for _, s := range visibleSchemas(searchPath) {
		if s == schema {
			return name
		}
	}
	return schema + "." + name
}

// psqlMatching returns the relations selected by the name and schema patterns
// of a psql query. Without a schema pattern only visible ones qualify.
func (c *Catalog) psqlMatching(query, searchPath string) []psqlRelation {
	compile := func(re *regexp.Regexp) *regexp.Regexp {
		if m := re.FindStringSubmatch(query); m != nil {
			// Unquoted names reach us lower-cased; the engine keeps the case
			// it was given, so match ignoring case.
			if compiled, err := regexp.Compile("(?i)" + m[1]); err == nil {
				return compiled
			}
		}
		return nil
	}
	name, schema := compile(psqlRelPattern), compile(psqlSchemaPattern)

	var out []psqlRelation
	seen := map[string]bool{}
	all := c.psqlRelations()
	add := func(r psqlRelation) {
		if name == nil || name.MatchString(r.name) {
			out = append(out, r)
		}
	}
	if schema != nil {
		for _, r := range all {
			if schema.MatchString(r.schema) {
				add(r)
			}
		}
		return out
	}
	for _, s := range visibleSchemas(searchPath) {
		for _, r := range all {
			if r.schema == s && !seen[r.name] { // the first schema hides the rest
				seen[r.name] = true
				add(r)
			}
		}
	}
	return out
}

// psqlLookup: c.oid, n.nspname, c.relname.
func (c *Catalog) psqlLookup(query, searchPath string) *SystemResult {
	var rows [][]interface{}
	for _, r := range c.psqlMatching(query, searchPath) {
		rows = append(rows, []interface{}{strconv.Itoa(int(relationOID(r.schema, r.name))), r.schema, r.name})
	}
	return psqlResult(3, rows)
}

// psqlDetails: the 15 pg_class attributes of one relation.
func (c *Catalog) psqlDetails(r psqlRelation) *SystemResult {
	if r.name == "" {
		return psqlResult(15, nil)
	}
	checks, hasFK := 0, false
	for _, con := range r.constraints {
		switch con.Type {
		case constants.ConstraintCheck:
			checks++
		case constants.ConstraintForeignKey:
			hasFK = true
		}
	}
	// psql only asks about keys and triggers when relhastriggers is set.
	triggers := hasFK
	if !r.view {
		triggers = triggers || len(c.tableTriggers(r.name)) > 0 || len(c.ForeignKeyReferencers(r.schema, r.name)) > 0
	}
	kind, replident := "r", "d"
	if r.view {
		kind, replident = "v", "n"
	}
	return psqlResult(15, [][]interface{}{{
		strconv.Itoa(checks), kind, pgBool(len(r.indexes) > 0), "f", pgBool(triggers),
		"f", "f", "f", "f", "", "0", "", "p", replident, "heap",
	}})
}

// psqlColumns: name, type, default, not null, collation, identity, generated,
// plus the columns \d+ adds to the upper-cased query q.
func psqlColumns(r psqlRelation, q string) *SystemResult {
	// Storage, compression, statistics target and description.
	var extra []interface{}
	for _, e := range []struct {
		marker string
		value  interface{}
	}{{"A.ATTSTORAGE", "p"}, {"A.ATTCOMPRESSION", ""}, {"A.ATTSTATTARGET", nil}, {"COL_DESCRIPTION(", nil}} {
		if strings.Contains(q, e.marker) {
			extra = append(extra, e.value)
		}
	}
	primary := map[string]bool{}
	for _, con := range r.constraints {
		if con.Type == constants.ConstraintPrimaryKey {
			primary[con.ColumnName] = true
		}
	}
	var rows [][]interface{}
	for _, col := range r.columns {
		var def interface{}
		switch col.DefaultKind {
		case "", "null":
		case "string":
			def = "'" + strings.ReplaceAll(col.DefaultValue, "'", "''") + "'"
		default:
			def = col.DefaultValue
		}
		identity := ""
		if col.Identity {
			identity = "d" // by default: explicit values are accepted
		}
		row := []interface{}{
			col.Name, formatTypeName(col.Type), def, pgBool(col.NotNull || primary[col.Name]), nil, identity, "",
		}
		rows = append(rows, append(row, extra...))
	}
	return psqlResult(7+len(extra), rows)
}

// psqlViewDefinition answers the view text \d+ prints.
func (c *Catalog) psqlViewDefinition(r psqlRelation) *SystemResult {
	var rows [][]interface{}
	if view, err := c.GetView(r.name, r.schema); err == nil && r.view && view.QueryText != "" {
		rows = [][]interface{}{{view.QueryText}}
	}
	return psqlResult(1, rows)
}

// formatTypeName renders a declared type the way format_type does.
func formatTypeName(declared string) string {
	switch t := strings.ToUpper(strings.TrimSpace(declared)); t {
	case "INT", "INTEGER", "INT4", "SERIAL":
		return "integer"
	case "BIGINT", "INT8", "BIGSERIAL":
		return "bigint"
	case "SMALLINT", "INT2":
		return "smallint"
	case "BOOL", "BOOLEAN":
		return "boolean"
	case "VARCHAR":
		return "character varying"
	case "CHAR":
		return "character"
	case "FLOAT", "FLOAT8", "DOUBLE":
		return "double precision"
	case "FLOAT4":
		return "real"
	case "DECIMAL":
		return "numeric"
	case "TIMESTAMP":
		return "timestamp without time zone"
	case "TIME":
		return "time without time zone"
	default:
		return strings.ToLower(t)
	}
}

// psqlIndexes: the 12 columns of the index query.
func psqlIndexes(r psqlRelation) *SystemResult {
	var rows [][]interface{}
	for _, idx := range r.indexes {
		cols := strings.Join(idx.columns, ", ")
		unique := ""
		if idx.unique {
			unique = "UNIQUE "
		}
		indexDef := fmt.Sprintf("CREATE %sINDEX %s ON %s.%s USING btree (%s)", unique, idx.name, r.schema, r.name, cols)
		var conDef, conType interface{}
		switch idx.contype {
		case "p":
			conDef, conType = "PRIMARY KEY ("+cols+")", "p"
		case "u":
			conDef, conType = "UNIQUE ("+cols+")", "u"
		}
		rows = append(rows, []interface{}{
			idx.name, pgBool(idx.primary), pgBool(idx.unique), "f", "t",
			indexDef, conDef, conType, "f", "f", "f", "0",
		})
	}
	return psqlResult(12, rows)
}

// psqlChecks: name and definition of each CHECK.
func psqlChecks(r psqlRelation) *SystemResult {
	names := constraintNames(r.name, r.constraints)
	var rows [][]interface{}
	for i, con := range r.constraints {
		if con.Type == constants.ConstraintCheck {
			rows = append(rows, []interface{}{names[i], "CHECK (" + con.CheckExpr + ")"})
		}
	}
	sortRowsByFirst(rows)
	return psqlResult(2, rows)
}

func foreignKeyDef(column, table, referenced, onUpdate, onDelete string) string {
	def := fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s(%s)", column, table, referenced)
	if onUpdate != "" && onUpdate != "NO ACTION" {
		def += " ON UPDATE " + onUpdate
	}
	if onDelete != "" && onDelete != "NO ACTION" {
		def += " ON DELETE " + onDelete
	}
	return def
}

// psqlForeignKeys: sametable, name, definition, table.
func psqlForeignKeys(r psqlRelation, searchPath string) *SystemResult {
	names := constraintNames(r.name, r.constraints)
	var rows [][]interface{}
	for i, con := range r.constraints {
		if con.Type != constants.ConstraintForeignKey {
			continue
		}
		rows = append(rows, []interface{}{
			"t", names[i],
			foreignKeyDef(con.ColumnName, con.ReferencedTable, con.ReferencedCol, con.OnUpdate, con.OnDelete),
			qualifiedName(r.schema, r.name, searchPath),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return fmt.Sprint(rows[i][1]) < fmt.Sprint(rows[j][1]) })
	return psqlResult(4, rows, "sametable", "conname", "condef", "ontable")
}

// psqlReferencedBy: name, child table, definition of each incoming key.
func (c *Catalog) psqlReferencedBy(r psqlRelation, searchPath string) *SystemResult {
	var rows [][]interface{}
	if r.name != "" && !r.view {
		relations := c.psqlRelations()
		parent := qualifiedName(r.schema, r.name, searchPath)
		for _, ref := range c.ForeignKeyReferencers(r.schema, r.name) {
			for _, child := range relations {
				if child.schema != ref.Schema || child.name != ref.TableName {
					continue
				}
				names := constraintNames(child.name, child.constraints)
				for i, con := range child.constraints {
					if con.Type != constants.ConstraintForeignKey || con.ColumnName != ref.FKColumn || con.ReferencedCol != ref.ReferencedCol {
						continue
					}
					row := []interface{}{
						names[i], qualifiedName(child.schema, child.name, searchPath),
						foreignKeyDef(con.ColumnName, parent, con.ReferencedCol, con.OnUpdate, con.OnDelete),
					}
					rows = append(rows, row)
				}
			}
		}
	}
	sortRowsByFirst(rows)
	return psqlResult(3, rows, "conname", "ontable", "condef")
}

func sortRowsByFirst(rows [][]interface{}) {
	sort.SliceStable(rows, func(i, j int) bool { return fmt.Sprint(rows[i][0]) < fmt.Sprint(rows[j][0]) })
}

// tableTriggers returns the triggers of a table (they are keyed by bare name).
func (c *Catalog) tableTriggers(table string) []*Trigger {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]*Trigger(nil), c.triggers[table]...)
}

// psqlTriggers: name, definition, enabled, internal, parent.
func (c *Catalog) psqlTriggers(r psqlRelation) *SystemResult {
	var rows [][]interface{}
	for _, t := range c.tableTriggers(r.name) {
		events := t.Events
		if len(events) == 0 {
			events = []string{t.Event}
		}
		def := fmt.Sprintf("CREATE TRIGGER %s %s %s ON %s.%s", t.Name, t.Timing, strings.Join(events, " OR "), r.schema, r.name)
		if t.ForEachRow {
			def += " FOR EACH ROW"
		}
		if t.ExecRoutine != "" {
			def += " EXECUTE FUNCTION " + t.ExecRoutine + "()"
		} else {
			def += " BEGIN " + strings.Join(strings.Fields(t.BodyText), " ") + " END"
		}
		rows = append(rows, []interface{}{t.Name, def, "O", "f", nil})
	}
	sortRowsByFirst(rows)
	return psqlResult(5, rows)
}

// psqlIndexList answers \di: schema, name, type, owner, table.
func (c *Catalog) psqlIndexList(query, searchPath string) *SystemResult {
	var name *regexp.Regexp
	if m := psqlRelPattern.FindStringSubmatch(query); m != nil {
		name, _ = regexp.Compile("(?i)" + m[1])
	}
	var rows [][]interface{}
	for _, schema := range visibleSchemas(searchPath) {
		for _, r := range c.psqlRelations() {
			if r.schema != schema {
				continue
			}
			for _, idx := range r.indexes {
				if name == nil || name.MatchString(idx.name) {
					rows = append(rows, []interface{}{schema, idx.name, "index", "postgres", r.name})
				}
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return fmt.Sprint(rows[i][0], " ", rows[i][1]) < fmt.Sprint(rows[j][0], " ", rows[j][1])
	})
	return psqlResult(5, rows, "Schema", "Name", "Type", "Owner", "Table")
}

// psqlSchemaList answers \dn: name, owner.
func (c *Catalog) psqlSchemaList() *SystemResult {
	names := []string{"public"}
	for _, s := range c.ListSchemas() {
		if s.Name != "public" && !IsSystemSchema(s.Name) {
			names = append(names, s.Name)
		}
	}
	sort.Strings(names)
	rows := make([][]interface{}, len(names))
	for i, n := range names {
		rows[i] = []interface{}{n, "postgres"}
	}
	return psqlResult(2, rows, "Name", "Owner")
}

// psqlDatabaseList answers \l.
func (c *Catalog) psqlDatabaseList() *SystemResult {
	names := []string{c.Name()}
	if c.cluster != nil {
		names = c.cluster.DatabaseNames()
	}
	rows := make([][]interface{}, len(names))
	for i, n := range names {
		rows[i] = []interface{}{n, "postgres", "UTF8", "libc", "C", "C", nil, nil, nil}
	}
	return psqlResult(9, rows, "Name", "Owner", "Encoding", "Locale Provider", "Collate", "Ctype", "Locale", "ICU Rules", "Access privileges")
}

// psqlFunctionList answers \df for the visible schemas.
func (c *Catalog) psqlFunctionList(searchPath string) *SystemResult {
	params := func(names, types []string) string {
		parts := make([]string, len(names))
		for i := range names {
			parts[i] = strings.TrimSpace(names[i] + " " + formatTypeName(types[i]))
		}
		return strings.Join(parts, ", ")
	}
	var rows [][]interface{}
	for _, schema := range visibleSchemas(searchPath) {
		for _, fn := range c.ListFunctions(schema) {
			var names, types, outNames, outTypes []string
			for _, p := range fn.Parameters {
				names, types = append(names, p.Name.Name), append(types, p.Type)
			}
			for _, r := range fn.Returns {
				outNames, outTypes = append(outNames, r.Name), append(outTypes, r.Type)
			}
			result := "void"
			switch {
			case len(fn.Returns) > 0:
				result = "TABLE(" + params(outNames, outTypes) + ")"
			case fn.ReturnsType != "":
				result = formatTypeName(fn.ReturnsType)
				if fn.SetOf {
					result = "SETOF " + result
				}
			}
			rows = append(rows, []interface{}{schema, fn.Name, result, params(names, types), "func"})
		}
	}
	// Procedures are not schema-qualified: they live in public.
	c.mu.RLock()
	for name, p := range c.procedures {
		var names, types []string
		for _, param := range p.Parameters {
			names, types = append(names, param.Name.Name), append(types, param.Type)
		}
		rows = append(rows, []interface{}{"public", name, nil, params(names, types), "proc"})
	}
	c.mu.RUnlock()
	sort.SliceStable(rows, func(i, j int) bool {
		return fmt.Sprint(rows[i][0], " ", rows[i][1]) < fmt.Sprint(rows[j][0], " ", rows[j][1])
	})
	return psqlResult(5, rows, "Schema", "Name", "Result data type", "Argument data types", "Type")
}

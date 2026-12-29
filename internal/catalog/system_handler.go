package catalog

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
)

// relationOID derives a stable object id for a table/view from its schema and
// name, so pg_class (relation listing) and pg_attribute (columns) agree on the
// same oid — a JDBC driver reads a table's oid from pg_class and then queries
// its columns with "WHERE attrelid = <oid>".
func relationOID(schema, name string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(schema + "." + name))
	return int32(100000 + h.Sum32()%1000000)
}

// oidFilterFromQuery extracts the numeric oid from a "c.oid = N" / "attrelid = N"
// predicate of an (upper-cased, parameter-substituted) query.
func oidFilterFromQuery(upper string) (int32, bool) {
	for _, key := range []string{"ATTRELID", "C.OID", "OID"} {
		idx := strings.Index(upper, key)
		for idx >= 0 {
			rest := strings.TrimLeft(upper[idx+len(key):], " ")
			if strings.HasPrefix(rest, "=") {
				rest = strings.TrimLeft(rest[1:], " ")
				j := 0
				for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
					j++
				}
				if j > 0 {
					if n, err := strconv.Atoi(rest[:j]); err == nil {
						return int32(n), true
					}
				}
			}
			next := strings.Index(upper[idx+len(key):], key)
			if next < 0 {
				break
			}
			idx = idx + len(key) + next
		}
	}
	return 0, false
}

// schemaOID derives a stable namespace oid from a schema name, so pg_namespace
// (the schema listing) and pg_class.relnamespace agree on the same id — a JDBC
// driver (DBeaver, pgAdmin) reads a schema's oid from pg_namespace and then
// lists that schema's relations with "WHERE relnamespace = <oid>". The fixed
// system/public oids match real PostgreSQL so clients that special-case them
// keep working.
func schemaOID(name string) int32 {
	switch name {
	case "public":
		return 2200
	case "pg_catalog":
		return 11
	case "information_schema":
		return 14704
	case "pg_toast":
		return 99
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return int32(16384 + h.Sum32()%1000000)
}

// oidEqFilter extracts the oid of a "<key> = N" predicate from an (upper-cased,
// parameter-substituted) query. Used to learn which namespace a driver's
// per-schema metadata query is asking about.
func oidEqFilter(upper, key string) (int32, bool) {
	idx := strings.Index(upper, key)
	for idx >= 0 {
		rest := strings.TrimLeft(upper[idx+len(key):], " ")
		if strings.HasPrefix(rest, "=") {
			rest = strings.TrimLeft(rest[1:], " ")
			j := 0
			for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
				j++
			}
			if j > 0 {
				if n, err := strconv.Atoi(rest[:j]); err == nil {
					return int32(n), true
				}
			}
		}
		next := strings.Index(upper[idx+len(key):], key)
		if next < 0 {
			break
		}
		idx = idx + len(key) + next
	}
	return 0, false
}

// relnamespaceFilter extracts the oid of a "relnamespace = N" predicate —
// DBeaver lists one schema's relations this way.
func relnamespaceFilter(upper string) (int32, bool) {
	return oidEqFilter(upper, "RELNAMESPACE")
}

// schemaForOID maps a namespace oid back to a schema name by scanning the known
// schemas (system plus user), returning "" when none matches.
func (c *Catalog) schemaForOID(oid int32) string {
	for _, fixed := range []string{"public", "pg_catalog", "information_schema", "pg_toast"} {
		if schemaOID(fixed) == oid {
			return fixed
		}
	}
	for _, s := range c.ListSchemas() {
		if schemaOID(s.Name) == oid {
			return s.Name
		}
	}
	return ""
}

// SystemResult represents a result from a system catalog query
type SystemResult struct {
	Columns []string
	Rows    [][]interface{}
	Tag     string
}

// HandleSystemQuery intercepts system catalog queries — generated from real PostgreSQL 17 responses
func (c *Catalog) HandleSystemQuery(query string) (*SystemResult, bool) {
	return c.HandleSystemQueryForDatabase(query, "public")
}

// HandleSystemQueryForSession answers a system-catalog query for a session on
// this catalog's database; only the schema matters here (the database is the
// catalog itself). Satisfies server.CatalogProvider for a single catalog.
func (c *Catalog) HandleSystemQueryForSession(query, _ string, schema string) (*SystemResult, bool) {
	return c.HandleSystemQueryForDatabase(query, schema)
}

// HandleSystemQueryForDatabase answers a system-catalog query; the second
// argument is the session schema (search_path head), "" meaning public.
func (c *Catalog) HandleSystemQueryForDatabase(query string, currentDatabase string) (*SystemResult, bool) {
	if currentDatabase == "" {
		currentDatabase = "public"
	}
	if result, ok := c.handlePsqlQuery(query, currentDatabase); ok {
		return result, true
	}
	upper := strings.ToUpper(strings.TrimSpace(query))
	for _, route := range systemRoutes {
		if route.match(upper) {
			result := route.handle(c, upper, currentDatabase)
			return projectSystemResult(query, result), true
		}
	}
	return nil, false
}

// projCol is one projected column: the source column to read from the canned
// result (lookup) and the output column name (out).
type projCol struct {
	lookup string
	out    string
}

// projectSystemResult narrows a canned system-catalog result to the columns a
// simple `SELECT col, col FROM ...` requested, so e.g. `SELECT nspname FROM
// pg_namespace` returns only nspname instead of every column. It applies ONLY to
// a plain column list (no *, no expressions/functions, no implicit aliases) whose
// every column exists in the canned result; anything else returns the result
// unchanged, preserving the exact shape the probe-style canned responses — and
// psql's positional `\d`/`\df` queries — depend on.
func projectSystemResult(query string, result *SystemResult) *SystemResult {
	if result == nil || len(result.Columns) == 0 {
		return result
	}
	cols, ok := simpleSelectColumns(query)
	if !ok {
		return result
	}
	idx := make([]int, len(cols))
	out := make([]string, len(cols))
	for i, col := range cols {
		pos := -1
		for j, rc := range result.Columns {
			if strings.EqualFold(rc, col.lookup) {
				pos = j
				break
			}
		}
		if pos == -1 {
			return result // a requested column is not in the canned result: keep it all
		}
		idx[i] = pos
		out[i] = col.out
	}
	rows := make([][]interface{}, len(result.Rows))
	for r, row := range result.Rows {
		nr := make([]interface{}, len(idx))
		for i, p := range idx {
			if p < len(row) {
				nr[i] = row[p]
			}
		}
		rows[r] = nr
	}
	return &SystemResult{Columns: out, Rows: rows, Tag: result.Tag}
}

// simpleSelectColumns extracts the column list of a plain `SELECT a, b.c AS d
// FROM ...` query. It returns ok=false for `SELECT *`, expressions/functions,
// implicit aliases, or anything it cannot read as a simple list of column
// references — so projection is applied only where it is unambiguous.
func simpleSelectColumns(query string) ([]projCol, bool) {
	q := strings.TrimSpace(query)
	if len(q) < 7 || !strings.EqualFold(q[:7], "SELECT ") {
		return nil, false
	}
	rest := q[7:]
	fromIdx := topLevelKeyword(rest, "FROM")
	if fromIdx < 0 {
		return nil, false
	}
	list := rest[:fromIdx]
	items := splitTopLevelCommas(list)
	if len(items) == 0 {
		return nil, false
	}
	cols := make([]projCol, 0, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" || it == "*" || strings.ContainsAny(it, "(*") {
			return nil, false
		}
		lookup, out := it, ""
		if a := topLevelKeyword(it, "AS"); a >= 0 {
			lookup = strings.TrimSpace(it[:a])
			out = strings.Trim(strings.TrimSpace(it[a+2:]), `"`)
		}
		if strings.ContainsAny(lookup, " \t") { // implicit alias (col alias): bail
			return nil, false
		}
		bare := lookup
		if d := strings.LastIndex(bare, "."); d >= 0 {
			bare = bare[d+1:]
		}
		bare = strings.Trim(bare, `"`)
		if !isPlainCatalogName(bare) {
			return nil, false
		}
		if out == "" {
			out = bare
		}
		cols = append(cols, projCol{lookup: bare, out: out})
	}
	return cols, true
}

// topLevelKeyword returns the byte index of the standalone keyword kw (matched
// case-insensitively, surrounded by spaces/boundaries) at parenthesis depth 0
// and outside single-quoted strings, or -1.
func topLevelKeyword(s, kw string) int {
	depth := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
		if depth != 0 {
			continue
		}
		if i+len(kw) <= len(s) && strings.EqualFold(s[i:i+len(kw)], kw) {
			before := i == 0 || s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '\n' || s[i-1] == '\r'
			afterPos := i + len(kw)
			after := afterPos >= len(s) || s[afterPos] == ' ' || s[afterPos] == '\t' || s[afterPos] == '\n' || s[afterPos] == '\r'
			if before && after {
				return i
			}
		}
	}
	return -1
}

// splitTopLevelCommas splits on commas at parenthesis depth 0, outside strings.
func splitTopLevelCommas(s string) []string {
	var parts []string
	depth := 0
	inStr := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// isPlainCatalogName reports whether s is a bare column identifier.
func isPlainCatalogName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// systemRoute maps a predicate over the upper-cased query to a handler that
// builds the canned or computed system-catalog result.
type systemRoute struct {
	match  func(upper string) bool
	handle func(c *Catalog, upper, currentDatabase string) *SystemResult
}

// hasAny reports whether the query contains any of the given substrings.
func hasAny(subs ...string) func(string) bool {
	return func(u string) bool {
		for _, s := range subs {
			if strings.Contains(u, s) {
				return true
			}
		}
		return false
	}
}

// canned returns a handler that always yields the same fixed SystemResult,
// used for the client-probe responses that carry no dynamic data.
func canned(cols []string, row []interface{}, tag string) func(*Catalog, string, string) *SystemResult {
	return func(*Catalog, string, string) *SystemResult {
		return &SystemResult{Columns: cols, Rows: [][]interface{}{row}, Tag: tag}
	}
}

// systemRoutes is the ordered pattern→response table for PostgreSQL system and
// information_schema queries. Routes are evaluated top to bottom (first match
// wins), so order is significant.
//
// NOTE: server/bypass.go intercepts a subset of these patterns BEFORE this
// handler is reached (checkBypass runs first in conn.go's query paths), so the
// overlapping entries below — pg_is_in_recovery, pg_replication_slots,
// extname='bdr', pg_stat_gssapi, "WHERE 1<>1" — act as a defensive fallback.
var systemRoutes = []systemRoute{
	{hasAny("CURRENT_SCHEMA()"), func(c *Catalog, _, db string) *SystemResult { return c.getCurrentSchema(db) }},
	{hasAny("CURRENT_DATABASE()"), func(c *Catalog, _, _ string) *SystemResult { return c.getCurrentDatabase() }},
	{hasAny("SHOW SEARCH_PATH"), func(c *Catalog, _, db string) *SystemResult { return c.getSearchPath(db) }},
	{hasAny("SELECT VERSION()"), func(c *Catalog, _, _ string) *SystemResult { return c.getVersion() }},
	{hasAny("FORMAT_TYPE(NULLIF"), func(c *Catalog, upper, _ string) *SystemResult { return c.getPgTypeFull(upper) }},
	{hasAny("PG_GET_KEYWORDS"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgKeywords() }},
	{hasAny("PG_CATALOG.PG_DATABASE", "FROM PG_DATABASE"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgDatabase() }},
	{func(u string) bool { return strings.Contains(u, "PG_SETTINGS") && strings.Contains(u, "RESET_VAL") },
		func(c *Catalog, _, db string) *SystemResult {
			// JDBC drivers read reset_val of search_path to learn the default schema.
			schema := resolveDatabaseSchema(db)
			val := "\"$user\", public"
			if schema != "public" {
				val = schema + ", public"
			}
			return &SystemResult{Columns: []string{"reset_val"}, Rows: [][]interface{}{{val}}, Tag: "SELECT 1"}
		}},
	{hasAny("PG_CATALOG.PG_SETTINGS", "FROM PG_SETTINGS"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgSettings() }},
	{isPsqlDtQuery, func(c *Catalog, upper, db string) *SystemResult {
		includeTables, includeViews := relationKindsFromQuery(upper)
		schema := resolveDatabaseSchema(db)
		// DBeaver's navigator lists one schema via "WHERE relnamespace = <oid>";
		// resolve it so each schema node shows its own relations.
		if oid, ok := relnamespaceFilter(upper); ok {
			if name := c.schemaForOID(oid); name != "" {
				schema = name
			}
		}
		return c.getDtRelations(schema, includeTables, includeViews)
	}},
	{hasAny("PG_CATALOG.PG_ROLES", "FROM PG_ROLES"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgRoles() }},
	{func(u string) bool {
		return strings.Contains(u, "FROM PG_CATALOG.PG_NAMESPACE") && !strings.Contains(u, "PG_CATALOG.PG_CLASS")
	}, func(c *Catalog, _, _ string) *SystemResult { return c.getPgNamespace() }},
	{hasAny("PG_CATALOG.PG_ENUM"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgEnum() }},
	// pg_attribute before pg_class: the column query joins both, and must be
	// answered as columns, not as a relation list.
	{hasAny("PG_CATALOG.PG_ATTRIBUTE"), func(c *Catalog, upper, _ string) *SystemResult { return c.getPgAttribute(upper) }},
	{hasAny("PG_CATALOG.PG_CLASS"), func(c *Catalog, upper, db string) *SystemResult { return c.getPgClass(upper, db) }},
	{hasAny("PG_CATALOG.PG_PROC", "FROM PG_PROC"), func(c *Catalog, upper, db string) *SystemResult { return c.getPgProc(upper, db) }},
	{hasAny("PG_DEPEND"), func(c *Catalog, _, _ string) *SystemResult { return getPgDepend() }},
	{hasAny("PG_CATALOG.PG_CONSTRAINT"), func(c *Catalog, _, _ string) *SystemResult { return c.getPgConstraint() }},
	{hasAny("PG_IS_IN_RECOVERY", "PG_IS_WAL_REPLAY_PAUSED"),
		canned([]string{"inrecovery", "isreplaypaused"}, []interface{}{false, false}, "SELECT 1")},
	{hasAny("PG_REPLICATION_SLOTS"),
		canned([]string{"count"}, []interface{}{int32(0)}, "SELECT 1")},
	{hasAny("EXTNAME='BDR'"),
		canned([]string{"type"}, []interface{}{""}, "SELECT 1")},
	{hasAny("PG_STAT_GSSAPI"),
		canned([]string{"gss_authenticated", "encrypted"}, []interface{}{false, false}, "SELECT 1")},
	{hasAny("INFORMATION_SCHEMA.TABLES"), func(c *Catalog, _, db string) *SystemResult { return c.getISchemaTables(db) }},
	{hasAny("INFORMATION_SCHEMA.COLUMNS"), func(c *Catalog, _, db string) *SystemResult { return c.getISchemaColumns(db) }},
	{hasAny("INFORMATION_SCHEMA.ROUTINES"), func(c *Catalog, _, db string) *SystemResult { return c.getISchemaRoutines(db) }},
	{hasAny("INFORMATION_SCHEMA."), func(c *Catalog, _, _ string) *SystemResult { return emptyResult("SELECT 0") }},
	{hasAny("WHERE 1<>1"), func(c *Catalog, _, _ string) *SystemResult { return emptyResult("SELECT 0") }},
	{hasAny("PG_CATALOG."), func(c *Catalog, _, _ string) *SystemResult { return emptyResult("SELECT 0") }},
}

func isPsqlDtQuery(upperQuery string) bool {
	if strings.Contains(upperQuery, "PG_TABLE_IS_VISIBLE") &&
		strings.Contains(upperQuery, "PG_CATALOG.PG_CLASS") &&
		strings.Contains(upperQuery, "PG_CATALOG.PG_NAMESPACE") {
		return true
	}

	// Fallback for alternate psql formulations where aliases/order differ.
	return strings.Contains(upperQuery, "RELKIND") &&
		strings.Contains(upperQuery, "PG_CATALOG.PG_CLASS") &&
		strings.Contains(upperQuery, "PG_CATALOG.PG_NAMESPACE")
}

func relationKindsFromQuery(upperQuery string) (bool, bool) {
	filterSegment := upperQuery
	if idx := strings.Index(upperQuery, "RELKIND IN ("); idx >= 0 {
		segment := upperQuery[idx:]
		if end := strings.Index(segment, ")"); end > 0 {
			filterSegment = segment[:end+1]
		}
	}

	includeTables := strings.Contains(filterSegment, "'R'") || strings.Contains(filterSegment, "'P'")
	includeViews := strings.Contains(filterSegment, "'V'")

	if !includeTables && !includeViews {
		// Default defensivo para queries de relaciones no estándar.
		includeTables = true
	}

	return includeTables, includeViews
}

func (c *Catalog) getCurrentSchema(currentDatabase string) *SystemResult {
	schema := resolveDatabaseSchema(currentDatabase)
	return &SystemResult{
		Columns: []string{"current_schema", "session_user"},
		Rows: [][]interface{}{
			{schema, "postgres"},
		},
		Tag: "SELECT 1",
	}
}

func (c *Catalog) getDtRelations(currentDatabase string, includeTables bool, includeViews bool) *SystemResult {
	targetSchema := resolveDatabaseSchema(currentDatabase)

	c.mu.RLock()
	tables := c.tables[targetSchema]
	views := c.views[targetSchema]
	c.mu.RUnlock()

	rows := make([][]interface{}, 0, len(tables)+len(views))
	if includeTables {
		for name := range tables {
			if strings.HasPrefix(name, "pg_catalog.") || strings.HasPrefix(name, "pg_") {
				continue
			}
			rows = append(rows, []interface{}{targetSchema, name, "table", "postgres"})
		}
	}
	if includeViews {
		for name := range views {
			rows = append(rows, []interface{}{targetSchema, name, "view", "postgres"})
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		leftSchema := fmt.Sprintf("%v", rows[i][0])
		rightSchema := fmt.Sprintf("%v", rows[j][0])
		if leftSchema != rightSchema {
			return leftSchema < rightSchema
		}
		leftName := fmt.Sprintf("%v", rows[i][1])
		rightName := fmt.Sprintf("%v", rows[j][1])
		return leftName < rightName
	})

	return &SystemResult{
		Columns: []string{"Schema", "Name", "Type", "Owner"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

// getPgRoles answers a JDBC driver's role enumeration (used to resolve object
// owners). Returning at least the postgres superuser lets a client resolve
// nspowner/relowner, without which some drivers skip every schema. Columns
// follow the common "a.oid, a.*, description" projection.
func (c *Catalog) getPgRoles() *SystemResult {
	return &SystemResult{
		Columns: []string{
			"oid", "rolname", "rolsuper", "rolinherit", "rolcreaterole", "rolcreatedb",
			"rolcanlogin", "rolreplication", "rolconnlimit", "rolbypassrls", "description",
		},
		Rows: [][]interface{}{
			{int32(10), "postgres", true, true, true, true, true, true, int32(-1), true, nil},
		},
		Tag: "SELECT 1",
	}
}

// getPgNamespace lists the system schemas plus every user schema, so \dn and
// pg_namespace reflect CREATE SCHEMA. All namespaces are owned by the postgres
// role (oid 10) so a client can resolve the owner (an unresolvable owner makes
// some drivers drop the schema).
func (c *Catalog) getPgNamespace() *SystemResult {
	rows := [][]interface{}{
		{int32(14704), int32(14704), "information_schema", int32(10), "{postgres=UC/postgres,=U/postgres}", nil},
		{int32(11), int32(11), "pg_catalog", int32(10), "{postgres=UC/postgres,=U/postgres}", "system catalog schema"},
		{int32(99), int32(99), "pg_toast", int32(10), nil, "reserved schema for TOAST tables"},
		{int32(2200), int32(2200), "public", int32(10), "{postgres=UC/postgres,=U/postgres}", "standard public schema"},
	}
	for _, s := range c.ListSchemas() {
		if s.Name == "public" {
			continue
		}
		oid := schemaOID(s.Name)
		rows = append(rows, []interface{}{oid, oid, s.Name, int32(10), nil, nil})
	}
	return &SystemResult{
		Columns: []string{"oid", "oid_1", "nspname", "nspowner", "nspacl", "description"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

// getCurrentDatabase answers SELECT current_database() with the catalog's
// database name (the request/connection database).
func (c *Catalog) getCurrentDatabase() *SystemResult {
	return &SystemResult{
		Columns: []string{"current_database"},
		Rows:    [][]interface{}{{c.Name()}},
		Tag:     "SELECT 1",
	}
}

// getSearchPath answers SHOW search_path with the session schema first.
func (c *Catalog) getSearchPath(currentSchema string) *SystemResult {
	schema := resolveDatabaseSchema(currentSchema)
	path := "\"$user\", public"
	if schema != "public" {
		path = schema + ", public"
	}
	return &SystemResult{
		Columns: []string{"search_path"},
		Rows:    [][]interface{}{{path}},
		Tag:     "SELECT 1",
	}
}

// databaseOID derives a stable object id from the database name, so clients
// that cache pg_database.oid (pgAdmin, DBeaver) keep working across CREATE/DROP
// of other databases and across restarts. The default database is 1.
func databaseOID(name string) int {
	if name == DefaultDatabase {
		return 1
	}
	h := fnv.New32a()
	h.Write([]byte(name))
	return 16384 + int(h.Sum32()%1000000)
}

// getPgDatabase lists the databases of the cluster (\l, pg_database).
func (c *Catalog) getPgDatabase() *SystemResult {
	columns := []string{"oid", "datname", "datdba", "encoding", "datcollate", "datctype", "datlocprovider", "daticulocale", "daticurules", "datacl", "datcollversion", "datallowconn", "datistemplate"}

	names := []string{c.Name()}
	if c.cluster != nil {
		names = c.cluster.DatabaseNames()
	}
	rows := make([][]interface{}, 0, len(names))
	for _, name := range names {
		rows = append(rows, []interface{}{databaseOID(name), name, 10, 6, "C", "C", "c", "", "", "", "", true, false})
	}
	return &SystemResult{Columns: columns, Rows: rows, Tag: fmt.Sprintf("SELECT %d", len(rows))}
}

func (c *Catalog) getPgSettings() *SystemResult {
	return &SystemResult{
		Columns: []string{"name", "setting", "unit", "category", "short_desc", "extra_desc", "context", "vartype", "source", "min_val", "max_val", "enumvals", "boot_val", "reset_val", "sourcefile", "sourceline", "pending_restart"},
		Rows: [][]interface{}{
			{"standard_conforming_strings", "on", nil, "Compatibilidad de Versión y Plataforma / Versiones Anteriores de PostgreSQL", "Provoca que las cadenas '...' traten las barras inclinadas inversas (\\) en forma literal.", nil, "user", "bool", "default", nil, nil, nil, "on", "on", nil, nil, "f"},
		},
		Tag: "SELECT 1",
	}
}

func (c *Catalog) getPgKeywords() *SystemResult {
	return &SystemResult{
		Columns: []string{"string_agg"},
		Rows: [][]interface{}{
			{"abort,absent,access,aggregate,also,analyse,analyze,attach,backward,bit,cache,checkpoint,class,cluster,columns,comment,comments,compression,concurrently,conditional,configuration,conflict,connection,content,conversion,copy,cost,csv,current_catalog,current_schema,database,delimiter,delimiters,depends,detach,dictionary,disable,discard,do,document,empty,enable,encoding,encrypted,enum,error,event,exclusive,explain,expression,extension,family,finalize,force,format,forward,freeze,functions,generated,greatest,groups,handler,header,if,ilike,immutable,implicit,import,include,indent,index,indexes,inherit,inherits,inline,instead,isnull,json,json_array,json_arrayagg,json_exists,json_object,json_objectagg,json_query,json_scalar,json_serialize,json_table,json_value,keep,keys,label,leakproof,least,limit,listen,load,location,lock,locked,logged,mapping,materialized,merge_action,mode,move,nested,nfc,nfd,nfkc,nfkd,nothing,notify,notnull,nowait,off,offset,oids,omit,operator,owned,owner,parallel,parser,passing,password,plan,plans,policy,prepared,procedural,procedures,program,publication,quote,quotes,reassign,recheck,refresh,reindex,rename,replace,replica,reset,restrict,returning,routines,rule,scalar,schemas,sequences,server,setof,share,show,skip,snapshot,stable,standalone,statistics,stdin,stdout,storage,stored,strict,string,strip,subscription,support,sysid,tables,tablespace,target,temp,template,text,truncate,trusted,types,unconditional,unencrypted,unlisten,unlogged,until,vacuum,valid,validate,validator,variadic,verbose,version,views,volatile,whitespace,wrapper,xml,xmlattributes,xmlconcat,xmlelement,xmlexists,xmlforest,xmlnamespaces,xmlparse,xmlpi,xmlroot,xmlserialize,xmltable,yes"},
		},
		Tag: "SELECT 1",
	}
}

func (c *Catalog) getVersion() *SystemResult {
	return &SystemResult{
		Columns: []string{"version"},
		Rows: [][]interface{}{
			{"PostgreSQL 17.8 on x86_64-windows, compiled by msvc-19.44.35222, 64-bit"},
		},
		Tag: "SELECT 1",
	}
}

func (c *Catalog) getPgEnum() *SystemResult {
	return &SystemResult{
		Columns: []string{"oid", "enumtypid", "enumsortorder", "enumlabel"},
		Rows:    [][]interface{}{},
		Tag:     "SELECT 0",
	}
}

// typnameFilter extracts the value of a `typname = 'X'` predicate from an
// upper-cased query (after parameter substitution), so a type lookup by name
// returns only that type.
func typnameFilter(upper string) (string, bool) {
	search := upper
	for {
		idx := strings.Index(search, "TYPNAME")
		if idx < 0 {
			return "", false
		}
		rest := strings.TrimLeft(search[idx+len("TYPNAME"):], " ")
		if strings.HasPrefix(rest, "=") { // a `typname = '...'` predicate, not a SELECT-list ref
			rest = strings.TrimLeft(rest[1:], " ")
			if strings.HasPrefix(rest, "'") {
				rest = rest[1:]
				if end := strings.Index(rest, "'"); end >= 0 {
					return rest[:end], true
				}
			}
		}
		search = search[idx+len("TYPNAME"):]
	}
}

func (c *Catalog) getPgTypeFull(upper string) *SystemResult {
	cols := []string{"oid", "oid_1", "typname", "typnamespace", "typowner", "typlen", "typbyval", "typtype", "typcategory", "typispreferred", "typisdefined", "typdelim", "typrelid", "typsubscript", "typelem", "typarray", "typinput", "typoutput", "typreceive", "typsend", "typmodin", "typmodout", "typanalyze", "typalign", "typstorage", "typnotnull", "typbasetype", "typtypmod", "typndims", "typcollation", "typdefaultbin", "typdefault", "typacl", "relkind", "base_type_name", "description"}
	res := c.pgTypeRows(cols)
	// A lookup by name (DBeaver resolves each column's type this way) returns
	// only the matching row; the name is at column index 2 (typname).
	if want, ok := typnameFilter(upper); ok {
		filtered := make([][]interface{}, 0, 1)
		for _, row := range res {
			if len(row) > 2 && strings.EqualFold(fmt.Sprintf("%v", row[2]), want) {
				filtered = append(filtered, row)
			}
		}
		res = filtered
	}
	return &SystemResult{Columns: cols, Rows: res, Tag: fmt.Sprintf("SELECT %d", len(res))}
}

func (c *Catalog) pgTypeRows(_ []string) [][]interface{} {
	return [][]interface{}{
			{"16", "16", "bool", "11", "10", "1", "t", "b", "B", "t", "t", ",", "0", "-", "0", "1000", "boolin", "boolout", "boolrecv", "boolsend", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "boolean, format 't'/'f'"},
			{"17", "17", "bytea", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "1001", "byteain", "byteaout", "bytearecv", "byteasend", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "variable-length string, binary values escaped"},
			{"18", "18", "char", "11", "10", "1", "t", "b", "Z", "f", "t", ",", "0", "-", "0", "1002", "charin", "charout", "charrecv", "charsend", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "single character"},
			{"19", "19", "name", "11", "10", "64", "f", "b", "S", "f", "t", ",", "0", "raw_array_subscript_handler", "18", "1003", "namein", "nameout", "namerecv", "namesend", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "950", nil, nil, nil, nil, nil, "63-byte type for storing system identifiers"},
			{"20", "20", "int8", "11", "10", "8", "t", "b", "N", "f", "t", ",", "0", "-", "0", "1016", "int8in", "int8out", "int8recv", "int8send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "~18 digit integer, 8-byte storage"},
			{"21", "21", "int2", "11", "10", "2", "t", "b", "N", "f", "t", ",", "0", "-", "0", "1005", "int2in", "int2out", "int2recv", "int2send", "-", "-", "-", "s", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "-32 thousand to 32 thousand, 2-byte storage"},
			{"22", "22", "int2vector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "21", "1006", "int2vectorin", "int2vectorout", "int2vectorrecv", "int2vectorsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "array of int2, used in system tables"},
			{"23", "23", "int4", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "1007", "int4in", "int4out", "int4recv", "int4send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "-2 billion to 2 billion integer, 4-byte storage"},
			{"24", "24", "regproc", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "1008", "regprocin", "regprocout", "regprocrecv", "regprocsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered procedure"},
			{"25", "25", "text", "11", "10", "-1", "f", "b", "S", "t", "t", ",", "0", "-", "0", "1009", "textin", "textout", "textrecv", "textsend", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "variable-length string, no limit specified"},
			{"26", "26", "oid", "11", "10", "4", "t", "b", "N", "t", "t", ",", "0", "-", "0", "1028", "oidin", "oidout", "oidrecv", "oidsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "object identifier(oid), maximum 4 billion"},
			{"27", "27", "tid", "11", "10", "6", "f", "b", "U", "f", "t", ",", "0", "-", "0", "1010", "tidin", "tidout", "tidrecv", "tidsend", "-", "-", "-", "s", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "tuple physical location, format '(block,offset)'"},
			{"28", "28", "xid", "11", "10", "4", "t", "b", "U", "f", "t", ",", "0", "-", "0", "1011", "xidin", "xidout", "xidrecv", "xidsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "transaction id"},
			{"29", "29", "cid", "11", "10", "4", "t", "b", "U", "f", "t", ",", "0", "-", "0", "1012", "cidin", "cidout", "cidrecv", "cidsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "command identifier type, sequence in transaction id"},
			{"30", "30", "oidvector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "26", "1013", "oidvectorin", "oidvectorout", "oidvectorrecv", "oidvectorsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "array of oids, used in system tables"},
			{"114", "114", "json", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "199", "json_in", "json_out", "json_recv", "json_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "JSON stored as text"},
			{"142", "142", "xml", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "143", "xml_in", "xml_out", "xml_recv", "xml_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "XML content"},
			{"194", "194", "pg_node_tree", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "pg_node_tree_in", "pg_node_tree_out", "pg_node_tree_recv", "pg_node_tree_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "string representing an internal node tree"},
			{"3361", "3361", "pg_ndistinct", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "pg_ndistinct_in", "pg_ndistinct_out", "pg_ndistinct_recv", "pg_ndistinct_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "multivariate ndistinct coefficients"},
			{"3402", "3402", "pg_dependencies", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "pg_dependencies_in", "pg_dependencies_out", "pg_dependencies_recv", "pg_dependencies_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "multivariate dependencies"},
			{"5017", "5017", "pg_mcv_list", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "pg_mcv_list_in", "pg_mcv_list_out", "pg_mcv_list_recv", "pg_mcv_list_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "multivariate MCV list"},
			{"32", "32", "pg_ddl_command", "11", "10", "8", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "pg_ddl_command_in", "pg_ddl_command_out", "pg_ddl_command_recv", "pg_ddl_command_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "internal type for passing CollectedCommand"},
			{"5069", "5069", "xid8", "11", "10", "8", "t", "b", "U", "f", "t", ",", "0", "-", "0", "271", "xid8in", "xid8out", "xid8recv", "xid8send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "full transaction id"},
			{"600", "600", "point", "11", "10", "16", "f", "b", "G", "f", "t", ",", "0", "raw_array_subscript_handler", "701", "1017", "point_in", "point_out", "point_recv", "point_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric point, format '(x,y)'"},
			{"601", "601", "lseg", "11", "10", "32", "f", "b", "G", "f", "t", ",", "0", "raw_array_subscript_handler", "600", "1018", "lseg_in", "lseg_out", "lseg_recv", "lseg_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric line segment, format '[point1,point2]'"},
			{"602", "602", "path", "11", "10", "-1", "f", "b", "G", "f", "t", ",", "0", "-", "0", "1019", "path_in", "path_out", "path_recv", "path_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric path, format '(point1,...)'"},
			{"603", "603", "box", "11", "10", "32", "f", "b", "G", "f", "t", ";", "0", "raw_array_subscript_handler", "600", "1020", "box_in", "box_out", "box_recv", "box_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric box, format 'lower left point,upper right point'"},
			{"604", "604", "polygon", "11", "10", "-1", "f", "b", "G", "f", "t", ",", "0", "-", "0", "1027", "poly_in", "poly_out", "poly_recv", "poly_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric polygon, format '(point1,...)'"},
			{"628", "628", "line", "11", "10", "24", "f", "b", "G", "f", "t", ",", "0", "raw_array_subscript_handler", "701", "629", "line_in", "line_out", "line_recv", "line_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric line, formats '{A,B,C}'/'[point1,point2]'"},
			{"700", "700", "float4", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "1021", "float4in", "float4out", "float4recv", "float4send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "single-precision floating point number, 4-byte storage"},
			{"701", "701", "float8", "11", "10", "8", "t", "b", "N", "t", "t", ",", "0", "-", "0", "1022", "float8in", "float8out", "float8recv", "float8send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "double-precision floating point number, 8-byte storage"},
			{"705", "705", "unknown", "11", "10", "-2", "f", "p", "X", "f", "t", ",", "0", "-", "0", "0", "unknownin", "unknownout", "unknownrecv", "unknownsend", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing an undetermined type"},
			{"718", "718", "circle", "11", "10", "24", "f", "b", "G", "f", "t", ",", "0", "-", "0", "719", "circle_in", "circle_out", "circle_recv", "circle_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "geometric circle, format '<center point,radius>'"},
			{"790", "790", "money", "11", "10", "8", "t", "b", "N", "f", "t", ",", "0", "-", "0", "791", "cash_in", "cash_out", "cash_recv", "cash_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "monetary amounts, $d,ddd.cc"},
			{"829", "829", "macaddr", "11", "10", "6", "f", "b", "U", "f", "t", ",", "0", "-", "0", "1040", "macaddr_in", "macaddr_out", "macaddr_recv", "macaddr_send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "XX:XX:XX:XX:XX:XX, MAC address"},
			{"869", "869", "inet", "11", "10", "-1", "f", "b", "I", "t", "t", ",", "0", "-", "0", "1041", "inet_in", "inet_out", "inet_recv", "inet_send", "-", "-", "-", "i", "m", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "IP address/netmask, host address, netmask optional"},
			{"650", "650", "cidr", "11", "10", "-1", "f", "b", "I", "f", "t", ",", "0", "-", "0", "651", "cidr_in", "cidr_out", "cidr_recv", "cidr_send", "-", "-", "-", "i", "m", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "network IP address/netmask, network address"},
			{"774", "774", "macaddr8", "11", "10", "8", "f", "b", "U", "f", "t", ",", "0", "-", "0", "775", "macaddr8_in", "macaddr8_out", "macaddr8_recv", "macaddr8_send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "XX:XX:XX:XX:XX:XX:XX:XX, MAC address"},
			{"1033", "1033", "aclitem", "11", "10", "16", "f", "b", "U", "f", "t", ",", "0", "-", "0", "1034", "aclitemin", "aclitemout", "-", "-", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "access control list"},
			{"1042", "1042", "bpchar", "11", "10", "-1", "f", "b", "S", "f", "t", ",", "0", "-", "0", "1014", "bpcharin", "bpcharout", "bpcharrecv", "bpcharsend", "bpchartypmodin", "bpchartypmodout", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "'char(length)' blank-padded string, fixed storage length"},
			{"1043", "1043", "varchar", "11", "10", "-1", "f", "b", "S", "f", "t", ",", "0", "-", "0", "1015", "varcharin", "varcharout", "varcharrecv", "varcharsend", "varchartypmodin", "varchartypmodout", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "'varchar(length)' non-blank-padded string, variable storage length"},
			{"1082", "1082", "date", "11", "10", "4", "t", "b", "D", "f", "t", ",", "0", "-", "0", "1182", "date_in", "date_out", "date_recv", "date_send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "date"},
			{"1083", "1083", "time", "11", "10", "8", "t", "b", "D", "f", "t", ",", "0", "-", "0", "1183", "time_in", "time_out", "time_recv", "time_send", "timetypmodin", "timetypmodout", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "time of day"},
			{"1114", "1114", "timestamp", "11", "10", "8", "t", "b", "D", "f", "t", ",", "0", "-", "0", "1115", "timestamp_in", "timestamp_out", "timestamp_recv", "timestamp_send", "timestamptypmodin", "timestamptypmodout", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "date and time"},
			{"1184", "1184", "timestamptz", "11", "10", "8", "t", "b", "D", "t", "t", ",", "0", "-", "0", "1185", "timestamptz_in", "timestamptz_out", "timestamptz_recv", "timestamptz_send", "timestamptztypmodin", "timestamptztypmodout", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "date and time with time zone"},
			{"1186", "1186", "interval", "11", "10", "16", "f", "b", "T", "t", "t", ",", "0", "-", "0", "1187", "interval_in", "interval_out", "interval_recv", "interval_send", "intervaltypmodin", "intervaltypmodout", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "time interval, format 'number units ...'"},
			{"1266", "1266", "timetz", "11", "10", "12", "f", "b", "D", "f", "t", ",", "0", "-", "0", "1270", "timetz_in", "timetz_out", "timetz_recv", "timetz_send", "timetztypmodin", "timetztypmodout", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "time of day with time zone"},
			{"1560", "1560", "bit", "11", "10", "-1", "f", "b", "V", "f", "t", ",", "0", "-", "0", "1561", "bit_in", "bit_out", "bit_recv", "bit_send", "bittypmodin", "bittypmodout", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "fixed-length bit string"},
			{"1562", "1562", "varbit", "11", "10", "-1", "f", "b", "V", "t", "t", ",", "0", "-", "0", "1563", "varbit_in", "varbit_out", "varbit_recv", "varbit_send", "varbittypmodin", "varbittypmodout", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "variable-length bit string"},
			{"1700", "1700", "numeric", "11", "10", "-1", "f", "b", "N", "f", "t", ",", "0", "-", "0", "1231", "numeric_in", "numeric_out", "numeric_recv", "numeric_send", "numerictypmodin", "numerictypmodout", "-", "i", "m", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "'numeric(precision, scale)' arbitrary precision number"},
			{"1790", "1790", "refcursor", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "2201", "textin", "textout", "textrecv", "textsend", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "reference to cursor (portal name)"},
			{"2202", "2202", "regprocedure", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "2207", "regprocedurein", "regprocedureout", "regprocedurerecv", "regproceduresend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered procedure (with args)"},
			{"2203", "2203", "regoper", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "2208", "regoperin", "regoperout", "regoperrecv", "regopersend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered operator"},
			{"2204", "2204", "regoperator", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "2209", "regoperatorin", "regoperatorout", "regoperatorrecv", "regoperatorsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered operator (with args)"},
			{"2205", "2205", "regclass", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "2210", "regclassin", "regclassout", "regclassrecv", "regclasssend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered class"},
			{"4191", "4191", "regcollation", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "4192", "regcollationin", "regcollationout", "regcollationrecv", "regcollationsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered collation"},
			{"2206", "2206", "regtype", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "2211", "regtypein", "regtypeout", "regtyperecv", "regtypesend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered type"},
			{"4096", "4096", "regrole", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "4097", "regrolein", "regroleout", "regrolerecv", "regrolesend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered role"},
			{"4089", "4089", "regnamespace", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "4090", "regnamespacein", "regnamespaceout", "regnamespacerecv", "regnamespacesend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered namespace"},
			{"2950", "2950", "uuid", "11", "10", "16", "f", "b", "U", "f", "t", ",", "0", "-", "0", "2951", "uuid_in", "uuid_out", "uuid_recv", "uuid_send", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "UUID"},
			{"3220", "3220", "pg_lsn", "11", "10", "8", "t", "b", "U", "f", "t", ",", "0", "-", "0", "3221", "pg_lsn_in", "pg_lsn_out", "pg_lsn_recv", "pg_lsn_send", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "PostgreSQL LSN"},
			{"3614", "3614", "tsvector", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "3643", "tsvectorin", "tsvectorout", "tsvectorrecv", "tsvectorsend", "-", "-", "ts_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "text representation for text search"},
			{"3642", "3642", "gtsvector", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "3644", "gtsvectorin", "gtsvectorout", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "GiST index internal text representation for text search"},
			{"3615", "3615", "tsquery", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "3645", "tsqueryin", "tsqueryout", "tsqueryrecv", "tsquerysend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "query representation for text search"},
			{"3734", "3734", "regconfig", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "3735", "regconfigin", "regconfigout", "regconfigrecv", "regconfigsend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered text search configuration"},
			{"3769", "3769", "regdictionary", "11", "10", "4", "t", "b", "N", "f", "t", ",", "0", "-", "0", "3770", "regdictionaryin", "regdictionaryout", "regdictionaryrecv", "regdictionarysend", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "registered text search dictionary"},
			{"3802", "3802", "jsonb", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "jsonb_subscript_handler", "0", "3807", "jsonb_in", "jsonb_out", "jsonb_recv", "jsonb_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "Binary JSON"},
			{"4072", "4072", "jsonpath", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "4073", "jsonpath_in", "jsonpath_out", "jsonpath_recv", "jsonpath_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "JSON path"},
			{"2970", "2970", "txid_snapshot", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "2949", "txid_snapshot_in", "txid_snapshot_out", "txid_snapshot_recv", "txid_snapshot_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "transaction snapshot"},
			{"5038", "5038", "pg_snapshot", "11", "10", "-1", "f", "b", "U", "f", "t", ",", "0", "-", "0", "5039", "pg_snapshot_in", "pg_snapshot_out", "pg_snapshot_recv", "pg_snapshot_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "transaction snapshot"},
			{"3904", "3904", "int4range", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3905", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of integers"},
			{"3906", "3906", "numrange", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3907", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of numerics"},
			{"3908", "3908", "tsrange", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3909", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of timestamps without time zone"},
			{"3910", "3910", "tstzrange", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3911", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of timestamps with time zone"},
			{"3912", "3912", "daterange", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3913", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of dates"},
			{"3926", "3926", "int8range", "11", "10", "-1", "f", "r", "R", "f", "t", ",", "0", "-", "0", "3927", "range_in", "range_out", "range_recv", "range_send", "-", "-", "range_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "range of bigints"},
			{"4451", "4451", "int4multirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6150", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of integers"},
			{"4532", "4532", "nummultirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6151", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of numerics"},
			{"4533", "4533", "tsmultirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6152", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of timestamps without time zone"},
			{"4534", "4534", "tstzmultirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6153", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of timestamps with time zone"},
			{"4535", "4535", "datemultirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6155", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of dates"},
			{"4536", "4536", "int8multirange", "11", "10", "-1", "f", "m", "R", "f", "t", ",", "0", "-", "0", "6157", "multirange_in", "multirange_out", "multirange_recv", "multirange_send", "-", "-", "multirange_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "multirange of bigints"},
			{"2249", "2249", "record", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "2287", "record_in", "record_out", "record_recv", "record_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing any composite type"},
			{"2287", "2287", "_record", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "array_subscript_handler", "2249", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2275", "2275", "cstring", "11", "10", "-2", "f", "p", "P", "f", "t", ",", "0", "-", "0", "1263", "cstring_in", "cstring_out", "cstring_recv", "cstring_send", "-", "-", "-", "c", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "C-style string"},
			{"2276", "2276", "any", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "any_in", "any_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing any type"},
			{"2277", "2277", "anyarray", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anyarray_in", "anyarray_out", "anyarray_recv", "anyarray_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic array type"},
			{"2278", "2278", "void", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "void_in", "void_out", "void_recv", "void_send", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of a function with no real result"},
			{"2279", "2279", "trigger", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "trigger_in", "trigger_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of a trigger function"},
			{"3838", "3838", "event_trigger", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "event_trigger_in", "event_trigger_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of an event trigger function"},
			{"2280", "2280", "language_handler", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "language_handler_in", "language_handler_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of a language handler function"},
			{"2281", "2281", "internal", "11", "10", "8", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "internal_in", "internal_out", "-", "-", "-", "-", "-", "d", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing an internal data structure"},
			{"2283", "2283", "anyelement", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anyelement_in", "anyelement_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic base type"},
			{"2776", "2776", "anynonarray", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anynonarray_in", "anynonarray_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic base type that is not an array"},
			{"3500", "3500", "anyenum", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anyenum_in", "anyenum_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic base type that is an enum"},
			{"3115", "3115", "fdw_handler", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "fdw_handler_in", "fdw_handler_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of an FDW handler function"},
			{"325", "325", "index_am_handler", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "index_am_handler_in", "index_am_handler_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of an index AM handler function"},
			{"3310", "3310", "tsm_handler", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "tsm_handler_in", "tsm_handler_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of a tablesample method function"},
			{"269", "269", "table_am_handler", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "table_am_handler_in", "table_am_handler_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type for the result of a table AM handler function"},
			{"3831", "3831", "anyrange", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anyrange_in", "anyrange_out", "-", "-", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a range over a polymorphic base type"},
			{"5077", "5077", "anycompatible", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anycompatible_in", "anycompatible_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic common type"},
			{"5078", "5078", "anycompatiblearray", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anycompatiblearray_in", "anycompatiblearray_out", "anycompatiblearray_recv", "anycompatiblearray_send", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing an array of polymorphic common type elements"},
			{"5079", "5079", "anycompatiblenonarray", "11", "10", "4", "t", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anycompatiblenonarray_in", "anycompatiblenonarray_out", "-", "-", "-", "-", "-", "i", "p", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic common type that is not an array"},
			{"5080", "5080", "anycompatiblerange", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anycompatiblerange_in", "anycompatiblerange_out", "-", "-", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a range over a polymorphic common type"},
			{"4537", "4537", "anymultirange", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anymultirange_in", "anymultirange_out", "-", "-", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a polymorphic base type that is a multirange"},
			{"4538", "4538", "anycompatiblemultirange", "11", "10", "-1", "f", "p", "P", "f", "t", ",", "0", "-", "0", "0", "anycompatiblemultirange_in", "anycompatiblemultirange_out", "-", "-", "-", "-", "-", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, "pseudo-type representing a multirange over a polymorphic common type"},
			{"4600", "4600", "pg_brin_bloom_summary", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "brin_bloom_summary_in", "brin_bloom_summary_out", "brin_bloom_summary_recv", "brin_bloom_summary_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "pseudo-type representing BRIN bloom summary"},
			{"4601", "4601", "pg_brin_minmax_multi_summary", "11", "10", "-1", "f", "b", "Z", "f", "t", ",", "0", "-", "0", "0", "brin_minmax_multi_summary_in", "brin_minmax_multi_summary_out", "brin_minmax_multi_summary_recv", "brin_minmax_multi_summary_send", "-", "-", "-", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, "pseudo-type representing BRIN minmax-multi summary"},
			{"1000", "1000", "_bool", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "16", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1001", "1001", "_bytea", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "17", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1002", "1002", "_char", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "18", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1003", "1003", "_name", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "19", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "950", nil, nil, nil, nil, nil, nil},
			{"1016", "1016", "_int8", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "20", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1005", "1005", "_int2", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "21", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1006", "1006", "_int2vector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "22", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1007", "1007", "_int4", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "23", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1008", "1008", "_regproc", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "24", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1009", "1009", "_text", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "25", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, nil},
			{"1028", "1028", "_oid", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "26", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1010", "1010", "_tid", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "27", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1011", "1011", "_xid", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "28", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1012", "1012", "_cid", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "29", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1013", "1013", "_oidvector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "30", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"199", "199", "_json", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "114", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"143", "143", "_xml", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "142", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"271", "271", "_xid8", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "5069", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1017", "1017", "_point", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "600", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1018", "1018", "_lseg", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "601", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1019", "1019", "_path", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "602", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1020", "1020", "_box", "11", "10", "-1", "f", "b", "A", "f", "t", ";", "0", "array_subscript_handler", "603", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1027", "1027", "_polygon", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "604", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"629", "629", "_line", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "628", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1021", "1021", "_float4", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "700", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1022", "1022", "_float8", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "701", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"719", "719", "_circle", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "718", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"791", "791", "_money", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "790", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1040", "1040", "_macaddr", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "829", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1041", "1041", "_inet", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "869", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"651", "651", "_cidr", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "650", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"775", "775", "_macaddr8", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "774", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1034", "1034", "_aclitem", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1033", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1014", "1014", "_bpchar", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1042", "0", "array_in", "array_out", "array_recv", "array_send", "bpchartypmodin", "bpchartypmodout", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, nil},
			{"1015", "1015", "_varchar", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1043", "0", "array_in", "array_out", "array_recv", "array_send", "varchartypmodin", "varchartypmodout", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "100", nil, nil, nil, nil, nil, nil},
			{"1182", "1182", "_date", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1082", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1183", "1183", "_time", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1083", "0", "array_in", "array_out", "array_recv", "array_send", "timetypmodin", "timetypmodout", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1115", "1115", "_timestamp", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1114", "0", "array_in", "array_out", "array_recv", "array_send", "timestamptypmodin", "timestamptypmodout", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1185", "1185", "_timestamptz", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1184", "0", "array_in", "array_out", "array_recv", "array_send", "timestamptztypmodin", "timestamptztypmodout", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1187", "1187", "_interval", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1186", "0", "array_in", "array_out", "array_recv", "array_send", "intervaltypmodin", "intervaltypmodout", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1270", "1270", "_timetz", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1266", "0", "array_in", "array_out", "array_recv", "array_send", "timetztypmodin", "timetztypmodout", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1561", "1561", "_bit", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1560", "0", "array_in", "array_out", "array_recv", "array_send", "bittypmodin", "bittypmodout", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1563", "1563", "_varbit", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1562", "0", "array_in", "array_out", "array_recv", "array_send", "varbittypmodin", "varbittypmodout", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1231", "1231", "_numeric", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1700", "0", "array_in", "array_out", "array_recv", "array_send", "numerictypmodin", "numerictypmodout", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2201", "2201", "_refcursor", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "1790", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2207", "2207", "_regprocedure", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2202", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2208", "2208", "_regoper", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2203", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2209", "2209", "_regoperator", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2204", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2210", "2210", "_regclass", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2205", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"4192", "4192", "_regcollation", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4191", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2211", "2211", "_regtype", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2206", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"4097", "4097", "_regrole", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4096", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"4090", "4090", "_regnamespace", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4089", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2951", "2951", "_uuid", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2950", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3221", "3221", "_pg_lsn", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3220", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3643", "3643", "_tsvector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3614", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3644", "3644", "_gtsvector", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3642", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3645", "3645", "_tsquery", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3615", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3735", "3735", "_regconfig", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3734", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3770", "3770", "_regdictionary", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3769", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3807", "3807", "_jsonb", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3802", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"4073", "4073", "_jsonpath", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4072", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"2949", "2949", "_txid_snapshot", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2970", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"5039", "5039", "_pg_snapshot", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "5038", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3905", "3905", "_int4range", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3904", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3907", "3907", "_numrange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3906", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3909", "3909", "_tsrange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3908", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3911", "3911", "_tstzrange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3910", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3913", "3913", "_daterange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3912", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"3927", "3927", "_int8range", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "3926", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6150", "6150", "_int4multirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4451", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6151", "6151", "_nummultirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4532", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6152", "6152", "_tsmultirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4533", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6153", "6153", "_tstzmultirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4534", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6155", "6155", "_datemultirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4535", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"6157", "6157", "_int8multirange", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "4536", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"1263", "1263", "_cstring", "11", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "2275", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"14718", "14718", "cardinal_number", "14704", "10", "4", "t", "d", "N", "f", "t", ",", "0", "-", "0", "14717", "domain_in", "int4out", "domain_recv", "int4send", "-", "-", "-", "i", "p", "f", "23", "-1", "0", "0", nil, nil, nil, nil, "integer", nil},
			{"14717", "14717", "_cardinal_number", "14704", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "14718", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"14721", "14721", "character_data", "14704", "10", "-1", "f", "d", "S", "f", "t", ",", "0", "-", "0", "14720", "domain_in", "varcharout", "domain_recv", "varcharsend", "-", "-", "-", "i", "x", "f", "1043", "-1", "0", "950", nil, nil, nil, nil, "character varying", nil},
			{"14720", "14720", "_character_data", "14704", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "14721", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "950", nil, nil, nil, nil, nil, nil},
			{"14723", "14723", "sql_identifier", "14704", "10", "64", "f", "d", "S", "f", "t", ",", "0", "-", "0", "14722", "domain_in", "nameout", "domain_recv", "namesend", "-", "-", "-", "c", "p", "f", "19", "-1", "0", "950", nil, nil, nil, nil, "name", nil},
			{"14722", "14722", "_sql_identifier", "14704", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "14723", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "950", nil, nil, nil, nil, nil, nil},
			{"14729", "14729", "time_stamp", "14704", "10", "8", "t", "d", "D", "f", "t", ",", "0", "-", "0", "14728", "domain_in", "timestamptz_out", "domain_recv", "timestamptz_send", "-", "-", "-", "d", "p", "f", "1184", "2", "0", "0", "{SQLVALUEFUNCTION :op 4 :type 1184 :typmod 2 :location -1}", "CURRENT_TIMESTAMP(2)", nil, nil, "timestamp(2) with time zone", nil},
			{"14728", "14728", "_time_stamp", "14704", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "14729", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "d", "x", "f", "0", "-1", "0", "0", nil, nil, nil, nil, nil, nil},
			{"14731", "14731", "yes_or_no", "14704", "10", "-1", "f", "d", "S", "f", "t", ",", "0", "-", "0", "14730", "domain_in", "varcharout", "domain_recv", "varcharsend", "-", "-", "-", "i", "x", "f", "1043", "7", "0", "950", nil, nil, nil, nil, "character varying(3)", nil},
			{"14730", "14730", "_yes_or_no", "14704", "10", "-1", "f", "b", "A", "f", "t", ",", "0", "array_subscript_handler", "14731", "0", "array_in", "array_out", "array_recv", "array_send", "-", "-", "array_typanalyze", "i", "x", "f", "0", "-1", "0", "950", nil, nil, nil, nil, nil, nil},
	}
}

func (c *Catalog) getISchemaTables(currentDatabase string) *SystemResult {
	rows := c.GetInformationSchemaTablesForDatabase(currentDatabase)
	return &SystemResult{
		Columns: []string{"table_catalog", "table_schema", "table_name", "table_type"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

func (c *Catalog) getISchemaColumns(currentDatabase string) *SystemResult {
	rows := c.GetInformationSchemaColumnsForDatabase(currentDatabase)
	return &SystemResult{
		Columns: []string{"table_catalog", "table_schema", "table_name", "column_name", "ordinal_position", "data_type"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

// getISchemaRoutines lists the database's functions (information_schema.routines).
func (c *Catalog) getISchemaRoutines(currentDatabase string) *SystemResult {
	targetSchema := resolveDatabaseSchema(currentDatabase)
	rows := make([][]interface{}, 0)
	for _, fn := range c.ListFunctions(targetSchema) {
		retType := fn.ReturnsType
		if len(fn.Returns) > 0 {
			retType = "record"
		}
		if retType == "" {
			retType = "void"
		}
		rows = append(rows, []interface{}{c.Name(), fn.Schema, fn.Name, "FUNCTION", retType})
	}
	return &SystemResult{
		Columns: []string{"routine_catalog", "routine_schema", "routine_name", "routine_type", "data_type"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

func (c *Catalog) getPgClass(upper, currentDatabase string) *SystemResult {
	targetSchema := resolveDatabaseSchema(currentDatabase)
	// DBeaver lists one schema at a time with "WHERE relnamespace = <oid>".
	// Resolve that oid back to the schema it is asking about, so relations show
	// up under the correct schema node (not just the session's search_path head).
	if oid, ok := relnamespaceFilter(upper); ok {
		if name := c.schemaForOID(oid); name != "" {
			targetSchema = name
		}
	}
	nsOID := schemaOID(targetSchema)

	c.mu.RLock()
	tables := c.tables[targetSchema]
	views := c.views[targetSchema]
	c.mu.RUnlock()

	var rows [][]interface{}
	for name := range tables {
		if strings.HasPrefix(name, "pg_catalog.") || strings.HasPrefix(name, "pg_") {
			continue
		}
		oid := relationOID(targetSchema, name)
		rows = append(rows, []interface{}{oid, oid, name, nsOID, "r", int32(10), int32(0)})
	}
	for name := range views {
		oid := relationOID(targetSchema, name)
		rows = append(rows, []interface{}{oid, oid, name, nsOID, "v", int32(10), int32(0)})
	}
	return &SystemResult{
		Columns: []string{"oid", "oid2", "relname", "relnamespace", "relkind", "relowner", "reltype"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

func (c *Catalog) getPgAttribute(upper string) *SystemResult {
	tables := c.GetAllTables()
	wantOID, hasFilter := oidFilterFromQuery(upper)

	var rows [][]interface{}
	for tName, table := range tables {
		if strings.HasPrefix(tName, "pg_catalog.") || strings.HasPrefix(tName, "pg_") {
			continue
		}
		schema, name := "public", tName
		if parts := splitQualifiedName(tName); len(parts) == 2 {
			schema, name = parts[0], parts[1]
		}
		oid := relationOID(schema, name)
		// A driver asks for one table's columns via "WHERE attrelid = <oid>".
		if hasFilter && oid != wantOID {
			continue
		}
		for i, col := range table.Columns {
			rows = append(rows, []interface{}{oid, name, pgTypeOIDFor(col.Type), int32(i + 1), col.NotNull, int32(-1), false, col.Name})
		}
	}

	// Views are relations too: a driver reads a view's columns the same way
	// ("WHERE attrelid = <view oid>"). Without these rows DBeaver shows the view
	// with no columns and cannot browse its data.
	for vName, view := range c.GetAllViewsAcrossSchemas() {
		schema, name := "public", vName
		if parts := splitQualifiedName(vName); len(parts) == 2 {
			schema, name = parts[0], parts[1]
		}
		oid := relationOID(schema, name)
		if hasFilter && oid != wantOID {
			continue
		}
		for i, col := range view.Columns {
			rows = append(rows, []interface{}{oid, name, pgTypeOIDFor(col.Type), int32(i + 1), false, int32(-1), false, col.Name})
		}
	}
	return &SystemResult{
		// relname is projected first by the driver's "SELECT c.relname, a.*"; the
		// trailing attname duplicate keeps the column reachable by name too.
		Columns: []string{"attrelid", "relname", "atttypid", "attnum", "attnotnull", "atttypmod", "attisdropped", "attname"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

// pgTypeOIDFor maps a declared column type to a PostgreSQL type oid so a client
// can resolve the column's data type.
func pgTypeOIDFor(declared string) int32 {
	switch strings.ToUpper(strings.TrimSpace(declared)) {
	case "INT", "INTEGER", "INT4", "SERIAL":
		return 23 // int4
	case "BIGINT", "INT8", "BIGSERIAL":
		return 20 // int8
	case "SMALLINT", "INT2":
		return 21 // int2
	case "BOOL", "BOOLEAN":
		return 16
	case "REAL", "FLOAT4":
		return 700
	case "DOUBLE PRECISION", "FLOAT8", "FLOAT":
		return 701
	case "DATE":
		return 1082
	case "TIMESTAMP":
		return 1114
	default:
		return 25 // text
	}
}

// funcOID derives a stable object id for a function (distinct from a table of
// the same name).
func funcOID(schema, name string) int32 {
	return relationOID(schema, "func:"+name)
}

// getPgProc answers DBeaver's function listing:
//
//	SELECT p.oid as poid, p.*, ... FROM pg_catalog.pg_proc p
//	WHERE p.pronamespace = <schema oid> ORDER BY p.proname
//
// It returns one row per function with the pg_proc columns DBeaver reads by
// name (proname, prokind='f', prorettype, proargtypes, proargnames/modes, ...).
func (c *Catalog) getPgProc(upper, currentDatabase string) *SystemResult {
	targetSchema := resolveDatabaseSchema(currentDatabase)
	if oid, ok := oidEqFilter(upper, "PRONAMESPACE"); ok {
		if name := c.schemaForOID(oid); name != "" {
			targetSchema = name
		}
	}
	nsOID := schemaOID(targetSchema)

	cols := []string{
		"poid", "oid", "proname", "pronamespace", "proowner", "prolang",
		"procost", "prorows", "provariadic", "prokind", "prosecdef",
		"proleakproof", "proisstrict", "proretset", "provolatile", "proparallel",
		"pronargs", "pronargdefaults", "prorettype", "proargtypes",
		"proallargtypes", "proargmodes", "proargnames", "proargdefaults",
		"prosrc", "probin", "proconfig", "proacl", "arg_defaults", "description",
	}

	rows := make([][]interface{}, 0)
	for _, fn := range c.ListFunctions(targetSchema) {
		oid := funcOID(targetSchema, fn.Name)

		// IN parameters first, then RETURNS TABLE columns as OUT (mode 't').
		var inOIDs []string
		var allOIDs, modes, names []string
		for _, p := range fn.Parameters {
			t := pgTypeOIDFor(p.Type)
			inOIDs = append(inOIDs, strconv.Itoa(int(t)))
			allOIDs = append(allOIDs, strconv.Itoa(int(t)))
			modes = append(modes, "i")
			names = append(names, p.Name.Name)
		}
		for _, rc := range fn.Returns {
			allOIDs = append(allOIDs, strconv.Itoa(int(pgTypeOIDFor(rc.Type))))
			modes = append(modes, "t")
			names = append(names, rc.Name)
		}

		retType := int32(2278) // void
		retSet := fn.SetOf
		if len(fn.Returns) > 0 {
			retType = 2249 // record (RETURNS TABLE)
			retSet = true
		} else if fn.ReturnsType != "" {
			retType = pgTypeOIDFor(fn.ReturnsType)
		}

		// proargtypes is an oidvector (space-separated); the *allargtypes/modes/
		// names are array literals. Null them when there is nothing to describe.
		var allArr, modeArr, nameArr interface{}
		if len(allOIDs) > 0 {
			allArr = "{" + strings.Join(allOIDs, ",") + "}"
			modeArr = "{" + strings.Join(modes, ",") + "}"
			nameArr = "{" + strings.Join(names, ",") + "}"
		}

		rows = append(rows, []interface{}{
			oid, oid, fn.Name, nsOID, int32(10), int32(14),
			float64(100), float64(1000), int32(0), "f", false,
			false, false, retSet, "v", "u",
			int32(len(fn.Parameters)), int32(0), retType, strings.Join(inOIDs, " "),
			allArr, modeArr, nameArr, nil,
			fn.QueryText, nil, nil, nil, nil, nil,
		})
	}

	// Stored procedures live in the default (public) namespace; list them with
	// prokind 'p' so DBeaver shows them under the schema's procedures too.
	if targetSchema == "public" {
		for _, p := range c.GetAllProcedures() {
			oid := funcOID("public", "proc:"+p.Name)
			var inOIDs, allOIDs, modes, names []string
			for _, param := range p.Parameters {
				t := strconv.Itoa(int(pgTypeOIDFor(param.Type)))
				inOIDs = append(inOIDs, t)
				allOIDs = append(allOIDs, t)
				modes = append(modes, "i")
				names = append(names, param.Name.Name)
			}
			var allArr, modeArr, nameArr interface{}
			if len(allOIDs) > 0 {
				allArr = "{" + strings.Join(allOIDs, ",") + "}"
				modeArr = "{" + strings.Join(modes, ",") + "}"
				nameArr = "{" + strings.Join(names, ",") + "}"
			}
			rows = append(rows, []interface{}{
				oid, oid, p.Name, nsOID, int32(10), int32(14),
				float64(100), float64(0), int32(0), "p", false,
				false, false, false, "v", "u",
				int32(len(p.Parameters)), int32(0), int32(2278), strings.Join(inOIDs, " "),
				allArr, modeArr, nameArr, nil,
				"", nil, nil, nil, nil, nil,
			})
		}
	}

	return &SystemResult{Columns: cols, Rows: rows, Tag: fmt.Sprintf("SELECT %d", len(rows))}
}

// getPgDepend answers the object-dependency query DBeaver runs for the
// "Dependencies" tab (a big pg_depend join filtered by refobjid). The engine
// tracks no such dependencies, so it returns an empty set with the columns the
// driver reads by name — which reads as "no dependencies" instead of erroring.
func getPgDepend() *SystemResult {
	return &SystemResult{
		Columns: []string{"deptype", "classid", "objid", "relkind", "attname", "adefval", "type", "ownertable", "refname", "nspname"},
		Rows:    [][]interface{}{},
		Tag:     "SELECT 0",
	}
}

func (c *Catalog) getPgConstraint() *SystemResult {
	tables := c.GetAllTables()
	var rows [][]interface{}
	oid := int32(3000)
	tableOid := int32(1000)
	for tName, table := range tables {
		if strings.HasPrefix(tName, "pg_catalog.") {
			continue
		}
		for _, con := range table.Constraints {
			contype := "c"
			switch con.Type {
			case "PRIMARY_KEY":
				contype = "p"
			case "FOREIGN_KEY":
				contype = "f"
			case "UNIQUE":
				contype = "u"
			}
			rows = append(rows, []interface{}{oid, con.ColumnName + "_" + contype, tableOid, contype, con.ReferencedTable})
			oid++
		}
		tableOid++
	}
	return &SystemResult{
		Columns: []string{"oid", "conname", "conrelid", "contype", "confrelid"},
		Rows:    rows,
		Tag:     fmt.Sprintf("SELECT %d", len(rows)),
	}
}

func emptyResult(tag string) *SystemResult {
	return &SystemResult{Columns: []string{}, Rows: [][]interface{}{}, Tag: tag}
}

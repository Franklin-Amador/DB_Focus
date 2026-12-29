package executor

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"dbf/internal/ast"
	"dbf/internal/catalog"
	"dbf/internal/constants"
)

func init() {
	registerExec((*Executor).executeInsert)
	registerExec((*Executor).executeUpdate)
	registerExec((*Executor).executeDelete)
}

// executeInsert handles INSERT statements
func (e *Executor) executeInsert(ctx context.Context, stmt *ast.Insert) (*Result, error) {
	// Determine schema
	schema := ""
	if stmt.Table.Alias != "" {
		schema = stmt.Table.Alias
	}

	// Get table
	table, err := e.catalog.GetTable(stmt.Table.Name, schema)
	if err != nil {
		return nil, fmt.Errorf("table not found: %w", err)
	}

	// Validate statement
	if err := e.validator.ValidateInsert(stmt, table); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	// Check context cancellation
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	// Collect the VALUES tuples. Rows is the multi-row form; fall back to the
	// single Values row for gob-decoded statements created before Rows existed.
	rows := stmt.Rows
	if len(rows) == 0 {
		rows = [][]ast.Literal{stmt.Values}
	}

	if err := e.spendNestedWrite(ctx, table); err != nil {
		return nil, err
	}

	qual := qualifiedName(schema, stmt.Table.Name)
	count := 0
	var insertErr error

	for _, rowLits := range rows {
		// BEFORE INSERT triggers (per row, like PostgreSQL FOR EACH ROW).
		if e.triggersEnabled {
			if err := e.executeTriggers(ctx, qual, constants.TriggerBefore, constants.TriggerInsert, nil, nil); err != nil {
				insertErr = fmt.Errorf("BEFORE INSERT trigger failed: %w", err)
				break
			}
		}

		values, err := e.buildInsertValues(table, stmt.Columns, rowLits)
		if err != nil {
			insertErr = err
			break
		}

		// Enforce CHECK constraints against the full row before inserting it.
		if err := e.enforceRowChecks(ctx, table, values); err != nil {
			insertErr = err
			break
		}

		if err := table.InsertRow(values, e.catalog); err != nil {
			insertErr = fmt.Errorf("failed to insert row: %w", err)
			break
		}
		count++

		// AFTER INSERT triggers (per row).
		if e.triggersEnabled {
			if err := e.executeTriggers(ctx, qual, constants.TriggerAfter, constants.TriggerInsert, nil, values); err != nil {
				insertErr = fmt.Errorf("AFTER INSERT trigger failed: %w", err)
				break
			}
		}
	}

	// Persist whatever was inserted (keeps memory and disk consistent even if a
	// later row in the batch failed; there are no transactions).
	if count > 0 {
		e.persistTableWarn(table, schema)
	}
	if insertErr != nil {
		return nil, insertErr
	}

	if count == 1 {
		return &Result{Tag: constants.ResultInsert}, nil
	}
	return &Result{Tag: fmt.Sprintf("INSERT 0 %d", count)}, nil
}

// buildInsertValues maps one VALUES tuple to a full row aligned with the
// table's columns, auto-generating IDENTITY columns. It supports an explicit
// column list, a full positional tuple, or a positional tuple covering only
// the non-IDENTITY columns.
func (e *Executor) buildInsertValues(table *catalog.Table, columns []ast.Identifier, rowLits []ast.Literal) ([]interface{}, error) {
	values := make([]interface{}, len(table.Columns))

	if len(columns) > 0 {
		if len(rowLits) != len(columns) {
			return nil, fmt.Errorf("number of values (%d) does not match number of columns (%d)", len(rowLits), len(columns))
		}
		// Map specified values to their columns; track which were provided so an
		// explicit NULL is not later overwritten by a column DEFAULT.
		provided := make([]bool, len(table.Columns))
		for i, col := range columns {
			colIdx := findColumnIndex(table.Columns, col.Name)
			if colIdx == -1 {
				return nil, fmt.Errorf("column %s not found in table %s", col.Name, table.Name)
			}
			values[colIdx] = literalCell(rowLits[i])
			provided[colIdx] = true
		}
		// Fill in IDENTITY columns and DEFAULT values for columns not provided.
		for i, col := range table.Columns {
			if provided[i] {
				continue
			}
			if col.Identity {
				table.Columns[i].IdentityValue++
				values[i] = table.Columns[i].IdentityValue
				continue
			}
			if col.DefaultKind != "" {
				values[i] = defaultCell(col)
			}
		}
		return values, nil
	}

	// No column list. Either a full positional tuple, or one covering only the
	// non-IDENTITY columns (IDENTITY auto-generated).
	nonIdentityCount := 0
	for _, col := range table.Columns {
		if !col.Identity {
			nonIdentityCount++
		}
	}

	switch len(rowLits) {
	case len(table.Columns):
		for i, lit := range rowLits {
			values[i] = literalCell(lit)
		}
	case nonIdentityCount:
		valueIdx := 0
		for i, col := range table.Columns {
			if col.Identity {
				table.Columns[i].IdentityValue++
				values[i] = table.Columns[i].IdentityValue
				continue
			}
			values[i] = literalCell(rowLits[valueIdx])
			valueIdx++
		}
	default:
		return nil, fmt.Errorf("number of values does not match table schema")
	}
	return values, nil
}

// defaultCell evaluates a column's DEFAULT into the value to store. Literal
// defaults use their text; the CURRENT_TIMESTAMP / NOW / LOCALTIMESTAMP markers
// evaluate to the current time at insert.
func defaultCell(col catalog.Column) interface{} {
	switch col.DefaultKind {
	case "null":
		return nil
	case "ident":
		switch strings.ToUpper(col.DefaultValue) {
		case "CURRENT_TIMESTAMP", "NOW", "LOCALTIMESTAMP", "CURRENT_DATE", "CURRENT_TIME":
			return time.Now().Format("2006-01-02 15:04:05")
		default:
			return col.DefaultValue
		}
	default:
		return col.DefaultValue
	}
}

// executeUpdate handles UPDATE statements
func (e *Executor) executeUpdate(ctx context.Context, stmt *ast.Update) (*Result, error) {
	// Determine schema
	schema := ""
	if stmt.Table.Alias != "" {
		schema = stmt.Table.Alias
	}

	// Get table
	table, err := e.catalog.GetTable(stmt.Table.Name, schema)
	if err != nil {
		return nil, fmt.Errorf("table not found: %w", err)
	}

	// Validate statement
	if err := e.validator.ValidateUpdate(stmt, table); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	// Check context cancellation
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	// The WHERE is evaluated once, before anything is changed or fired.
	ctx, where, matched, err := e.matchForWrite(ctx, table, stmt.Where, qualifiedName(schema, stmt.Table.Name), constants.TriggerUpdate)
	if err != nil {
		return nil, err
	}

	// Resolve every SET assignment to (column index, value). An UPDATE may set
	// several columns at once (SET a = 1, b = 2); gob-decoded statements that
	// predate Assignments fall back to the single Column/Value pair.
	assignments := stmt.Assignments
	if len(assignments) == 0 {
		assignments = []ast.Assignment{{Column: stmt.Column, Value: stmt.Value}}
	}
	type setOp struct {
		colIdx int
		value  interface{}
	}
	setOps := make([]setOp, 0, len(assignments))
	for _, a := range assignments {
		colIdx := findColumnIndex(table.Columns, a.Column.Name)
		if colIdx == -1 {
			return nil, fmt.Errorf("column %s not found", a.Column.Name)
		}
		newVal := literalCell(a.Value)

		// Per-column constraint and uniqueness checks.
		if err := e.validateUpdateConstraints(table, a.Column.Name, colIdx, newVal); err != nil {
			return nil, err
		}
		if err := e.validateUpdateUniqueness(table, matched, a.Column.Name, colIdx, newVal); err != nil {
			return nil, err
		}
		setOps = append(setOps, setOp{colIdx: colIdx, value: newVal})
	}
	apply := func(row []interface{}) {
		for _, op := range setOps {
			if op.colIdx >= 0 && op.colIdx < len(row) {
				row[op.colIdx] = op.value
			}
		}
	}

	// Reject updates that would create a duplicate key in a UNIQUE INDEX (covers
	// single- and multi-column unique indexes, which the PK/UNIQUE constraint
	// check above does not reach).
	newVals := make(map[int]interface{}, len(setOps))
	for _, op := range setOps {
		newVals[op.colIdx] = op.value
	}
	if err := e.validateUpdateUniqueIndexes(table, matched, newVals); err != nil {
		return nil, err
	}

	// Enforce CHECK constraints against the post-update image of each affected row.
	if err := e.checkRowsAfterUpdate(ctx, table, matched.rows, apply); err != nil {
		return nil, err
	}

	// Referential actions of every assignment are checked, and only then
	// applied: nothing has changed if any of them blocks.
	var cascades []func() error
	for i, a := range assignments {
		cascade, err := e.enforceUpdateReferences(schema, stmt.Table.Name, table, matched.rows, a.Column.Name, setOps[i].value)
		if err != nil {
			return nil, err
		}
		cascades = append(cascades, cascade)
	}

	// AFTER triggers see the OLD (pre-update) and NEW (post-update) images.
	var oldRows, newRows [][]interface{}
	if e.triggersEnabled {
		oldRows = matched.rows
		for _, r := range oldRows {
			nr := append([]interface{}(nil), r...)
			apply(nr)
			newRows = append(newRows, nr)
		}
	}

	// From here on changes are made, so the statement is no longer cancelled.
	ctx = context.WithoutCancel(ctx)
	for _, cascade := range cascades {
		if err := cascade(); err != nil {
			return nil, err
		}
	}

	// Perform update (all assignments applied to each matched row).
	updateCount := e.performUpdate(ctx, table, where, matched, apply)
	table.RebuildIndexes()

	// Persist to storage
	e.persistTableWarn(table, schema)

	// Execute AFTER UPDATE triggers, once per affected row (FOR EACH ROW).
	if e.triggersEnabled {
		qual := qualifiedName(schema, stmt.Table.Name)
		for i := range oldRows {
			if err := e.executeTriggers(ctx, qual, constants.TriggerAfter, constants.TriggerUpdate, oldRows[i], newRows[i]); err != nil {
				return nil, fmt.Errorf("AFTER UPDATE trigger failed: %w", err)
			}
		}
	}

	return &Result{Tag: fmt.Sprintf("UPDATE %d", updateCount)}, nil
}

// executeDelete handles DELETE statements
func (e *Executor) executeDelete(ctx context.Context, stmt *ast.Delete) (*Result, error) {
	// Determine schema
	schema := ""
	if stmt.Table.Alias != "" {
		schema = stmt.Table.Alias
	}

	// Get table
	table, err := e.catalog.GetTable(stmt.Table.Name, schema)
	if err != nil {
		return nil, fmt.Errorf("table not found: %w", err)
	}

	// Validate statement
	if err := e.validator.ValidateDelete(stmt, table); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	// Check context cancellation
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	// The WHERE is evaluated once, before anything is changed or fired.
	ctx, where, matched, err := e.matchForWrite(ctx, table, stmt.Where, qualifiedName(schema, stmt.Table.Name), constants.TriggerDelete)
	if err != nil {
		return nil, err
	}

	// Enforce ON DELETE referential actions (RESTRICT by default) before removing
	// any parent rows. This runs without holding the table lock, so it works for
	// self-referencing tables and can cascade / set null across children.
	if err := e.enforceDeleteReferences(schema, stmt.Table.Name, table, matched.rows); err != nil {
		return nil, err
	}
	// From here on changes are made, so the statement is no longer cancelled.
	ctx = context.WithoutCancel(ctx)

	// AFTER triggers see the OLD image (NEW is nil for DELETE).
	var oldRows [][]interface{}
	if e.triggersEnabled {
		oldRows = matched.rows
	}

	// Perform deletion
	deleteCount := e.performDelete(ctx, table, where, matched)
	table.RebuildIndexes()

	// Persist to storage
	e.persistTableWarn(table, schema)

	// Execute AFTER DELETE triggers, once per deleted row (FOR EACH ROW).
	if e.triggersEnabled {
		qual := qualifiedName(schema, stmt.Table.Name)
		for _, old := range oldRows {
			if err := e.executeTriggers(ctx, qual, constants.TriggerAfter, constants.TriggerDelete, old, nil); err != nil {
				return nil, fmt.Errorf("AFTER DELETE trigger failed: %w", err)
			}
		}
	}

	return &Result{Tag: fmt.Sprintf("DELETE %d", deleteCount)}, nil
}

// Helper functions

func findColumnIndex(columns []catalog.Column, name string) int {
	for i, col := range columns {
		if col.Name == name {
			return i
		}
	}
	return -1
}

// literalCell maps a parsed literal to the Go value stored in a cell. A SQL NULL
// literal becomes a Go nil (not the empty string), so NULL round-trips and is
// distinguishable from an empty text value.
func literalCell(lit ast.Literal) interface{} {
	if lit.Kind == "null" {
		return nil
	}
	return lit.Value
}

func (e *Executor) validateUpdateConstraints(table *catalog.Table, colName string, colIdx int, newVal interface{}) error {
	updatingCol := table.Columns[colIdx]

	// NOT NULL validation
	if updatingCol.NotNull && (newVal == nil || newVal == "") {
		return fmt.Errorf("column %s cannot be NULL", colName)
	}

	// Foreign key validation
	for _, constraint := range table.Constraints {
		if constraint.Type == constants.ConstraintForeignKey && constraint.ColumnName == colName {
			if newVal != nil && newVal != "" {
				if err := e.validateForeignKey(constraint.ReferencedTable, constraint.ReferencedCol, newVal); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// validateUpdateUniqueness rejects an UPDATE that would leave a duplicate value
// in a PRIMARY KEY or UNIQUE column. It projects the post-update values of that
// column (rows matched by WHERE take the new value, the rest keep theirs) and
// fails on the first collision. This mirrors the duplicate check INSERT already
// performs, which UPDATE previously skipped (so `UPDATE t SET id = 2 WHERE id = 1`
// could create two rows with id = 2). It must run before performUpdate and takes
// only a read lock, so it does not nest with the write lock there.
func (e *Executor) validateUpdateUniqueness(table *catalog.Table, matched matchedRows, colName string, colIdx int, newVal interface{}) error {
	kind := ""
	for _, c := range table.Constraints {
		if c.ColumnName != colName {
			continue
		}
		if c.Type == constants.ConstraintPrimaryKey {
			kind = "primary key"
			break
		}
		if c.Type == constants.ConstraintUnique {
			kind = "unique"
		}
	}
	if kind == "" {
		return nil
	}

	table.Mu().RLock()
	defer table.Mu().RUnlock()

	seen := make(map[string]bool, len(table.Rows))
	for _, row := range table.Rows {
		if colIdx >= len(row) {
			continue
		}
		val := row[colIdx]
		if matched.has(row) {
			val = newVal
		}
		key := fmt.Sprintf("%v", val)
		if seen[key] {
			if kind == "primary key" {
				return fmt.Errorf("duplicate primary key value %v for column %s", val, colName)
			}
			return fmt.Errorf("duplicate value %v for unique column %s", val, colName)
		}
		seen[key] = true
	}
	return nil
}

// validateUpdateUniqueIndexes rejects an UPDATE that would leave two rows with
// the same key in any UNIQUE index covering an assigned column. It projects the
// post-update key of every row (rows matched by WHERE take the new values, the
// rest keep theirs) and fails on the first collision. newVals maps a column
// index to its new value. Multi-column unique indexes are handled. It takes only
// a read lock, matching the engine's other UPDATE pre-checks.
func (e *Executor) validateUpdateUniqueIndexes(table *catalog.Table, matched matchedRows, newVals map[int]interface{}) error {
	if len(table.Indexes) == 0 {
		return nil
	}

	table.Mu().RLock()
	defer table.Mu().RUnlock()

	for _, idx := range table.Indexes {
		if !idx.Unique {
			continue
		}
		// Only indexes that cover at least one assigned column can be affected.
		covers := false
		for _, cn := range idx.ColumnNames {
			if ci := findColumnIndex(table.Columns, cn); ci >= 0 {
				if _, ok := newVals[ci]; ok {
					covers = true
					break
				}
			}
		}
		if !covers {
			continue
		}

		seen := make(map[string]bool, len(table.Rows))
		for _, row := range table.Rows {
			proj := row
			if matched.has(row) {
				proj = make([]interface{}, len(row))
				copy(proj, row)
				for ci, v := range newVals {
					if ci >= 0 && ci < len(proj) {
						proj[ci] = v
					}
				}
			}
			key, ok := idx.KeyForRow(table.Columns, proj)
			if !ok {
				continue
			}
			if seen[key] {
				return fmt.Errorf("update would create a duplicate value in unique index %s", idx.Name)
			}
			seen[key] = true
		}
	}
	return nil
}

func (e *Executor) validateForeignKey(refTable, refCol string, value interface{}) error {
	table, err := e.catalog.GetTable(refTable)
	if err != nil {
		return fmt.Errorf("referenced table %s not found", refTable)
	}

	refColIdx := findColumnIndex(table.Columns, refCol)
	if refColIdx == -1 {
		return fmt.Errorf("referenced column %s not found in table %s", refCol, refTable)
	}

	table.Mu().RLock()
	defer table.Mu().RUnlock()

	for _, row := range table.Rows {
		if catalog.ValuesEqual(row[refColIdx], value) {
			return nil
		}
	}

	return fmt.Errorf("foreign key violation: value %v not found in %s(%s)", value, refTable, refCol)
}

// matchedRows are the rows a write selected: copies in table order, and the
// same copies keyed by the identity of the stored row.
type matchedRows struct {
	rows  [][]interface{}
	byRow map[*interface{}][]interface{}
}

func (m matchedRows) has(row []interface{}) bool {
	return len(row) > 0 && m.byRow[&row[0]] != nil
}

// matchRows evaluates where against every row without changing anything.
func matchRows(ctx context.Context, table *catalog.Table, where *ast.WhereClause) (matchedRows, error) {
	m := matchedRows{byRow: map[*interface{}][]interface{}{}}
	resolve := columnResolver(table)
	table.Mu().RLock()
	defer table.Mu().RUnlock()

	for _, row := range table.Rows {
		if err := checkCtx(ctx); err != nil {
			return m, err
		}
		if err := spendWork(ctx, 1); err != nil { // the copy, WHERE or not
			return m, err
		}
		ok, err := evalWhere(ctx, where, row, resolve)
		if err != nil {
			return m, err
		}
		if ok && len(row) > 0 {
			old := append([]interface{}(nil), row...)
			m.rows = append(m.rows, old)
			m.byRow[&row[0]] = old
		}
	}
	return m, nil
}

// matchForWrite selects the rows of an UPDATE or DELETE and runs its BEFORE
// triggers, which only fire if the WHERE evaluates on every row. It returns the
// context the statement continues with and the WHERE without subqueries.
func (e *Executor) matchForWrite(ctx context.Context, table *catalog.Table, where *ast.WhereClause, qual, event string) (context.Context, *ast.WhereClause, matchedRows, error) {
	// Subqueries are resolved up front so no inner SELECT runs while the table
	// lock is held.
	match := func(ctx context.Context) (*ast.WhereClause, matchedRows, error) {
		resolved := where
		if whereHasSubquery(resolved) {
			var err error
			if resolved, err = e.resolveSubqueries(ctx, resolved); err != nil {
				return nil, matchedRows{}, err
			}
		}
		m, err := matchRows(ctx, table, resolved)
		return resolved, m, err
	}
	if err := e.spendNestedWrite(ctx, table); err != nil {
		return ctx, where, matchedRows{}, err
	}
	budget := budgetOf(ctx)
	var before, after queryBudget
	if budget != nil {
		before = *budget
	}
	resolved, m, err := match(ctx)
	if budget != nil {
		after = *budget
	}
	if err != nil || !e.triggersEnabled || len(e.catalog.GetTriggers(qual, constants.TriggerBefore, event)) == 0 {
		return ctx, resolved, m, err
	}

	// A trigger changes data, so from here on nothing is cancelled; the budget
	// still applies. It may also change the rows, so they are selected again,
	// which the top statement does not pay twice.
	ctx = context.WithoutCancel(ctx)
	if err := e.executeTriggers(ctx, qual, constants.TriggerBefore, event, nil, nil); err != nil {
		return ctx, nil, m, fmt.Errorf("BEFORE %s trigger failed: %w", event, err)
	}
	if budget != nil && nesting(ctx) == 0 {
		budget.extend(before, after)
	}
	resolved, m, err = match(ctx)
	return ctx, resolved, m, err
}

// spendNestedWrite charges a write made by a chained trigger or procedure for
// saving the table, which rewrites all of it. It is called before writing.
// First-level writes are free: failing a plain audit trigger halfway would
// leave the change made and the audit incomplete, as there are no transactions.
func (e *Executor) spendNestedWrite(ctx context.Context, table *catalog.Table) error {
	if e.storage == nil || nesting(ctx) < 2 {
		return nil
	}
	table.Mu().RLock()
	rows := len(table.Rows)
	table.Mu().RUnlock()
	return spendWork(ctx, saveWork*nesting(ctx)+saveRowWork*rows)
}

// stillMatches reports whether a row selected by matchRows is still to be
// written. Only a row changed since then (by a cascade or another statement) is
// evaluated again, at the statement's expense. If that evaluation fails (budget
// spent, a CAST of a concurrently changed value) the row stays selected: it did
// match when selected, and dropping it or failing now would leave the statement
// half done after its cascades.
func stillMatches(ctx context.Context, m matchedRows, where *ast.WhereClause, row []interface{}, resolve func(string) (int, bool)) bool {
	if !m.has(row) {
		return false
	}
	if reflect.DeepEqual(m.byRow[&row[0]], row) {
		return true
	}
	ok, err := evalWhere(ctx, where, row, resolve)
	return err != nil || ok
}

// performUpdate applies `apply` to the matched rows (all of them when there is
// no WHERE), returning the number of rows changed. `apply` mutates a row in
// place, setting each assigned column to its new value.
func (e *Executor) performUpdate(ctx context.Context, table *catalog.Table, where *ast.WhereClause, matched matchedRows, apply func([]interface{})) int {
	table.Mu().Lock()
	defer table.Mu().Unlock()

	// Select every row before writing any.
	resolve := columnResolver(table)
	var selected []int
	for i, row := range table.Rows {
		if where == nil || stillMatches(ctx, matched, where, row, resolve) {
			selected = append(selected, i)
		}
	}
	for _, i := range selected {
		apply(table.Rows[i])
	}
	return len(selected)
}

// columnResolver returns a resolver that maps a column name to its index in
// the given table, for use with evalWhere.
func columnResolver(table *catalog.Table) func(string) (int, bool) {
	return func(name string) (int, bool) {
		i := findColumnIndex(table.Columns, name)
		return i, i != -1
	}
}

// performDelete removes the matched rows (all of them when there is no WHERE).
// Referential integrity is enforced beforehand by enforceDeleteReferences, so
// this does pure row removal under the table lock.
func (e *Executor) performDelete(ctx context.Context, table *catalog.Table, where *ast.WhereClause, matched matchedRows) int {
	table.Mu().Lock()
	defer table.Mu().Unlock()

	resolve := columnResolver(table)
	kept := [][]interface{}{}
	for _, row := range table.Rows {
		if where != nil && !stillMatches(ctx, matched, where, row, resolve) {
			kept = append(kept, row)
		}
	}
	deleted := len(table.Rows) - len(kept)
	table.Rows = kept
	return deleted
}

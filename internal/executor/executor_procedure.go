package executor

import (
	"context"
	"fmt"

	"dbf/internal/ast"
	"dbf/internal/constants"
)

func init() {
	registerExec((*Executor).executeCreateProcedure)
	registerExec((*Executor).executeCallProcedure)
	registerExec((*Executor).executeDropProcedure)
}

// executeCreateProcedure creates a new stored procedure in the catalog.
func (e *Executor) executeCreateProcedure(ctx context.Context, stmt *ast.CreateProcedure) (*Result, error) {
	// Check context cancellation
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	if err := e.catalog.CreateProcedure(stmt.Name.Name, stmt.Parameters, stmt.Body, stmt.BodyText); err != nil {
		return nil, fmt.Errorf("failed to create procedure %s: %w", stmt.Name.Name, err)
	}

	if e.storage != nil {
		proc, err := e.catalog.GetProcedure(stmt.Name.Name)
		if err == nil {
			if err := e.storage.SaveProcedure(proc); err != nil {
				fmt.Printf("warning: failed to persist procedure %s: %v\n", stmt.Name.Name, err)
			}
		}
	}

	return &Result{Tag: constants.ResultCreateProcedure}, nil
}

// executeCallProcedure executes a stored procedure with the given arguments.
func (e *Executor) executeCallProcedure(ctx context.Context, stmt *ast.CallProcedure) (*Result, error) {
	// Check context cancellation
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	proc, err := e.catalog.GetProcedure(stmt.Name.Name)
	if err != nil {
		return nil, fmt.Errorf("procedure %s not found: %w", stmt.Name.Name, err)
	}

	// Validate argument count
	if len(stmt.Arguments) != len(proc.Parameters) {
		return nil, fmt.Errorf("procedure %s expects %d arguments, got %d",
			stmt.Name.Name, len(proc.Parameters), len(stmt.Arguments))
	}

	// Build parameter substitution map
	paramValues := make(map[string]string)
	for i, param := range proc.Parameters {
		paramValues[param.Name.Name] = stmt.Arguments[i].Value
	}

	// Execute each statement in the procedure body
	var lastResult *Result
	for _, bodyStmt := range proc.Body {
		// Check context cancellation before each statement
		if err := checkCtx(ctx); err != nil {
			return nil, err
		}

		// Substitute parameter values in the statement
		substitutedStmt := e.substituteParameters(bodyStmt, paramValues)

		result, err := e.Execute(ctx, substitutedStmt)
		if err != nil {
			return nil, fmt.Errorf("error in procedure %s: %w", stmt.Name.Name, err)
		}
		lastResult = result
	}

	if lastResult == nil {
		return &Result{Tag: constants.ResultCall}, nil
	}
	return lastResult, nil
}

// executeDropProcedure removes a stored procedure from the catalog.
func (e *Executor) executeDropProcedure(ctx context.Context, stmt *ast.DropProcedure) (*Result, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}

	if err := e.catalog.DropProcedure(stmt.Name.Name); err != nil {
		return nil, fmt.Errorf("failed to drop procedure %s: %w", stmt.Name.Name, err)
	}

	if e.storage != nil {
		if err := e.storage.DeleteProcedure(stmt.Name.Name); err != nil {
			fmt.Printf("warning: failed to delete persisted procedure %s: %v\n", stmt.Name.Name, err)
		}
	}

	return &Result{Tag: constants.ResultDropProcedure}, nil
}

// substituteParameters replaces parameter references in a statement with their actual values.
// Handles INSERT, UPDATE, and DELETE statements.
func (e *Executor) substituteParameters(stmt ast.Statement, paramValues map[string]string) ast.Statement {
	switch s := stmt.(type) {
	case *ast.Insert:
		return e.substituteInsertParameters(s, paramValues)
	case *ast.Update:
		return e.substituteUpdateParameters(s, paramValues)
	case *ast.Delete:
		return e.substituteDeleteParameters(s, paramValues)
	case *ast.Select:
		return substituteSelectParameters(s, paramValues)
	}
	return stmt
}

// substituteSelectParameters binds parameters (and trigger NEW./OLD.
// references) used inside the scalar expressions of a select list. The
// original AST is not mutated.
func substituteSelectParameters(stmt *ast.Select, paramValues map[string]string) *ast.Select {
	newStmt := *stmt
	newStmt.Columns = append([]ast.Identifier(nil), stmt.Columns...)
	for i := range newStmt.Columns {
		newStmt.Columns[i].Expr = substituteScalar(newStmt.Columns[i].Expr, paramValues)
	}
	return &newStmt
}

func substituteScalar(x *ast.ScalarExpr, paramValues map[string]string) *ast.ScalarExpr {
	if x == nil {
		return nil
	}
	if x.Kind == "column" {
		if v, ok := paramValues[x.Column]; ok {
			return &ast.ScalarExpr{Kind: "literal", Literal: inferLiteralType(v)}
		}
		return x
	}
	cp := *x
	cp.Left = substituteScalar(x.Left, paramValues)
	cp.Args = make([]*ast.ScalarExpr, len(x.Args))
	for i, a := range x.Args {
		cp.Args[i] = substituteScalar(a, paramValues)
	}
	cp.Right = substituteScalar(x.Right, paramValues)
	return &cp
}

// substituteInsertParameters substitutes parameters in an INSERT statement,
// across every VALUES row (keeping Rows and Values consistent).
func (e *Executor) substituteInsertParameters(stmt *ast.Insert, paramValues map[string]string) *ast.Insert {
	newStmt := *stmt

	subst := func(val ast.Literal) ast.Literal {
		// Identifier literals are parameter references.
		if val.Kind == "identifier" {
			if paramVal, exists := paramValues[val.Value]; exists {
				return inferLiteralType(paramVal)
			}
			return val
		}
		if paramVal, exists := paramValues[val.Value]; exists {
			return ast.Literal{Kind: val.Kind, Value: paramVal}
		}
		return val
	}

	rows := stmt.Rows
	if len(rows) == 0 {
		rows = [][]ast.Literal{stmt.Values}
	}
	newRows := make([][]ast.Literal, len(rows))
	for r, row := range rows {
		nr := make([]ast.Literal, len(row))
		for i, val := range row {
			nr[i] = subst(val)
		}
		newRows[r] = nr
	}

	newStmt.Rows = newRows
	newStmt.Values = newRows[0]
	return &newStmt
}

// substituteUpdateParameters substitutes parameters in an UPDATE statement.
func (e *Executor) substituteUpdateParameters(stmt *ast.Update, paramValues map[string]string) *ast.Update {
	newStmt := *stmt

	// Substitute value
	if stmt.Value.Kind == "identifier" {
		if paramVal, exists := paramValues[stmt.Value.Value]; exists {
			newStmt.Value = inferLiteralType(paramVal)
		}
	} else if paramVal, exists := paramValues[stmt.Value.Value]; exists {
		newStmt.Value = ast.Literal{Kind: stmt.Value.Kind, Value: paramVal}
	}

	// Substitute WHERE clause
	if stmt.Where != nil {
		newWhere := e.substituteWhereClause(stmt.Where, paramValues)
		newStmt.Where = newWhere
	}

	return &newStmt
}

// substituteDeleteParameters substitutes parameters in a DELETE statement.
func (e *Executor) substituteDeleteParameters(stmt *ast.Delete, paramValues map[string]string) *ast.Delete {
	newStmt := *stmt

	// Substitute WHERE clause
	if stmt.Where != nil {
		newWhere := e.substituteWhereClause(stmt.Where, paramValues)
		newStmt.Where = newWhere
	}

	return &newStmt
}

// substituteWhereClause substitutes parameters in a WHERE clause.
func (e *Executor) substituteWhereClause(where *ast.WhereClause, paramValues map[string]string) *ast.WhereClause {
	if where == nil {
		return nil
	}

	newWhere := *where
	newWhere.Expr = substituteScalar(where.Expr, paramValues)

	// Substitute value in WHERE clause
	if where.Value.Kind == "identifier" {
		if paramVal, exists := paramValues[where.Value.Value]; exists {
			newWhere.Value = inferLiteralType(paramVal)
		}
	} else if paramVal, exists := paramValues[where.Value.Value]; exists {
		newWhere.Value = ast.Literal{Kind: where.Value.Kind, Value: paramVal}
	}

	return &newWhere
}

// inferLiteralType attempts to infer the type of a literal value.
// Returns a literal with the appropriate type (number or string).
func inferLiteralType(value string) ast.Literal {
	// Try to parse as integer
	var intVal int
	if _, err := fmt.Sscanf(value, "%d", &intVal); err == nil {
		return ast.Literal{Kind: "number", Value: value}
	}

	// Default to string
	return ast.Literal{Kind: "string", Value: value}
}

package executor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"dbf/internal/ast"
)

var (
	errDivisionByZero    = errors.New("division by zero")
	errIntegerOutOfRange = errors.New("integer out of range")
	errStringTooLong     = errors.New("string value too long")
	errResultTooLarge    = errors.New("query result too large")
	errLikeWork          = errors.New("LIKE work limit exceeded")
	errWorkLimit         = errors.New("query work limit exceeded")
)

// Memory limits of expression evaluation. The server takes queries without
// authentication, so text built by expressions must stay bounded.
const (
	maxTextValue   = 1 << 20  // bytes of one built string
	maxRowScratch  = 8 << 20  // bytes built while evaluating one row
	maxQueryValues = 64 << 20 // bytes of computed values kept by one query
	// maxLikeSteps bounds the LIKE matching of one query to a few seconds; the
	// wire protocol has no time limit.
	maxLikeSteps = 400_000_000
	// maxWork bounds everything a statement evaluates, triggers included, also
	// after it can no longer be cancelled. A unit is an expression node, a
	// predicate on a row, or workBytes of text; a nested statement costs more.
	maxWork       = 20_000_000
	workBytes     = 64
	statementWork = 100
	// Saving a table to disk rewrites it: a few milliseconds, plus some
	// microseconds per row. Only chained writes pay it (see spendNestedWrite);
	// saveWork is multiplied by the nesting depth, so deep chains run out early.
	saveWork    = 4000
	saveRowWork = 4
	// Matching steps and expression nodes between checks of the context.
	likeCheckEvery = 4096
	evalCheckEvery = 1024
)

// queryBudget is what is left of the limits of one client statement. It travels
// in the context so subqueries, views, triggers, procedures and anything else
// nested in the statement share it.
type queryBudget struct {
	remaining, likeSteps, work int
	extended                   bool // see queryBudget.extend
}

// extend grants again what was spent since before, once per statement, for
// selecting the rows of a write a second time after its BEFORE triggers.
func (b *queryBudget) extend(before, after queryBudget) {
	if b.extended {
		return
	}
	b.extended = true
	b.remaining += before.remaining - after.remaining
	b.likeSteps += before.likeSteps - after.likeSteps
	b.work += before.work - after.work
}

type budgetKey struct{}

// nestedKey holds how deep a statement run by another statement is nested.
type nestedKey struct{}

func newBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetKey{}, &queryBudget{remaining: maxQueryValues, likeSteps: maxLikeSteps, work: maxWork})
}

func budgetOf(ctx context.Context) *queryBudget {
	b, _ := ctx.Value(budgetKey{}).(*queryBudget)
	return b
}

func nesting(ctx context.Context) int {
	depth, _ := ctx.Value(nestedKey{}).(int)
	return depth
}

// statementContext gives a client statement its budget; a nested one shares it
// and pays for running.
func statementContext(ctx context.Context) (context.Context, error) {
	if budgetOf(ctx) == nil {
		return newBudget(ctx), nil
	}
	ctx = context.WithValue(ctx, nestedKey{}, nesting(ctx)+1)
	return ctx, spendWork(ctx, statementWork)
}

// spendWork charges units of general work to the statement.
func spendWork(ctx context.Context, units int) error {
	if b := budgetOf(ctx); b != nil {
		if b.work -= units; b.work < 0 {
			return errWorkLimit
		}
	}
	return nil
}

// charge accounts for a computed value that the query keeps.
func charge(ctx context.Context, v interface{}) error {
	s, ok := v.(string)
	b, _ := ctx.Value(budgetKey{}).(*queryBudget)
	if !ok || b == nil {
		return nil
	}
	b.remaining -= len(s)
	if b.remaining < 0 {
		return errResultTooLarge
	}
	return nil
}

// scalarEnv is what an expression is evaluated against.
type scalarEnv struct {
	ctx     context.Context
	nodes   int // evaluated, to check ctx now and then
	row     []interface{}
	resolve func(string) (int, error)
	now     time.Time // fixed on first use so a statement sees one instant
	scratch int       // bytes built for the current row
}

func (env *scalarEnv) setRow(row []interface{}) { env.row, env.scratch = row, 0 }

// reserve must be called before building a string of n bytes.
func (env *scalarEnv) reserve(n int) error {
	if n > maxTextValue {
		return errStringTooLong
	}
	env.scratch += n
	if env.scratch > maxRowScratch {
		return errResultTooLarge
	}
	return nil
}

func (env *scalarEnv) clock() time.Time {
	if env.now.IsZero() {
		env.now = time.Now()
	}
	return env.now
}

// computeScalars appends one column to rs for every scalar expression of the
// select list and binds it into itemIdx. Rows are copied, never extended in
// place, because they may be shared with a stored table.
func computeScalars(ctx context.Context, stmt *ast.Select, rs *rowset, itemIdx []int) error {
	var items []int
	for i, id := range stmt.Columns {
		if id.Expr != nil {
			items = append(items, i)
		}
	}
	if len(items) == 0 {
		return nil
	}

	resolve := func(name string) (int, error) {
		if rs.exprRefs != nil { // grouped: values captured by groupRows
			if idx, ok := rs.exprRefs[name]; ok {
				return idx, nil
			}
			return -1, fmt.Errorf("column %s not found", name)
		}
		return rs.resolve(name)
	}
	// Bind every reference up front so a bad column or argument count fails
	// even with no rows.
	bound := map[string]int{}
	for _, i := range items {
		if err := checkArity(stmt.Columns[i].Expr); err != nil {
			return err
		}
		for _, name := range stmt.Columns[i].Expr.ColumnRefs() {
			idx, err := resolve(name)
			if err != nil {
				return err
			}
			bound[name] = idx
		}
	}
	env := &scalarEnv{ctx: ctx, resolve: func(name string) (int, error) { return bound[name], nil }}

	base := len(rs.cols)
	rows := make([][]interface{}, len(rs.rows))
	for r, row := range rs.rows {
		if err := checkCtx(ctx); err != nil {
			return err
		}
		env.setRow(row)
		out := make([]interface{}, base+len(items))
		copy(out[:base], row)
		for n, i := range items {
			v, err := env.eval(stmt.Columns[i].Expr)
			if err != nil {
				return err
			}
			if err := charge(ctx, v); err != nil {
				return err
			}
			out[base+n] = v
		}
		rows[r] = out
	}
	rs.rows = rows

	for n, i := range items {
		rs.cols = append(rs.cols, joinColumn{typ: "TEXT", hidden: true, scalarAlias: stmt.Columns[i].Alias})
		itemIdx[i] = base + n
	}
	return nil
}

// eval evaluates an expression. The result is an int, float64, string, bool or
// nil (NULL), except that a bare column keeps the stored cell. NULL propagates
// through every operator but AND, OR, IS NULL and the functions that skip it.
// Recursion is bounded by the parser's node limit.
func (env *scalarEnv) eval(x *ast.ScalarExpr) (interface{}, error) {
	if err := spendWork(env.ctx, 1); err != nil {
		return nil, err
	}
	v, err := env.evalNode(x)
	if s, ok := v.(string); ok && err == nil {
		err = spendWork(env.ctx, len(s)/workBytes)
	}
	return v, err
}

func (env *scalarEnv) evalNode(x *ast.ScalarExpr) (interface{}, error) {
	if env.nodes++; env.nodes%evalCheckEvery == 0 {
		if err := checkCtx(env.ctx); err != nil {
			return nil, err
		}
	}
	switch x.Kind {
	case "literal":
		return literalValue(x.Literal)
	case "column":
		idx, err := env.resolve(x.Column)
		if err != nil {
			return nil, err
		}
		if idx < 0 || idx >= len(env.row) {
			return nil, nil
		}
		return env.row[idx], nil
	case "unary":
		return env.evalUnary(x)
	case "binary":
		return env.evalBinary(x)
	case "not":
		b, null, err := env.truth(x.Left)
		if err != nil || null {
			return nil, err
		}
		return !b, nil
	case "isnull":
		v, err := env.eval(x.Left)
		if err != nil {
			return nil, err
		}
		return (v == nil) != x.Negate, nil
	case "in":
		return env.evalIn(x)
	case "between":
		return env.evalBetween(x)
	case "like":
		return env.evalLike(x)
	case "case":
		return env.evalCase(x)
	case "cast":
		v, err := env.eval(x.Left)
		if err != nil || v == nil {
			return nil, err
		}
		strict := x.Left.Kind == "literal" && x.Left.Literal.Kind == "string"
		return env.cast(v, x.Type, x.TypeArgs, strict)
	case "func":
		return env.call(x)
	}
	return nil, fmt.Errorf("unsupported expression kind %q", x.Kind)
}

// truth evaluates a condition with three-valued logic.
func (env *scalarEnv) truth(x *ast.ScalarExpr) (value, null bool, err error) {
	v, err := env.eval(x)
	if err != nil || v == nil {
		return false, v == nil, err
	}
	b, err := toBool(v)
	return b, false, err
}

func (env *scalarEnv) evalUnary(x *ast.ScalarExpr) (interface{}, error) {
	// The sign belongs to the literal so the smallest integer fits.
	if x.Op == "-" && x.Left.Kind == "literal" && x.Left.Literal.Kind == "number" &&
		!strings.HasPrefix(x.Left.Literal.Value, "-") {
		return literalValue(ast.Literal{Kind: "number", Value: "-" + x.Left.Literal.Value})
	}
	v, err := env.eval(x.Left)
	if err != nil || v == nil {
		return nil, err
	}
	n, err := toNumber(v)
	if err != nil || x.Op == "+" {
		return n, err
	}
	if i, ok := n.(int); ok {
		if i == math.MinInt {
			return nil, errIntegerOutOfRange
		}
		return -i, nil
	}
	return -n.(float64), nil
}

func (env *scalarEnv) evalBinary(x *ast.ScalarExpr) (interface{}, error) {
	if x.Op == "AND" || x.Op == "OR" {
		// FALSE decides AND and TRUE decides OR, even against NULL.
		decides := x.Op == "OR"
		left, leftNull, err := env.truth(x.Left)
		if err != nil {
			return nil, err
		}
		if !leftNull && left == decides {
			return decides, nil
		}
		right, rightNull, err := env.truth(x.Right)
		if err != nil {
			return nil, err
		}
		if !rightNull && right == decides {
			return decides, nil
		}
		if leftNull || rightNull {
			return nil, nil
		}
		return !decides, nil
	}

	left, err := env.eval(x.Left)
	if err != nil {
		return nil, err
	}
	right, err := env.eval(x.Right)
	if err != nil || left == nil || right == nil {
		return nil, err
	}
	switch x.Op {
	case "=", "<>", "!=", "<", "<=", ">", ">=":
		return whereMatches(left, x.Op, right), nil
	case "||":
		a, b := scalarText(left), scalarText(right)
		if err := env.reserve(len(a) + len(b)); err != nil {
			return nil, err
		}
		return a + b, nil
	}
	a, err := toNumber(left)
	if err != nil {
		return nil, err
	}
	b, err := toNumber(right)
	if err != nil {
		return nil, err
	}
	return arith(x.Op, a, b)
}

func arith(op string, a, b interface{}) (interface{}, error) {
	ai, aInt := a.(int)
	bi, bInt := b.(int)
	if aInt && bInt {
		return intArith(op, ai, bi)
	}
	return floatArith(op, asFloat(a), asFloat(b))
}

func (env *scalarEnv) evalIn(x *ast.ScalarExpr) (interface{}, error) {
	v, err := env.eval(x.Left)
	if err != nil || v == nil {
		return nil, err
	}
	sawNull := false
	for _, item := range x.Args {
		w, err := env.eval(item)
		if err != nil {
			return nil, err
		}
		if w == nil {
			sawNull = true
		} else if compareCells(v, w) == 0 {
			return !x.Negate, nil
		}
	}
	if sawNull {
		return nil, nil
	}
	return x.Negate, nil
}

func (env *scalarEnv) evalBetween(x *ast.ScalarExpr) (interface{}, error) {
	var vals [3]interface{}
	for i, n := range []*ast.ScalarExpr{x.Left, x.Args[0], x.Args[1]} {
		v, err := env.eval(n)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	v, low, high := vals[0], vals[1], vals[2]
	// One failing bound decides the answer even if the other is NULL.
	if v != nil && low != nil && compareCells(v, low) < 0 ||
		v != nil && high != nil && compareCells(v, high) > 0 {
		return x.Negate, nil
	}
	if v == nil || low == nil || high == nil {
		return nil, nil
	}
	return !x.Negate, nil
}

// maxLikePattern keeps LIKE matching (text length times pattern length) cheap.
const maxLikePattern = 1000

func (env *scalarEnv) evalLike(x *ast.ScalarExpr) (interface{}, error) {
	v, err := env.eval(x.Left)
	if err != nil {
		return nil, err
	}
	p, err := env.eval(x.Right)
	if err != nil || v == nil || p == nil {
		return nil, err
	}
	text, pattern := scalarText(v), scalarText(p)
	if len(pattern) > maxLikePattern {
		return nil, errors.New("LIKE pattern too long")
	}
	if len(text) > maxTextValue {
		return nil, errStringTooLong
	}
	if x.Op == "ILIKE" {
		text, pattern = strings.ToLower(text), strings.ToLower(pattern)
	}
	match, err := likeMatch(env.ctx, text, pattern)
	if err != nil {
		return nil, err
	}
	return match != x.Negate, nil
}

// spendLike charges matching steps to the query and checks the context.
func spendLike(ctx context.Context, steps int) error {
	if b, ok := ctx.Value(budgetKey{}).(*queryBudget); ok {
		if b.likeSteps -= steps; b.likeSteps < 0 {
			return errLikeWork
		}
	}
	return checkCtx(ctx)
}

// likeMatch matches % (any run), _ (one character) and backslash escapes. It
// only ever backtracks to the last %, so it cannot go exponential, but it can
// take text length times pattern length steps: they are metered.
func likeMatch(ctx context.Context, text, pattern string) (bool, error) {
	// Converting the operands costs work too.
	if err := spendLike(ctx, len(text)+len(pattern)); err != nil {
		return false, err
	}
	steps := 0
	t, p := []rune(text), []rune(pattern)
	ti, pi, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		if steps++; steps == likeCheckEvery {
			if err := spendLike(ctx, steps); err != nil {
				return false, err
			}
			steps = 0
		}
		if pi < len(p) {
			switch c := p[pi]; {
			case c == '%':
				star, mark = pi, ti
				pi++
				continue
			case c == '_':
				ti++
				pi++
				continue
			case c == '\\' && pi+1 < len(p):
				if p[pi+1] == t[ti] {
					ti++
					pi += 2
					continue
				}
			case c == t[ti]:
				ti++
				pi++
				continue
			}
		}
		if star < 0 {
			return false, spendLike(ctx, steps)
		}
		mark++
		ti, pi = mark, star+1
	}
	for pi < len(p) && p[pi] == '%' {
		pi++
	}
	return pi == len(p), spendLike(ctx, steps)
}

// evalCase only evaluates the conditions it reaches and the branch it takes.
func (env *scalarEnv) evalCase(x *ast.ScalarExpr) (interface{}, error) {
	var operand interface{}
	if x.Left != nil {
		var err error
		if operand, err = env.eval(x.Left); err != nil {
			return nil, err
		}
	}
	for i := 0; i+1 < len(x.Args); i += 2 {
		match := false
		if x.Left == nil {
			b, _, err := env.truth(x.Args[i])
			if err != nil {
				return nil, err
			}
			match = b
		} else {
			w, err := env.eval(x.Args[i])
			if err != nil {
				return nil, err
			}
			match = operand != nil && w != nil && compareCells(operand, w) == 0
		}
		if match {
			return env.eval(x.Args[i+1])
		}
	}
	if x.Right == nil {
		return nil, nil
	}
	return env.eval(x.Right)
}

func toBool(v interface{}) (bool, error) {
	switch b := v.(type) {
	case bool:
		return b, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "t", "true", "yes", "on", "1":
			return true, nil
		case "f", "false", "no", "off", "0":
			return false, nil
		}
	}
	return false, fmt.Errorf("invalid input syntax for type boolean: %q", clip(v))
}

// clip shortens a value quoted in an error message.
func clip(v interface{}) string {
	s := fmt.Sprint(v)
	if utf8.RuneCountInString(s) > 60 {
		return string([]rune(s)[:60]) + "..."
	}
	return s
}

func literalValue(lit ast.Literal) (interface{}, error) {
	switch lit.Kind {
	case "null":
		return nil, nil
	case "bool":
		return lit.Value == "true", nil
	case "number":
		if !strings.ContainsAny(lit.Value, ".eE") {
			i, err := strconv.Atoi(lit.Value)
			if err != nil {
				return nil, errIntegerOutOfRange
			}
			return i, nil
		}
		return toNumber(lit.Value)
	}
	return lit.Value, nil
}

// toNumber converts an operand to int or float64. Cells may hold numbers as
// strings (literals are stored that way).
func toNumber(v interface{}) (interface{}, error) {
	switch n := v.(type) {
	case int:
		return n, nil
	case int32:
		return int(n), nil
	case int64:
		return int(n), nil
	case float32:
		return float64(n), nil
	case float64:
		return n, nil
	case string:
		s := strings.TrimSpace(n)
		i, err := strconv.Atoi(s)
		if err == nil {
			return i, nil
		}
		if errors.Is(err, strconv.ErrRange) {
			return nil, errIntegerOutOfRange
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f, nil
		}
	}
	return nil, fmt.Errorf("invalid input for arithmetic: %q is not a number", clip(v))
}

func asFloat(v interface{}) float64 {
	if i, ok := v.(int); ok {
		return float64(i)
	}
	return v.(float64)
}

// scalarText renders an operand of ||, without exponent notation.
func scalarText(v interface{}) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func intArith(op string, a, b int) (interface{}, error) {
	switch op {
	case "+":
		c := a + b
		if (c > a) != (b > 0) {
			return nil, errIntegerOutOfRange
		}
		return c, nil
	case "-":
		c := a - b
		if (c < a) != (b > 0) {
			return nil, errIntegerOutOfRange
		}
		return c, nil
	case "*":
		c := a * b
		if a != 0 && (c/a != b || (a == -1 && b == math.MinInt)) {
			return nil, errIntegerOutOfRange
		}
		return c, nil
	case "/", "%":
		if b == 0 {
			return nil, errDivisionByZero
		}
		if op == "%" {
			return a % b, nil
		}
		if a == math.MinInt && b == -1 {
			return nil, errIntegerOutOfRange
		}
		return a / b, nil // truncates toward zero, as PostgreSQL does
	}
	return nil, fmt.Errorf("unsupported operator %q", op)
}

func floatArith(op string, a, b float64) (interface{}, error) {
	var c float64
	switch op {
	case "+":
		c = a + b
	case "-":
		c = a - b
	case "*":
		c = a * b
	case "/", "%":
		if b == 0 {
			return nil, errDivisionByZero
		}
		if op == "/" {
			c = a / b
		} else {
			c = math.Mod(a, b)
		}
	default:
		return nil, fmt.Errorf("unsupported operator %q", op)
	}
	if math.IsInf(c, 0) || math.IsNaN(c) {
		return nil, errors.New("numeric value out of range")
	}
	return c, nil
}

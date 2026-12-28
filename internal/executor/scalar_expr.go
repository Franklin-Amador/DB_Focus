package executor

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"dbf/internal/ast"
)

var (
	errDivisionByZero    = errors.New("division by zero")
	errIntegerOutOfRange = errors.New("integer out of range")
)

// computeScalars appends one column to rs for every scalar expression of the
// select list and binds it into itemIdx. Rows are copied, never extended in
// place, because they may be shared with a stored table.
func computeScalars(stmt *ast.Select, rs *rowset, itemIdx []int) error {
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
	// Bind every reference up front so a bad column fails even with no rows.
	bound := map[string]int{}
	for _, i := range items {
		for _, name := range stmt.Columns[i].Expr.ColumnRefs() {
			idx, err := resolve(name)
			if err != nil {
				return err
			}
			bound[name] = idx
		}
	}
	lookup := func(name string) (int, error) { return bound[name], nil }

	base := len(rs.cols)
	rows := make([][]interface{}, len(rs.rows))
	for r, row := range rs.rows {
		out := make([]interface{}, base+len(items))
		copy(out[:base], row)
		for n, i := range items {
			v, err := evalScalar(stmt.Columns[i].Expr, row, lookup)
			if err != nil {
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

// evalScalar evaluates an expression against a row. The result is an int,
// float64, string, bool or nil (NULL), except that a bare column keeps the
// stored cell. NULL propagates through every operator.
func evalScalar(x *ast.ScalarExpr, row []interface{}, resolve func(string) (int, error)) (interface{}, error) {
	switch x.Kind {
	case "literal":
		return literalValue(x.Literal)
	case "column":
		idx, err := resolve(x.Column)
		if err != nil {
			return nil, err
		}
		if idx < 0 || idx >= len(row) {
			return nil, nil
		}
		return row[idx], nil
	case "unary":
		// The sign belongs to the literal so the smallest integer fits.
		if x.Op == "-" && x.Left.Kind == "literal" && x.Left.Literal.Kind == "number" &&
			!strings.HasPrefix(x.Left.Literal.Value, "-") {
			return literalValue(ast.Literal{Kind: "number", Value: "-" + x.Left.Literal.Value})
		}
		v, err := evalScalar(x.Left, row, resolve)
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
	case "binary":
		left, err := evalScalar(x.Left, row, resolve)
		if err != nil {
			return nil, err
		}
		right, err := evalScalar(x.Right, row, resolve)
		if err != nil || left == nil || right == nil {
			return nil, err
		}
		if x.Op == "||" {
			return scalarText(left) + scalarText(right), nil
		}
		a, err := toNumber(left)
		if err != nil {
			return nil, err
		}
		b, err := toNumber(right)
		if err != nil {
			return nil, err
		}
		ai, aInt := a.(int)
		bi, bInt := b.(int)
		if aInt && bInt {
			return intArith(x.Op, ai, bi)
		}
		return floatArith(x.Op, asFloat(a), asFloat(b))
	}
	return nil, fmt.Errorf("unsupported expression kind %q", x.Kind)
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
	return nil, fmt.Errorf("invalid input for arithmetic: %q is not a number", fmt.Sprint(v))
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

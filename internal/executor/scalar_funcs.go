package executor

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"dbf/internal/ast"
)

// funcArity gives the minimum and maximum argument count of each scalar
// function; a negative maximum means unlimited.
var funcArity = map[string][2]int{
	"upper": {1, 1}, "lower": {1, 1}, "length": {1, 1}, "char_length": {1, 1},
	"trim": {1, 1}, "ltrim": {1, 1}, "rtrim": {1, 1}, "concat": {1, -1},
	"substring": {2, 3}, "substr": {2, 3}, "replace": {3, 3},
	"coalesce": {1, -1}, "nullif": {2, 2}, "abs": {1, 1}, "round": {1, 2},
	"ceil": {1, 1}, "ceiling": {1, 1}, "floor": {1, 1}, "mod": {2, 2},
	"greatest": {1, -1}, "least": {1, -1},
	"now": {0, 0}, "current_timestamp": {0, 0}, "current_date": {0, 0},
}

// checkArity rejects a call with the wrong number of arguments anywhere in x.
func checkArity(x *ast.ScalarExpr) error {
	var err error
	x.Walk(func(n *ast.ScalarExpr) {
		if n.Kind == "func" && err == nil {
			err = arityError(n)
		}
	})
	return err
}

func arityError(x *ast.ScalarExpr) error {
	a, ok := funcArity[x.Op]
	if !ok {
		return fmt.Errorf("function %s does not exist", x.Op)
	}
	if len(x.Args) < a[0] || (a[1] >= 0 && len(x.Args) > a[1]) {
		return fmt.Errorf("function %s: wrong number of arguments (%d)", x.Op, len(x.Args))
	}
	return nil
}

// call evaluates a built-in function with PostgreSQL semantics: text is counted
// in characters, and NULL arguments give NULL except where noted.
func (env *scalarEnv) call(x *ast.ScalarExpr) (interface{}, error) {
	if err := arityError(x); err != nil {
		return nil, err
	}
	switch x.Op {
	case "now", "current_timestamp":
		return env.clock().Format("2006-01-02 15:04:05.000000-07"), nil
	case "current_date":
		return env.clock().Format("2006-01-02"), nil
	case "coalesce": // stops at the first non-NULL argument
		for _, a := range x.Args {
			if v, err := env.eval(a); err != nil || v != nil {
				return v, err
			}
		}
		return nil, nil
	case "concat": // skips NULLs
		var b strings.Builder
		for _, a := range x.Args {
			v, err := env.eval(a)
			if err != nil {
				return nil, err
			}
			if v == nil {
				continue
			}
			s := scalarText(v)
			if b.Len()+len(s) > maxTextValue {
				return nil, errStringTooLong
			}
			b.WriteString(s)
		}
		if err := env.reserve(b.Len()); err != nil {
			return nil, err
		}
		return b.String(), nil
	case "greatest", "least": // skip NULLs
		var best interface{}
		for _, a := range x.Args {
			v, err := env.eval(a)
			if err != nil {
				return nil, err
			}
			if v == nil {
				continue
			}
			if best == nil || (x.Op == "greatest") == (compareCells(v, best) > 0) {
				best = v
			}
		}
		return best, nil
	case "nullif":
		a, err := env.eval(x.Args[0])
		if err != nil {
			return nil, err
		}
		b, err := env.eval(x.Args[1])
		if err != nil {
			return nil, err
		}
		if a != nil && b != nil && compareCells(a, b) == 0 {
			return nil, nil
		}
		return a, nil
	}

	// The rest are strict and take at most three arguments.
	args := make([]interface{}, len(x.Args))
	null := false
	for i, a := range x.Args {
		v, err := env.eval(a)
		if err != nil {
			return nil, err
		}
		args[i], null = v, null || v == nil
	}
	if null {
		return nil, nil
	}

	switch x.Op {
	case "upper", "lower", "trim", "ltrim", "rtrim":
		s := scalarText(args[0])
		if err := env.reserve(len(s)); err != nil {
			return nil, err
		}
		var out string
		switch x.Op {
		case "upper":
			out = strings.Map(unicode.ToUpper, s)
		case "lower":
			out = strings.Map(unicode.ToLower, s)
		case "trim":
			out = strings.Trim(s, " ")
		case "ltrim":
			out = strings.TrimLeft(s, " ")
		default:
			out = strings.TrimRight(s, " ")
		}
		if len(out) > maxTextValue { // case mapping can widen characters
			return nil, errStringTooLong
		}
		return out, nil
	case "length", "char_length":
		return utf8.RuneCountInString(scalarText(args[0])), nil
	case "replace":
		s, from, to := scalarText(args[0]), scalarText(args[1]), scalarText(args[2])
		size := len(s)
		if from != "" {
			size += strings.Count(s, from) * (len(to) - len(from))
		}
		if err := env.reserve(size); err != nil {
			return nil, err
		}
		if from == "" {
			return s, nil
		}
		return strings.ReplaceAll(s, from, to), nil
	case "substring", "substr":
		return env.substring(args)
	case "mod":
		a, err := toNumber(args[0])
		if err != nil {
			return nil, err
		}
		b, err := toNumber(args[1])
		if err != nil {
			return nil, err
		}
		return arith("%", a, b)
	}

	n, err := toNumber(args[0])
	if err != nil {
		return nil, err
	}
	i, isInt := n.(int)
	switch x.Op {
	case "abs":
		if !isInt {
			return math.Abs(n.(float64)), nil
		}
		if i == math.MinInt {
			return nil, errIntegerOutOfRange
		}
		return max(i, -i), nil
	case "round":
		places := 0
		if len(args) == 2 {
			if places, err = toInt(args[1]); err != nil {
				return nil, err
			}
		}
		if !isInt {
			return roundDecimal(n.(float64), places)
		}
		if places >= 0 {
			return i, nil
		}
		f, err := roundDecimal(float64(i), places)
		if err != nil {
			return nil, err
		}
		return floatToInt(f)
	}
	if isInt {
		return i, nil // ceil and floor of an integer
	}
	if x.Op == "floor" {
		return math.Floor(n.(float64)) + 0, nil
	}
	return math.Ceil(n.(float64)) + 0, nil // + 0 turns -0 into 0
}

// substring follows SUBSTRING(s FROM start FOR length): positions are 1-based
// and the window may begin before the string.
func (env *scalarEnv) substring(args []interface{}) (interface{}, error) {
	s := scalarText(args[0])
	if err := env.reserve(len(s)); err != nil {
		return nil, err
	}
	r := []rune(s)
	start, err := toInt(args[1])
	if err != nil {
		return nil, err
	}
	end := len(r) + 1
	if len(args) == 3 {
		length, err := toInt(args[2])
		if err != nil {
			return nil, err
		}
		if length < 0 {
			return nil, errors.New("negative substring length not allowed")
		}
		// start + length < end, written so it cannot overflow.
		if start <= end && length < end-start {
			end = start + length
		}
	}
	start = max(start, 1)
	if end <= start || start > len(r) {
		return "", nil
	}
	return string(r[start-1 : end-1]), nil
}

func toInt(v interface{}) (int, error) {
	n, err := toNumber(v)
	if err != nil {
		return 0, err
	}
	i, ok := n.(int)
	if !ok {
		return 0, fmt.Errorf("integer argument expected, got %q", clip(v))
	}
	return i, nil
}

// roundDecimal rounds half away from zero on the decimal digits of f, so
// round(2.675, 2) is 2.68 as with PostgreSQL numerics.
func roundDecimal(f float64, places int) (float64, error) {
	if places > 30 {
		return f, nil
	}
	places = max(places, -400)
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
	if !ok {
		return 0, errors.New("numeric value out of range")
	}
	var text string
	if places >= 0 {
		text = r.FloatString(places)
	} else {
		scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-places)), nil))
		r.Quo(r, scale)
		q, _ := new(big.Rat).SetString(r.FloatString(0))
		text = q.Mul(q, scale).FloatString(0)
	}
	out, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, errors.New("numeric value out of range")
	}
	return out + 0, nil
}

func floatToInt(f float64) (int, error) {
	if f >= math.MaxInt64 || f < math.MinInt64 {
		return 0, errIntegerOutOfRange
	}
	return int(f), nil
}

// cast converts a non-NULL value to the named type. strict marks a string
// literal, which must be written as the target type ('3.5'::int is an error);
// stored numbers are kept as strings and are rounded instead.
func (env *scalarEnv) cast(v interface{}, typ string, args []int, strict bool) (interface{}, error) {
	invalid := func() error {
		return fmt.Errorf("invalid input syntax for type %s: %q", typ, clip(v))
	}
	switch typ {
	case "text", "varchar", "bpchar":
		s := scalarText(v)
		if len(args) > 0 && utf8.RuneCountInString(s) > args[0] {
			if err := env.reserve(len(s)); err != nil {
				return nil, err
			}
			s = string([]rune(s)[:args[0]])
		}
		return s, nil
	case "bool":
		switch n := v.(type) {
		case int:
			return n != 0, nil
		case float64:
			return nil, fmt.Errorf("cannot cast type numeric to boolean")
		}
		return toBool(v)
	}

	if b, ok := v.(bool); ok {
		if typ != "int4" {
			return nil, fmt.Errorf("cannot cast type boolean to %s", typ)
		}
		if b {
			return 1, nil
		}
		return 0, nil
	}
	n, err := toNumber(v)
	if err != nil {
		return nil, invalid()
	}
	switch typ {
	case "int2", "int4", "int8":
		i, ok := n.(int)
		if !ok {
			if strict {
				return nil, invalid()
			}
			if i, err = floatToInt(math.Round(n.(float64))); err != nil {
				return nil, err
			}
		}
		if typ == "int2" && (i < math.MinInt16 || i > math.MaxInt16) ||
			typ == "int4" && (i < math.MinInt32 || i > math.MaxInt32) {
			return nil, errIntegerOutOfRange
		}
		return i, nil
	}
	f := asFloat(n)
	if typ == "numeric" && len(args) > 0 {
		scale := 0
		if len(args) > 1 {
			scale = args[1]
		}
		return roundDecimal(f, scale)
	}
	return f, nil
}

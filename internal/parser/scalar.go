package parser

import (
	"fmt"
	"strconv"
	"strings"

	"dbf/internal/ast"
)

// Tokens emitted only while the lexer is in arithmetic mode (TokenStar doubles
// as multiplication). tokenSkip marks input the lexer drops.
const (
	tokenPlus    TokenType = "+"
	tokenMinus   TokenType = "-"
	tokenSlash   TokenType = "/"
	tokenPercent TokenType = "%"
	tokenConcat  TokenType = "||"
	tokenIllegal TokenType = "ILLEGAL"
	tokenSkip    TokenType = "SKIP"
)

// Limits on what a single statement may nest or build. The server is exposed
// without authentication and a Go stack overflow kills the process.
const (
	maxExprDepth  = 200   // parentheses, unary, CASE, CAST, calls, NOT, subqueries
	maxExprNodes  = 2000  // nodes per expression, so trees stay shallow to walk
	maxWhereTerms = 10000 // AND/OR operands in one chain
)

// enter counts one level of nesting, recording a definitive error past the
// limit. Every successful call is paired with leave.
func (p *Parser) enter() bool {
	if p.depth >= maxExprDepth {
		p.exprErr = p.errorf("expression too deeply nested")
		return false
	}
	p.depth++
	return true
}

func (p *Parser) leave() { p.depth-- }

// node counts and returns a new expression node.
func (p *Parser) node(n ast.ScalarExpr) (*ast.ScalarExpr, bool) {
	p.nodes++
	if p.nodes > maxExprNodes {
		p.exprErr = p.errorf("expression too deeply nested")
		return nil, false
	}
	return &n, true
}

// seek repositions the lexer at byte offset off.
func (l *Lexer) seek(off int) {
	l.pos = off - 1
	l.readChar()
}

// scanArith lexes the tokens that differ in arithmetic mode. It reports
// ok=false when the normal rules apply. Characters the normal lexer silently
// drops or turns into EOF become ILLEGAL, so they reject the expression.
func (l *Lexer) scanArith() (Token, bool) {
	for l.ch == '/' && l.peekChar() == '*' {
		end := strings.Index(l.input[l.pos+2:], "*/")
		if end < 0 {
			return Token{Type: tokenIllegal, Pos: l.pos}, true
		}
		l.seek(l.pos + 2 + end + 2)
		l.skipWhitespace()
	}

	tok := Token{Pos: l.pos}
	emit := func(tt TokenType, width int) (Token, bool) {
		tok.Type, tok.Literal = tt, l.input[l.pos:l.pos+width]
		l.seek(l.pos + width)
		return tok, true
	}

	switch {
	case l.ch == '+':
		return emit(tokenPlus, 1)
	case l.ch == '-':
		return emit(tokenMinus, 1)
	case l.ch == '/':
		return emit(tokenSlash, 1)
	case l.ch == '%':
		return emit(tokenPercent, 1)
	case l.ch == '|' && l.peekChar() == '|':
		return emit(tokenConcat, 2)
	case isDigit(l.ch) || (l.ch == '.' && isDigit(l.peekChar())):
		start := l.pos
		for isDigit(l.ch) {
			l.readChar()
		}
		if l.ch == '.' {
			l.readChar()
			for isDigit(l.ch) {
				l.readChar()
			}
		}
		if (l.ch == 'e' || l.ch == 'E') && isDigit(l.peekChar()) {
			l.readChar()
			for isDigit(l.ch) {
				l.readChar()
			}
		}
		tok.Type, tok.Literal = TokenNumber, l.input[start:l.pos]
		return tok, true
	case l.ch == '\'':
		var b strings.Builder
		for l.readChar(); l.ch != 0; l.readChar() {
			if l.ch == '\'' {
				if l.peekChar() != '\'' {
					l.readChar()
					tok.Type, tok.Literal = TokenString, b.String()
					return tok, true
				}
				l.readChar() // '' is an escaped quote
			}
			b.WriteByte(l.ch)
		}
		tok.Type = tokenIllegal
		return tok, true
	case l.ch == 0, isLetter(l.ch), strings.IndexByte(`,()*;."=<>$`, l.ch) >= 0,
		l.ch == '!' && l.peekChar() == '=', l.ch == ':' && l.peekChar() == ':':
		return Token{}, false
	default:
		return emit(tokenIllegal, 1)
	}
}

// enterArithmetic re-reads the current position with arithmetic tokens. It
// rewinds to the end of the previous token: the normal lexer drops a bare '-',
// so the current token may sit past the start of the expression.
func (p *Parser) enterArithmetic() {
	p.l.arith = true
	p.l.seek(p.prevEnd)
	p.cur = p.l.NextToken()
	p.peek = p.l.NextToken()
	p.nodes = 0
}

// leaveArithmetic hands the input from the current token back to the normal
// lexer.
func (p *Parser) leaveArithmetic() {
	end := p.prevEnd
	p.l.arith = false
	p.l.seek(p.cur.Pos)
	p.cur = p.l.NextToken()
	p.peek = p.l.NextToken()
	p.prevEnd = end
}

// tryParseScalarItem tries to read a select-list item as a scalar expression
// with an optional alias. When the item is not one (a bare column, an unknown
// function, an aggregate, a subquery...) the parser and lexer are restored and
// ok is false, so the item follows the tolerant legacy path; p.exprErr is set
// when it must fail instead. stop reports that no further items follow.
func (p *Parser) tryParseScalarItem(exprIdx int) (id ast.Identifier, stop, ok bool) {
	savedParser, savedLexer := *p, *p.l
	restore := func() {
		limit := p.exprErr
		*p = savedParser
		*p.l = savedLexer
		p.exprErr = limit
	}

	p.enterArithmetic()
	expr, ok := p.parseScalarConcat()
	if !ok || expr.Kind == "column" {
		restore()
		if !ok && p.exprErr == nil {
			p.exprErr = p.truncatingCall()
		}
		return ast.Identifier{}, false, false
	}

	alias := ""
	switch {
	case p.cur.Type == TokenAs:
		p.next()
		word := p.cur.Type == TokenIdent ||
			(p.cur.Literal != "" && isLetter(p.cur.Literal[0]) && p.cur.Type != TokenString)
		if !word {
			restore()
			return ast.Identifier{}, false, false
		}
		alias = p.cur.Literal
		if p.cur.Type != TokenIdent {
			alias = p.l.input[p.cur.Pos:p.cur.End] // keyword: keep its spelling
		}
		p.next()
	case p.cur.Type == TokenIdent:
		alias = p.cur.Literal
		p.next()
	}

	switch p.cur.Type {
	case TokenComma, TokenFrom, TokenEOF, TokenSemicolon, TokenUnion, TokenRParen,
		TokenWhere, TokenGroup, TokenHaving, TokenQualify, TokenOrder, TokenLimit, TokenOffset:
	default:
		restore()
		return ast.Identifier{}, false, false
	}

	p.leaveArithmetic()

	if alias == "" {
		alias = defaultExprName(expr, exprIdx)
	}
	id = ast.Identifier{Alias: alias, Expr: expr}

	switch p.cur.Type {
	case TokenComma:
		p.next()
		return id, false, true
	case TokenWhere, TokenGroup, TokenHaving, TokenQualify:
		// Only reachable without FROM, where these clauses are ignored.
		p.skipSelectTail()
	case TokenOrder, TokenLimit, TokenOffset:
		if !p.tailParses() {
			p.skipSelectTail()
		}
	}
	return id, true, true
}

// tailParses reports whether the ORDER BY / LIMIT / OFFSET at the current
// position can be left for the enclosing query. It consumes nothing.
func (p *Parser) tailParses() bool {
	savedParser, savedLexer := *p, *p.l
	defer func() {
		*p = savedParser
		*p.l = savedLexer
	}()
	if _, err := p.parseOrderByClause(); err != nil {
		return false
	}
	if _, _, err := p.parseLimitOffset(); err != nil {
		return false
	}
	switch p.cur.Type {
	case TokenEOF, TokenSemicolon, TokenRParen, TokenUnion:
		return true
	}
	return false
}

// skipSelectTail discards the clauses of a SELECT without FROM, as the select
// list parser has always done.
func (p *Parser) skipSelectTail() {
	depth := 0
	for p.cur.Type != TokenEOF && p.cur.Type != TokenSemicolon {
		switch p.cur.Type {
		case TokenLParen:
			depth++
		case TokenRParen:
			if depth == 0 {
				return
			}
			depth--
		case TokenFrom, TokenUnion:
			if depth == 0 {
				return
			}
		}
		p.next()
	}
}

// defaultExprName names an unaliased item: functions and CASE after
// themselves, casts after their column (or type), anything else exprN.
func defaultExprName(x *ast.ScalarExpr, exprIdx int) string {
	switch x.Kind {
	case "func":
		return x.Op
	case "case":
		return "case"
	case "cast":
		if x.Left.Kind == "column" {
			return trimQualifier(x.Left.Column)
		}
		return x.Type
	}
	return fmt.Sprintf("expr%d", exprIdx)
}

// truncatingCall reports an error for an item that calls an unknown function
// next to + / % or ||: the legacy path would silently cut the statement at the
// operator. Catalog queries keep the legacy path. It consumes nothing.
func (p *Parser) truncatingCall() error {
	savedParser, savedLexer := *p, *p.l
	defer func() {
		*p = savedParser
		*p.l = savedLexer
	}()
	p.enterArithmetic()

	unknown, operator, depth := "", false, 0
scan:
	for p.cur.Type != TokenEOF && p.cur.Type != TokenSemicolon {
		switch p.cur.Type {
		case TokenLParen:
			depth++
		case TokenRParen:
			depth--
		case TokenComma, TokenFrom, TokenUnion:
			if depth <= 0 {
				break scan
			}
		case tokenPlus, tokenSlash, tokenPercent, tokenConcat:
			operator = operator || depth == 0
		case TokenIdent:
			name := p.cur.Literal
			upper := strings.ToUpper(name)
			if p.peek.Type == TokenLParen && !isScalarSyntax(name) &&
				!isAggregateFunc(upper) && !isRankingFunc(upper) {
				unknown = name
			}
		}
		p.next()
	}
	if unknown == "" || !operator {
		return nil
	}
	lower := strings.ToLower(p.l.input)
	if strings.Contains(lower, "pg_") || strings.Contains(lower, "information_schema") {
		return nil
	}
	return savedParser.errorf("function %s does not exist", unknown)
}

// tryParseWhereExpr reads an expression used as the left side of a predicate,
// leaving the parser at the comparison operator. A bare column is left to the
// ordinary (indexable) path.
func (p *Parser) tryParseWhereExpr() (*ast.ScalarExpr, bool) {
	savedParser, savedLexer := *p, *p.l
	p.enterArithmetic()
	paren := p.cur.Type == TokenLParen
	expr, ok := p.parseScalarConcat()
	if ok && expr.Kind != "column" {
		_, ok = whereOperator(p.cur.Type)
		ok = ok || p.cur.Type == TokenBetween || p.cur.Type == TokenIn ||
			(p.cur.Type == TokenNot && p.peek.Type == TokenIn)
	} else {
		ok = false
	}
	if ok {
		p.nodes = 0
		p.leaveArithmetic()
		return expr, true
	}
	// A parenthesized predicate group may be larger than one expression may
	// be: let the predicate parser handle it under its own limits.
	limit := p.exprErr
	if paren && p.nodes > maxExprNodes {
		limit = nil
	}
	*p = savedParser
	*p.l = savedLexer
	p.exprErr = limit
	return nil, false
}

// The parseScalar* functions implement, from loosest to tightest binding:
// OR, AND, NOT, comparisons / IS / IN / BETWEEN / LIKE, ||, + -, * / %,
// unary + -, and ::. Boolean levels are only reachable inside parentheses and
// CASE; a select item starts at ||.
func (p *Parser) parseScalarOr() (*ast.ScalarExpr, bool) {
	return p.parseScalarBinary(p.parseScalarAnd, TokenOr)
}

func (p *Parser) parseScalarAnd() (*ast.ScalarExpr, bool) {
	return p.parseScalarBinary(p.parseScalarNot, TokenAnd)
}

func (p *Parser) parseScalarNot() (*ast.ScalarExpr, bool) {
	if p.cur.Type != TokenNot {
		return p.parseScalarPredicate()
	}
	if !p.enter() {
		return nil, false
	}
	defer p.leave()
	p.next()
	operand, ok := p.parseScalarNot()
	if !ok {
		return nil, false
	}
	return p.node(ast.ScalarExpr{Kind: "not", Left: operand})
}

func (p *Parser) parseScalarPredicate() (*ast.ScalarExpr, bool) {
	left, ok := p.parseScalarConcat()
	if !ok {
		return nil, false
	}
	if op, isCmp := whereOperator(p.cur.Type); isCmp {
		p.next()
		right, ok := p.parseScalarConcat()
		if !ok {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "binary", Op: op, Left: left, Right: right})
	}
	if p.cur.Type == TokenIs {
		p.next()
		negate := p.expect(TokenNot)
		if !p.expect(TokenNull) {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "isnull", Left: left, Negate: negate})
	}

	negate := p.cur.Type == TokenNot
	if negate {
		p.next()
	}
	like := p.cur.Type == TokenIdent &&
		(strings.EqualFold(p.cur.Literal, "LIKE") || strings.EqualFold(p.cur.Literal, "ILIKE"))
	switch {
	case p.cur.Type == TokenIn:
		p.next()
		if !p.expect(TokenLParen) {
			return nil, false
		}
		list, ok := p.parseScalarArgs()
		if !ok {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "in", Left: left, Args: list, Negate: negate})
	case p.cur.Type == TokenBetween:
		p.next()
		low, ok := p.parseScalarConcat()
		if !ok || !p.expect(TokenAnd) {
			return nil, false
		}
		high, ok := p.parseScalarConcat()
		if !ok {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "between", Left: left, Args: []*ast.ScalarExpr{low, high}, Negate: negate})
	case like:
		op := strings.ToUpper(p.cur.Literal)
		p.next()
		pattern, ok := p.parseScalarConcat()
		if !ok {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "like", Op: op, Left: left, Right: pattern, Negate: negate})
	}
	return left, !negate
}

// parseScalarArgs parses "expr, ... )" after the opening parenthesis.
func (p *Parser) parseScalarArgs() ([]*ast.ScalarExpr, bool) {
	var args []*ast.ScalarExpr
	if p.expect(TokenRParen) {
		return args, true
	}
	for {
		arg, ok := p.parseScalarOr()
		if !ok {
			return nil, false
		}
		args = append(args, arg)
		if p.expect(TokenRParen) {
			return args, true
		}
		if !p.expect(TokenComma) {
			return nil, false
		}
	}
}

func (p *Parser) parseScalarConcat() (*ast.ScalarExpr, bool) {
	return p.parseScalarBinary(p.parseScalarAdditive, tokenConcat)
}

func (p *Parser) parseScalarAdditive() (*ast.ScalarExpr, bool) {
	return p.parseScalarBinary(p.parseScalarTerm, tokenPlus, tokenMinus)
}

func (p *Parser) parseScalarTerm() (*ast.ScalarExpr, bool) {
	return p.parseScalarBinary(p.parseScalarUnary, TokenStar, tokenSlash, tokenPercent)
}

// parseScalarBinary parses a left-associative chain of operand (op operand)*.
func (p *Parser) parseScalarBinary(operand func() (*ast.ScalarExpr, bool), ops ...TokenType) (*ast.ScalarExpr, bool) {
	left, ok := operand()
	for ok {
		matched := false
		for _, op := range ops {
			matched = matched || p.cur.Type == op
		}
		if !matched {
			return left, true
		}
		op := string(p.cur.Type)
		p.next()
		var right *ast.ScalarExpr
		if right, ok = operand(); ok {
			left, ok = p.node(ast.ScalarExpr{Kind: "binary", Op: op, Left: left, Right: right})
		}
	}
	return nil, false
}

func (p *Parser) parseScalarUnary() (*ast.ScalarExpr, bool) {
	if p.cur.Type != tokenPlus && p.cur.Type != tokenMinus {
		return p.parseScalarPostfix()
	}
	if !p.enter() {
		return nil, false
	}
	defer p.leave()
	op := string(p.cur.Type)
	p.next()
	operand, ok := p.parseScalarUnary()
	if !ok {
		return nil, false
	}
	return p.node(ast.ScalarExpr{Kind: "unary", Op: op, Left: operand})
}

// parseScalarPostfix parses a primary followed by any number of ::type casts.
func (p *Parser) parseScalarPostfix() (*ast.ScalarExpr, bool) {
	x, ok := p.parseScalarPrimary()
	for ok && p.cur.Type == TokenCast {
		p.next()
		x, ok = p.parseCastTarget(x)
	}
	return x, ok
}

// parseCastTarget reads a type name and wraps operand in a cast to it. Types
// the engine does not know (regclass, date, pg_catalog.*) are rejected, which
// leaves the item to the tolerant path.
func (p *Parser) parseCastTarget(operand *ast.ScalarExpr) (*ast.ScalarExpr, bool) {
	if p.cur.Type != TokenIdent {
		return nil, false
	}
	name := strings.ToLower(p.cur.Literal)
	p.next()
	second := func(word string) bool {
		if p.cur.Type == TokenIdent && strings.EqualFold(p.cur.Literal, word) {
			p.next()
			return true
		}
		return false
	}
	if name == "double" && !second("precision") {
		return nil, false
	}
	if (name == "character" || name == "char") && second("varying") {
		name = "varchar"
	}
	typ, ok := castTypes[name]
	if !ok {
		return nil, false
	}
	var args []int
	if p.cur.Type == TokenLParen {
		p.next()
		for {
			if p.cur.Type != TokenNumber {
				return nil, false
			}
			n, err := strconv.Atoi(p.cur.Literal)
			if err != nil || n < 0 {
				return nil, false
			}
			args = append(args, n)
			p.next()
			if p.expect(TokenRParen) {
				break
			}
			if !p.expect(TokenComma) || len(args) > 1 {
				return nil, false
			}
		}
	}
	if (name == "char" || name == "character") && args == nil {
		args = []int{1}
	}
	return p.node(ast.ScalarExpr{Kind: "cast", Left: operand, Type: typ, TypeArgs: args})
}

// castTypes maps a written type name to the canonical name used by casts.
var castTypes = map[string]string{
	"int": "int4", "integer": "int4", "int4": "int4",
	"bigint": "int8", "int8": "int8",
	"smallint": "int2", "int2": "int2",
	"numeric": "numeric", "decimal": "numeric",
	"real": "float4", "float4": "float4",
	"float": "float8", "float8": "float8", "double": "float8",
	"text": "text", "varchar": "varchar",
	"char": "bpchar", "character": "bpchar",
	"boolean": "bool", "bool": "bool",
}

// scalarFunctions are the built-in functions expressions may call. In the
// select list they take precedence over user functions of the same name, which
// are only callable in FROM.
var scalarFunctions = map[string]bool{
	"upper": true, "lower": true, "length": true, "char_length": true,
	"trim": true, "ltrim": true, "rtrim": true, "concat": true,
	"substring": true, "substr": true, "replace": true, "coalesce": true,
	"nullif": true, "abs": true, "round": true, "ceil": true, "ceiling": true,
	"floor": true, "mod": true, "greatest": true, "least": true, "now": true,
}

// isScalarSyntax reports whether name( starts a scalar expression.
func isScalarSyntax(name string) bool {
	lower := strings.ToLower(name)
	return lower == "cast" || scalarFunctions[lower]
}

func (p *Parser) parseScalarCase() (*ast.ScalarExpr, bool) {
	if !p.enter() {
		return nil, false
	}
	defer p.leave()
	p.next() // CASE

	x := ast.ScalarExpr{Kind: "case"}
	ok := true
	if p.cur.Type != TokenWhen {
		if x.Left, ok = p.parseScalarOr(); !ok {
			return nil, false
		}
	}
	for p.expect(TokenWhen) {
		when, ok := p.parseScalarOr()
		if !ok || !p.expect(TokenThen) {
			return nil, false
		}
		then, ok := p.parseScalarOr()
		if !ok {
			return nil, false
		}
		x.Args = append(x.Args, when, then)
	}
	if p.expect(TokenElse) {
		if x.Right, ok = p.parseScalarOr(); !ok {
			return nil, false
		}
	}
	if len(x.Args) == 0 || !p.expect(TokenEnd) {
		return nil, false
	}
	return p.node(x)
}

// parseScalarCall parses name(args) and CAST(x AS type).
func (p *Parser) parseScalarCall() (*ast.ScalarExpr, bool) {
	name := strings.ToLower(p.cur.Literal)
	if !isScalarSyntax(name) || !p.enter() {
		return nil, false
	}
	defer p.leave()
	p.next() // name
	p.next() // (
	if name == "cast" {
		operand, ok := p.parseScalarOr()
		if !ok || !p.expect(TokenAs) {
			return nil, false
		}
		x, ok := p.parseCastTarget(operand)
		if !ok || !p.expect(TokenRParen) {
			return nil, false
		}
		return x, true
	}
	args, ok := p.parseScalarArgs()
	if !ok {
		return nil, false
	}
	return p.node(ast.ScalarExpr{Kind: "func", Op: name, Args: args})
}

func (p *Parser) parseScalarPrimary() (*ast.ScalarExpr, bool) {
	switch p.cur.Type {
	case TokenNumber, TokenString, TokenTrue, TokenFalse, TokenNull:
		lit, err := p.parseLiteral()
		if err != nil {
			return nil, false
		}
		return p.node(ast.ScalarExpr{Kind: "literal", Literal: lit})
	case TokenCase:
		return p.parseScalarCase()
	case TokenReplace: // a keyword that is also a function name
		if p.peek.Type != TokenLParen {
			return nil, false
		}
		return p.parseScalarCall()
	case TokenIdent:
		name := p.cur.Literal
		if p.peek.Type == TokenLParen {
			return p.parseScalarCall()
		}
		// A reference the lexer could not read whole (t.*, t."x").
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
			return nil, false
		}
		p.next()
		if lower := strings.ToLower(name); lower == "current_timestamp" || lower == "current_date" {
			return p.node(ast.ScalarExpr{Kind: "func", Op: lower})
		}
		return p.node(ast.ScalarExpr{Kind: "column", Column: name})
	case TokenLParen:
		if !p.enter() {
			return nil, false
		}
		defer p.leave()
		p.next()
		inner, ok := p.parseScalarOr()
		if !ok || !p.expect(TokenRParen) {
			return nil, false
		}
		return inner, true
	}
	return nil, false
}

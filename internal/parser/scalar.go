package parser

import (
	"fmt"
	"strings"

	"dbf/internal/ast"
)

// Tokens emitted only while the lexer is in arithmetic mode (TokenStar doubles
// as multiplication).
const (
	tokenPlus    TokenType = "+"
	tokenMinus   TokenType = "-"
	tokenSlash   TokenType = "/"
	tokenPercent TokenType = "%"
	tokenConcat  TokenType = "||"
	tokenIllegal TokenType = "ILLEGAL"
)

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

// tryParseScalarItem tries to read a select-list item as a scalar expression
// with an optional alias. When the item is not one (a bare column, a function
// call, CASE, CAST, ::, a subquery...) the parser and lexer are restored and
// ok is false, so the item follows the tolerant legacy path. stop reports that
// no further select items follow.
func (p *Parser) tryParseScalarItem(exprIdx int) (id ast.Identifier, stop, ok bool) {
	savedParser, savedLexer := *p, *p.l
	restore := func() {
		*p = savedParser
		*p.l = savedLexer
	}

	// Rewind to the end of the previous token: the normal lexer drops a bare
	// '-', so the current token may sit past the start of the expression.
	p.l.arith = true
	p.l.seek(p.prevEnd)
	p.cur = p.l.NextToken()
	p.peek = p.l.NextToken()

	expr, ok := p.parseScalarConcat()
	if !ok || expr.Kind == "column" {
		restore()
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

	// Hand the rest of the input back to the normal lexer.
	end := p.prevEnd
	p.l.arith = false
	p.l.seek(p.cur.Pos)
	p.cur = p.l.NextToken()
	p.peek = p.l.NextToken()
	p.prevEnd = end

	if alias == "" {
		alias = fmt.Sprintf("expr%d", exprIdx)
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

// The parseScalar* functions implement, from loosest to tightest binding:
// ||, then + -, then * / %, then unary + -.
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
		right, ok = operand()
		left = &ast.ScalarExpr{Kind: "binary", Op: op, Left: left, Right: right}
	}
	return nil, false
}

func (p *Parser) parseScalarUnary() (*ast.ScalarExpr, bool) {
	if p.cur.Type != tokenPlus && p.cur.Type != tokenMinus {
		return p.parseScalarPrimary()
	}
	op := string(p.cur.Type)
	p.next()
	operand, ok := p.parseScalarUnary()
	if !ok {
		return nil, false
	}
	return &ast.ScalarExpr{Kind: "unary", Op: op, Left: operand}, true
}

func (p *Parser) parseScalarPrimary() (*ast.ScalarExpr, bool) {
	switch p.cur.Type {
	case TokenNumber, TokenString, TokenTrue, TokenFalse, TokenNull:
		lit, err := p.parseLiteral()
		if err != nil {
			return nil, false
		}
		return &ast.ScalarExpr{Kind: "literal", Literal: lit}, true
	case TokenIdent:
		name := p.cur.Literal
		// A call, or a reference the lexer could not read whole (t.*, t."x").
		if p.peek.Type == TokenLParen || strings.HasPrefix(name, ".") ||
			strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
			return nil, false
		}
		p.next()
		return &ast.ScalarExpr{Kind: "column", Column: name}, true
	case TokenLParen:
		p.next()
		inner, ok := p.parseScalarConcat()
		if !ok || !p.expect(TokenRParen) {
			return nil, false
		}
		return inner, true
	}
	return nil, false
}

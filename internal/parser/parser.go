package parser

import (
	"fmt"
	"log"
	"strings"

	"dbf/internal/ast"
)

type Parser struct {
	l    *Lexer
	cur  Token
	peek Token
	// predClause names the clause whose predicate is being parsed ("WHERE" by
	// default). HAVING leaves may reference aggregate expressions; QUALIFY
	// leaves may additionally reference window-function calls.
	predClause string
	// prevEnd is the source offset where the previously consumed token ends.
	prevEnd int
	// depth and nodes bound recursion and expression size; exprErr records a
	// limit that must fail the parse instead of backtracking.
	depth   int
	nodes   int
	exprErr error
}

func NewParser(input string) *Parser {
	l := NewLexer(input)
	p := &Parser{l: l}
	p.cur = l.NextToken()
	p.peek = l.NextToken()
	return p
}

func (p *Parser) next() {
	p.prevEnd = p.cur.End
	p.cur = p.peek
	p.peek = p.l.NextToken()
}

func (p *Parser) AtEOF() bool {
	return p.cur.Type == TokenEOF
}

// Pos returns the byte offset of the current token in the source input.
// Callers can use it to attribute each parsed statement to its exact SQL text.
func (p *Parser) Pos() int {
	return p.cur.Pos
}

func (p *Parser) ParseStatement() (ast.Statement, error) {
	if parse, ok := topLevelParsers[p.cur.Type]; ok {
		return parse(p)
	}
	return nil, p.errorf("unexpected token %s", p.cur.Type)
}

func (p *Parser) parseSelect() (ast.Statement, error) {
	// Handle both WITH and SELECT starting tokens
	if p.cur.Type != TokenWith && p.cur.Type != TokenSelect {
		return nil, p.errorf("expected WITH or SELECT, got %s", p.cur.Type)
	}

	// Parse WITH clause (CTEs)
	var ctes []ast.CTE
	if p.cur.Type == TokenWith {
		p.next()
		for {
			// Parse CTE name
			if p.cur.Type != TokenIdent {
				return nil, p.errorf("expected CTE name")
			}
			cteName := ast.Identifier{Name: p.cur.Literal}
			p.next()

			// Expect AS
			if !p.expect(TokenAs) {
				return nil, p.errorf("expected AS after CTE name")
			}

			// Expect (
			if !p.expect(TokenLParen) {
				return nil, p.errorf("expected ( after AS")
			}

			// Parse SELECT statement
			if p.cur.Type != TokenSelect {
				return nil, p.errorf("expected SELECT in CTE")
			}
			cteSelect, err := p.parseSelect()
			if err != nil {
				return nil, err
			}
			selectStmt, ok := cteSelect.(*ast.Select)
			if !ok {
				return nil, p.errorf("CTE must be a SELECT statement")
			}

			// Expect )
			if !p.expect(TokenRParen) {
				return nil, p.errorf("expected ) after CTE SELECT")
			}

			ctes = append(ctes, ast.CTE{Name: cteName, Select: selectStmt})

			// Check for more CTEs
			if p.cur.Type == TokenComma {
				p.next()
				continue
			}
			break
		}
	}

	// Now we should be at SELECT
	if p.cur.Type != TokenSelect {
		return nil, p.errorf("expected SELECT after WITH clause")
	}
	p.next()

	// Zero-argument scalar function call like SELECT version(). Aggregate calls
	// (SUM(col), etc.) are excluded so they fall through to normal column
	// parsing, which handles their arguments.
	if p.cur.Type == TokenIdent && p.peek.Type == TokenLParen && !p.isFunctionCallStart() &&
		!isScalarSyntax(p.cur.Literal) {
		name := p.cur.Literal
		p.next()
		if !p.expect(TokenLParen) {
			return nil, p.errorf("expected (")
		}
		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected )")
		}
		return &ast.SelectFunction{Name: name}, nil
	}

	first, err := p.parseSelectCore(ctes)
	if err != nil {
		return nil, err
	}

	// Set operations: SELECT ... UNION [ALL] SELECT ... (folded left to right).
	// ORDER BY / LIMIT after the last operand apply to the whole result.
	if p.cur.Type == TokenUnion {
		setop := &ast.SetOp{Selects: []*ast.Select{first}}
		for p.cur.Type == TokenUnion {
			p.next()
			all := false
			if p.cur.Type == TokenIdent && strings.EqualFold(p.cur.Literal, "ALL") {
				all = true
				p.next()
			}
			if p.cur.Type != TokenSelect {
				return nil, p.errorf("expected SELECT after UNION")
			}
			p.next() // consume SELECT
			operand, err := p.parseSelectCore(nil)
			if err != nil {
				return nil, err
			}
			setop.Selects = append(setop.Selects, operand)
			setop.All = append(setop.All, all)
		}
		ob, err := p.parseOrderByClause()
		if err != nil {
			return nil, err
		}
		setop.OrderBy = ob
		lim, off, err := p.parseLimitOffset()
		if err != nil {
			return nil, err
		}
		setop.Limit = lim
		setop.Offset = off
		return setop, nil
	}

	// Single SELECT: parse its own ORDER BY / LIMIT / OFFSET.
	ob, err := p.parseOrderByClause()
	if err != nil {
		return nil, err
	}
	first.OrderBy = ob
	lim, off, err := p.parseLimitOffset()
	if err != nil {
		return nil, err
	}
	first.Limit = lim
	first.Offset = off
	return first, nil
}

// parseSelectCore parses a SELECT body (after the SELECT keyword) through the
// QUALIFY clause: DISTINCT, the select list or *, FROM/JOIN, WHERE, GROUP BY,
// HAVING and QUALIFY. It does NOT parse ORDER BY, LIMIT/OFFSET or set operators,
// which belong to the enclosing query. ctes are attached to the returned Select.
func (p *Parser) parseSelectCore(ctes []ast.CTE) (*ast.Select, error) {
	stmt := &ast.Select{With: ctes}
	// Subqueries and derived tables recurse through here.
	if !p.enter() {
		return nil, p.exprErr
	}
	defer p.leave()

	if p.cur.Type == TokenDistinct {
		stmt.Distinct = true
		p.next()
	}

	if p.cur.Type == TokenStar {
		stmt.Star = true
		p.next()
		if err := p.parseStarModifiers(stmt); err != nil {
			return nil, err
		}
	} else {
		cols, allowMissing, err := p.parseSelectList()
		if err != nil {
			return nil, err
		}
		stmt.Columns = cols
		stmt.AllowMissing = allowMissing
	}

	if p.cur.Type != TokenFrom {
		return stmt, nil
	}

	tbl, joins, err := p.parseFromAndJoin()
	if err != nil {
		return nil, err
	}
	stmt.Table = tbl
	if len(joins) > 0 {
		stmt.Joins = joins
		stmt.Join = joins[0] // backward-compat: first join mirrored on Join
	}

	where, err := p.parseWhereClause()
	if err != nil {
		return nil, err
	}
	if where != nil {
		stmt.Where = where
	}

	grp, groupAll, err := p.parseGroupByClause()
	if err != nil {
		return nil, err
	}
	stmt.GroupBy = grp
	stmt.GroupByAll = groupAll

	having, err := p.parseHavingClause()
	if err != nil {
		return nil, err
	}
	stmt.Having = having

	qual, err := p.parseQualifyClause()
	if err != nil {
		return nil, err
	}
	stmt.Qualify = qual

	return stmt, nil
}

func (p *Parser) parseSelectList() ([]ast.Identifier, bool, error) {
	var cols []ast.Identifier
	allowMissing := false
	depth := 0
	exprIdx := 1

	for {
		id, allowDelta, stop, err := p.parseSelectItem(&depth, exprIdx)
		if err != nil {
			return nil, false, err
		}
		cols = append(cols, id)
		if allowDelta {
			allowMissing = true
		}
		exprIdx++
		if stop {
			return cols, allowMissing, nil
		}
	}
}

func trimQualifier(name string) string {
	idx := strings.LastIndex(name, ".")
	if idx == -1 {
		return name
	}
	return name[idx+1:]
}

func (p *Parser) parseCreateDatabase() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected database name")
	}
	stmt := &ast.CreateDatabase{Name: ast.Identifier{Name: p.cur.Literal}}
	p.next()

	// Parse optional WITH clause and database options
	if p.cur.Type == TokenWith {
		p.next()
		// Parse database options: OWNER, ENCODING, CONNECTION LIMIT, IS_TEMPLATE, etc.
		for p.cur.Type != TokenSemicolon && p.cur.Type != TokenEOF {
			switch p.cur.Type {
			case TokenOwner:
				p.next()
				if p.cur.Type == TokenEq {
					p.next()
				}
				// Skip owner value (ident or string)
				p.next()
			case TokenEncoding:
				p.next()
				if p.cur.Type == TokenEq {
					p.next()
				}
				// Skip encoding value
				p.next()
			case TokenConnection:
				p.next()
				if p.cur.Type == TokenLimit {
					p.next()
				}
				if p.cur.Type == TokenEq {
					p.next()
				}
				// Skip connection limit value
				p.next()
			case TokenIs:
				p.next()
				if p.cur.Type == TokenTemplate {
					p.next()
				}
				if p.cur.Type == TokenEq {
					p.next()
				}
				// Skip TRUE/FALSE or value
				if p.cur.Type == TokenTrue || p.cur.Type == TokenFalse || p.cur.Type == TokenIdent {
					p.next()
				}
			default:
				p.next()
			}
		}
	}

	return stmt, nil
}

func (p *Parser) parseCreateProcedure() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected procedure name")
	}
	stmt := &ast.CreateProcedure{Name: ast.Identifier{Name: p.cur.Literal}}
	p.next()

	// Parse parameters
	if !p.expect(TokenLParen) {
		return nil, p.errorf("expected ( after procedure name")
	}

	// Parse parameter list (name TYPE, name TYPE, ...). Tolerates an optional
	// IN/OUT/INOUT mode and a type length/precision (VARCHAR(50), NUMERIC(10,2)).
	for p.cur.Type != TokenRParen && p.cur.Type != TokenEOF {
		if up := strings.ToUpper(p.cur.Literal); up == "IN" || up == "OUT" || up == "INOUT" {
			p.next()
		}
		if p.cur.Type != TokenIdent {
			return nil, p.errorf("expected parameter name")
		}
		paramName := ast.Identifier{Name: p.cur.Literal}
		p.next()

		if p.cur.Type != TokenIdent {
			return nil, p.errorf("expected parameter type")
		}
		paramType := p.cur.Literal
		p.next()

		// Skip an optional type length/precision: VARCHAR(50), NUMERIC(10,2).
		if p.cur.Type == TokenLParen {
			depth := 1
			p.next()
			for depth > 0 && p.cur.Type != TokenEOF {
				if p.cur.Type == TokenLParen {
					depth++
				} else if p.cur.Type == TokenRParen {
					depth--
				}
				p.next()
			}
		}

		stmt.Parameters = append(stmt.Parameters, ast.Parameter{
			Name: paramName,
			Type: paramType,
		})

		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}

	if !p.expect(TokenRParen) {
		return nil, p.errorf("expected ) after parameters")
	}

	// Skip decorations between the parameter list and the body (LANGUAGE x,
	// SECURITY DEFINER, etc.), as PostgreSQL / DBeaver emit, until AS or the body.
	for p.cur.Type != TokenAs && p.cur.Type != TokenDollarString && p.cur.Type != TokenBegin && p.cur.Type != TokenEOF {
		p.next()
	}
	if p.cur.Type == TokenAs {
		p.next()
	}

	// Support two body styles:
	// 1) Inline: AS BEGIN ... END
	// 2) Dollar-quoted: AS $$ BEGIN ... END; $$
	if p.cur.Type == TokenDollarString {
		// Parse the quoted content with an inner parser
		content := p.cur.Literal
		inner := NewParser(content)

		// Expect BEGIN inside the dollar-quoted content
		if !inner.expect(TokenBegin) {
			return nil, p.errorf("expected BEGIN inside dollar-quoted procedure body")
		}
		bodyStart := inner.prevEnd
		body, err := inner.parseStatementsBlock()
		if err != nil {
			return nil, err
		}
		stmt.Body = append(stmt.Body, body...)
		stmt.BodyText = strings.TrimSpace(inner.sliceFrom(bodyStart))
		if inner.cur.Type == TokenEnd {
			inner.next()
			if inner.cur.Type == TokenSemicolon {
				inner.next()
			}
		} else if inner.cur.Type != TokenEOF {
			return nil, p.errorf("expected END inside dollar-quoted procedure body")
		}
		// consume the outer dollar string token
		p.next()
		return stmt, nil
	}

	body, bodyText, err := p.parseBeginEndBlock()
	if err != nil {
		return nil, err
	}
	stmt.Body = append(stmt.Body, body...)
	stmt.BodyText = bodyText

	return stmt, nil
}

// parseCreateFunction parses a practical subset of CREATE FUNCTION:
//
//	CREATE [OR REPLACE] FUNCTION name([p TYPE, ...])
//	    RETURNS { TABLE (col TYPE, ...) | SETOF type | type }
//	    [LANGUAGE x] [other decorations]
//	    AS $$ [BEGIN] RETURN QUERY <SELECT>; [END;] $$
//
// The SELECT is captured and run when the function is used in a FROM clause.
// General plpgsql control flow is not supported.
func (p *Parser) parseCreateFunction(replace bool) (ast.Statement, error) {
	p.next() // consume FUNCTION
	stmt := &ast.CreateFunction{Replace: replace}

	if p.cur.Type == TokenIf {
		p.next()
		if !p.expect(TokenNot) || !p.expect(TokenExists) {
			return nil, p.errorf("expected IF NOT EXISTS")
		}
		stmt.IfNotExists = true
	}

	stmt.Name = p.parseQualifiedIdent()
	if stmt.Name.Name == "" {
		return nil, p.errorf("expected function name")
	}

	if !p.expect(TokenLParen) {
		return nil, p.errorf("expected ( after function name")
	}
	for p.cur.Type != TokenRParen && p.cur.Type != TokenEOF {
		// Accept "name TYPE" or a bare "TYPE" (unnamed parameter). An optional
		// leading IN/OUT/INOUT mode is skipped.
		if up := strings.ToUpper(p.cur.Literal); up == "IN" || up == "OUT" || up == "INOUT" {
			p.next()
		}
		first := p.cur.Literal
		p.next()
		param := ast.Parameter{}
		if p.cur.Type == TokenRParen || p.cur.Type == TokenComma {
			param.Type = first // unnamed parameter: only a type was given
		} else {
			param.Name = ast.Identifier{Name: first}
			param.Type = p.cur.Literal
			p.next()
		}
		stmt.Parameters = append(stmt.Parameters, param)
		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}
	if !p.expect(TokenRParen) {
		return nil, p.errorf("expected ) after function parameters")
	}

	if p.cur.Type != TokenReturns {
		return nil, p.errorf("expected RETURNS")
	}
	p.next()
	switch {
	case p.cur.Type == TokenTable:
		p.next()
		if !p.expect(TokenLParen) {
			return nil, p.errorf("expected ( after RETURNS TABLE")
		}
		for p.cur.Type != TokenRParen && p.cur.Type != TokenEOF {
			colName := p.cur.Literal
			p.next()
			colType := p.cur.Literal
			p.next()
			stmt.Returns = append(stmt.Returns, ast.Parameter{Name: ast.Identifier{Name: colName}, Type: colType})
			if p.cur.Type == TokenComma {
				p.next()
				continue
			}
			break
		}
		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected ) after RETURNS TABLE columns")
		}
	case strings.EqualFold(p.cur.Literal, "SETOF"):
		stmt.SetOf = true
		p.next()
		stmt.ReturnsType = p.cur.Literal
		p.next()
	default:
		stmt.ReturnsType = p.cur.Literal
		p.next()
	}

	// Skip decorations between RETURNS and AS (LANGUAGE x, STABLE, VOLATILE,
	// STRICT, SECURITY DEFINER, COST n, ...) until the body marker.
	for p.cur.Type != TokenAs && p.cur.Type != TokenDollarString && p.cur.Type != TokenEOF {
		if strings.EqualFold(p.cur.Literal, "LANGUAGE") {
			p.next()
			stmt.Language = p.cur.Literal
		}
		p.next()
	}
	if p.cur.Type == TokenAs {
		p.next()
	}

	var content string
	switch p.cur.Type {
	case TokenDollarString:
		content = p.cur.Literal
		p.next()
	case TokenString:
		content = p.cur.Literal
		p.next()
	default:
		return nil, p.errorf("expected $$...$$ or '...' function body after AS")
	}

	// A trigger function (RETURNS trigger) or any body that is not a single
	// RETURN QUERY <SELECT> is parsed as a statement body (INSERT/UPDATE/...;
	// RETURN NEW; ...). Otherwise the body is the SELECT the function returns.
	if strings.EqualFold(stmt.ReturnsType, "trigger") {
		body, bodyText, err := parseFunctionStatementBody(content)
		if err != nil {
			return nil, err
		}
		stmt.Body = body
		stmt.BodyText = bodyText
		return stmt, nil
	}

	sel, selText, err := parseFunctionBody(content)
	if err != nil {
		// Fall back to a statement body (a side-effecting function whose body is
		// not a RETURN QUERY <SELECT>). Report the original SELECT error if the
		// statement body also fails to parse.
		body, bodyText, berr := parseFunctionStatementBody(content)
		if berr != nil {
			return nil, err
		}
		stmt.Body = body
		stmt.BodyText = bodyText
		return stmt, nil
	}
	stmt.Query = sel
	stmt.QueryText = selText
	return stmt, nil
}

// parseFunctionStatementBody parses a function/trigger-function body as a
// sequence of statements, tolerating a leading BEGIN and a trailing END. The
// returned text is the verbatim body (for AST-independent persistence).
func parseFunctionStatementBody(content string) ([]ast.Statement, string, error) {
	inner := NewParser(content)
	if inner.cur.Type == TokenBegin {
		inner.next()
	}
	start := inner.prevEnd
	var stmts []ast.Statement
	for inner.cur.Type != TokenEnd && inner.cur.Type != TokenEOF {
		s, err := inner.ParseStatement()
		if err != nil {
			return nil, "", err
		}
		if s != nil {
			stmts = append(stmts, s)
		}
	}
	text := strings.TrimSpace(inner.sliceFrom(start))
	return stmts, text, nil
}

// parseReturn parses a `RETURN [expression]` statement inside a routine body.
// The expression text is captured but not evaluated (see ast.Return).
func (p *Parser) parseReturn() (ast.Statement, error) {
	p.next() // consume RETURN
	start := p.prevEnd
	for p.cur.Type != TokenSemicolon && p.cur.Type != TokenEnd && p.cur.Type != TokenEOF {
		p.next()
	}
	return &ast.Return{Value: strings.TrimSpace(p.sliceFrom(start))}, nil
}

// parseFunctionBody extracts the SELECT the function returns from its body
// text, tolerating a leading BEGIN / RETURN QUERY and a trailing ; END;.
func parseFunctionBody(content string) (*ast.Select, string, error) {
	inner := NewParser(content)
	for inner.cur.Type != TokenSelect && inner.cur.Type != TokenWith && inner.cur.Type != TokenEOF {
		inner.next()
	}
	if inner.cur.Type == TokenEOF {
		return nil, "", fmt.Errorf("function body must contain a SELECT (use RETURN QUERY <select>)")
	}
	start := inner.prevEnd
	node, err := inner.parseSelect()
	if err != nil {
		return nil, "", err
	}
	sel, ok := node.(*ast.Select)
	if !ok {
		return nil, "", fmt.Errorf("function body is not a SELECT")
	}
	text := strings.TrimSpace(inner.sliceFrom(start))
	text = strings.TrimRight(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";")), ";")
	return sel, text, nil
}

func (p *Parser) parseDropFunction() (ast.Statement, error) {
	p.next() // consume FUNCTION
	ifExists, err := p.parseOptionalIfExists()
	if err != nil {
		return nil, err
	}
	name := p.parseQualifiedIdent()
	if name.Name == "" {
		return nil, p.errorf("expected function name")
	}
	// Tolerate an optional argument-type signature: DROP FUNCTION f(int, text).
	if p.cur.Type == TokenLParen {
		for p.cur.Type != TokenRParen && p.cur.Type != TokenEOF {
			p.next()
		}
		p.expect(TokenRParen)
	}
	return &ast.DropFunction{Name: name, IfExists: ifExists}, nil
}

func (p *Parser) parseCreateTrigger() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected trigger name")
	}
	stmt := &ast.CreateTrigger{Name: ast.Identifier{Name: p.cur.Literal}}
	p.next()

	// Parse timing (BEFORE/AFTER/INSTEAD OF)
	switch p.cur.Type {
	case TokenBefore:
		stmt.Timing = "BEFORE"
		p.next()
	case TokenAfter:
		stmt.Timing = "AFTER"
		p.next()
	case TokenInstead:
		p.next()
		if !p.expect(TokenOf) {
			return nil, p.errorf("expected OF after INSTEAD")
		}
		stmt.Timing = "INSTEAD OF"
	default:
		return nil, p.errorf("expected BEFORE, AFTER, or INSTEAD OF")
	}

	// Parse one or more events: INSERT [OR UPDATE [OF cols] [OR DELETE]].
	for {
		switch p.cur.Type {
		case TokenInsert:
			stmt.Events = append(stmt.Events, "INSERT")
			p.next()
		case TokenDelete:
			stmt.Events = append(stmt.Events, "DELETE")
			p.next()
		case TokenUpdate:
			stmt.Events = append(stmt.Events, "UPDATE")
			p.next()
			// Optional `UPDATE OF col, col`: the columns that fire the trigger.
			if p.cur.Type == TokenOf {
				p.next()
				for {
					id, err := p.parseIdentRequired("expected column name after UPDATE OF")
					if err != nil {
						return nil, err
					}
					stmt.UpdateColumns = append(stmt.UpdateColumns, id.Name)
					if p.cur.Type == TokenComma {
						p.next()
						continue
					}
					break
				}
			}
		default:
			return nil, p.errorf("expected INSERT, UPDATE, or DELETE")
		}
		if p.cur.Type == TokenOr {
			p.next()
			continue
		}
		break
	}
	if len(stmt.Events) > 0 {
		stmt.Event = stmt.Events[0]
	}

	// Expect ON [schema.]table
	if !p.expect(TokenOn) {
		return nil, p.errorf("expected ON")
	}
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	stmt.Table = p.parseQualifiedIdent()

	// Parse FOR EACH ROW | STATEMENT (optional, defaults to row).
	stmt.ForEachRow = true
	if p.cur.Type == TokenFor {
		p.next()
		if !p.expect(TokenEach) {
			return nil, p.errorf("expected EACH after FOR")
		}
		switch {
		case p.cur.Type == TokenRow:
			p.next()
		case p.cur.Type == TokenIdent && strings.EqualFold(p.cur.Literal, "STATEMENT"):
			stmt.ForEachRow = false
			p.next()
		default:
			return nil, p.errorf("expected ROW or STATEMENT after EACH")
		}
	}

	// Optional WHEN (condition): parsed and skipped (not evaluated). WHEN is a
	// reserved token (also used by CASE), so match the token, not a literal.
	if p.cur.Type == TokenWhen {
		p.next()
		if !p.expect(TokenLParen) {
			return nil, p.errorf("expected ( after WHEN")
		}
		depth := 1
		for depth > 0 && p.cur.Type != TokenEOF {
			if p.cur.Type == TokenLParen {
				depth++
			} else if p.cur.Type == TokenRParen {
				depth--
			}
			p.next()
		}
	}

	// Body: PostgreSQL `EXECUTE FUNCTION|PROCEDURE fn()` or native `BEGIN ... END`.
	if p.cur.Type == TokenIdent && strings.EqualFold(p.cur.Literal, "EXECUTE") {
		p.next()
		if p.cur.Type != TokenFunction && p.cur.Type != TokenProcedure {
			return nil, p.errorf("expected FUNCTION or PROCEDURE after EXECUTE")
		}
		p.next()
		if p.cur.Type != TokenIdent {
			return nil, p.errorf("expected routine name after EXECUTE FUNCTION/PROCEDURE")
		}
		stmt.ExecRoutine = p.parseQualifiedIdent()
		// Optional argument list: fn() or fn(arg, ...). Skipped.
		if p.cur.Type == TokenLParen {
			depth := 1
			p.next()
			for depth > 0 && p.cur.Type != TokenEOF {
				if p.cur.Type == TokenLParen {
					depth++
				} else if p.cur.Type == TokenRParen {
					depth--
				}
				p.next()
			}
		}
		return stmt, nil
	}

	body, bodyText, err := p.parseBeginEndBlock()
	if err != nil {
		return nil, err
	}
	stmt.Body = append(stmt.Body, body...)
	stmt.BodyText = bodyText

	return stmt, nil
}

func (p *Parser) parseDrop() (ast.Statement, error) {
	p.next()
	if parse, ok := dropParsers[p.cur.Type]; ok {
		return parse(p)
	}
	return nil, p.errorf("expected TABLE, INDEX, VIEW, SCHEMA, DATABASE, PROCEDURE, TRIGGER o JOB after DROP")
}

// DROP INDEX index_name ON [schema.]table
func (p *Parser) parseDropIndex() (ast.Statement, error) {
	p.next()
	indexName, err := p.parseIdentRequired("expected index name")
	if err != nil {
		return nil, err
	}

	if !p.expect(TokenOn) {
		return nil, p.errorf("expected ON after index name")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name after ON")
	}
	tableIdent := p.parseQualifiedIdent()

	return &ast.DropIndex{Name: indexName, Table: tableIdent}, nil
}

// DESCRIBE table | DESC table — lists the columns of a table. The table name
// may be schema-qualified; the schema lands in Table.Alias (DDL convention).
func (p *Parser) parseDescribe() (ast.Statement, error) {
	p.next() // consume DESCRIBE / DESC
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name after DESCRIBE")
	}
	table := p.parseQualifiedIdent()
	return &ast.Describe{Table: table}, nil
}

// DROP PROCEDURE procedure_name[()]
func (p *Parser) parseDropProcedure() (ast.Statement, error) {
	p.next()
	procName, err := p.parseIdentRequired("expected procedure name")
	if err != nil {
		return nil, err
	}

	// Optional parentheses for PostgreSQL-like syntax: DROP PROCEDURE name()
	if p.cur.Type == TokenLParen {
		p.next()
		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected ) after procedure name")
		}
	}

	return &ast.DropProcedure{Name: procName}, nil
}

// DROP TABLE [schema.]table
func (p *Parser) parseDropTable() (ast.Statement, error) {
	p.next()
	ifExists, err := p.parseOptionalIfExists()
	if err != nil {
		return nil, err
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	tableIdent := p.parseQualifiedIdent()

	behavior := p.parseOptionalCascadeRestrict()

	return &ast.DropTable{Table: tableIdent, IfExists: ifExists, Behavior: behavior}, nil
}

// DROP VIEW [schema.]view
func (p *Parser) parseDropView() (ast.Statement, error) {
	p.next()
	ifExists, err := p.parseOptionalIfExists()
	if err != nil {
		return nil, err
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected view name")
	}
	viewIdent := p.parseQualifiedIdent()

	behavior := p.parseOptionalCascadeRestrict()

	return &ast.DropView{Name: viewIdent, IfExists: ifExists, Behavior: behavior}, nil
}

// DROP SCHEMA [IF EXISTS] schema [CASCADE|RESTRICT]
func (p *Parser) parseDropSchema() (ast.Statement, error) {
	p.next()
	ifExists, err := p.parseOptionalIfExists()
	if err != nil {
		return nil, err
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected schema name")
	}
	schema := p.cur.Literal
	p.next()

	behavior := p.parseOptionalCascadeRestrict()

	return &ast.DropSchema{Name: schema, IfExists: ifExists, Behavior: behavior}, nil
}

// DROP DATABASE database
func (p *Parser) parseDropDatabase() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected database name")
	}
	database := p.cur.Literal
	p.next()
	return &ast.DropDatabase{Name: database}, nil
}

// DROP TRIGGER trigger_name ON table_name
func (p *Parser) parseDropTrigger() (ast.Statement, error) {
	p.next()
	triggerName, err := p.parseIdentRequired("expected trigger name")
	if err != nil {
		return nil, err
	}

	if !p.expect(TokenOn) {
		return nil, p.errorf("expected ON after trigger name")
	}
	tableName, err := p.parseIdentRequired("expected table name after ON")
	if err != nil {
		return nil, err
	}

	return &ast.DropTrigger{Name: triggerName, Table: tableName}, nil
}

// DROP JOB job_name
func (p *Parser) parseDropJob() (ast.Statement, error) {
	p.next()
	jobName, err := p.parseIdentRequired("expected job name")
	if err != nil {
		return nil, err
	}
	return &ast.DropJob{Name: jobName}, nil
}

func (p *Parser) parseCreate() (ast.Statement, error) {
	p.next()
	if p.cur.Type == TokenOr {
		p.next()
		if p.cur.Type != TokenReplace {
			return nil, p.errorf("expected REPLACE after OR")
		}
		p.next()
		switch p.cur.Type {
		case TokenView:
			return p.parseCreateView(true)
		case TokenFunction:
			return p.parseCreateFunction(true)
		default:
			return nil, p.errorf("expected VIEW or FUNCTION after CREATE OR REPLACE")
		}
	}

	// CREATE UNIQUE INDEX ...
	if p.cur.Type == TokenUnique {
		p.next()
		if p.cur.Type != TokenIndex {
			return nil, p.errorf("expected INDEX after CREATE UNIQUE")
		}
		return p.parseCreateIndexBody(true)
	}

	if parse, ok := createParsers[p.cur.Type]; ok {
		return parse(p)
	}
	return nil, p.errorf("expected TABLE, VIEW, INDEX, SCHEMA, DATABASE, PROCEDURE, TRIGGER or JOB after CREATE")
}

func (p *Parser) parseCreateView(replace bool) (ast.Statement, error) {
	p.next()
	ifNotExists := false
	if p.cur.Type == TokenIf {
		p.next()
		if p.cur.Type != TokenNot {
			return nil, p.errorf("expected NOT after IF in CREATE VIEW")
		}
		p.next()
		if p.cur.Type != TokenExists {
			return nil, p.errorf("expected EXISTS after IF NOT in CREATE VIEW")
		}
		ifNotExists = true
		p.next()
	}
	if replace && ifNotExists {
		return nil, p.errorf("CREATE OR REPLACE VIEW cannot be used with IF NOT EXISTS")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected view name")
	}
	viewName := p.parseQualifiedIdent()

	// Parse optional column list: (col1, col2, ...)
	var columnNames []string
	if p.cur.Type == TokenLParen {
		p.next() // consume (
		for p.cur.Type != TokenRParen {
			if p.cur.Type != TokenIdent {
				return nil, p.errorf("expected column name in view column list")
			}
			columnNames = append(columnNames, p.cur.Literal)
			p.next()

			if p.cur.Type == TokenComma {
				p.next()
				if p.cur.Type == TokenRParen {
					return nil, p.errorf("trailing comma in column list")
				}
			} else if p.cur.Type != TokenRParen {
				return nil, p.errorf("expected comma or ) in column list")
			}
		}
		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected ) after column list")
		}
	}

	if !p.expect(TokenAs) {
		return nil, p.errorf("expected AS after view name")
	}
	if p.cur.Type != TokenSelect {
		return nil, p.errorf("expected SELECT after AS in CREATE VIEW")
	}

	// Capture the original SELECT source text so the view can be persisted as
	// stable SQL (re-parsed on load) rather than a serialized AST.
	queryStart := p.prevEnd
	stmt, err := p.parseSelect()
	if err != nil {
		return nil, err
	}
	sel, ok := stmt.(*ast.Select)
	if !ok {
		return nil, p.errorf("expected SELECT query for CREATE VIEW")
	}
	queryText := strings.TrimSpace(p.sliceFrom(queryStart))

	return &ast.CreateView{Name: viewName, ColumnNames: columnNames, Query: sel, QueryText: queryText, Replace: replace, IfNotExists: ifNotExists}, nil
}

func (p *Parser) parseCreateIndex() (ast.Statement, error) {
	return p.parseCreateIndexBody(false)
}

// parseCreateIndexBody parses `[UNIQUE] INDEX name ON table(col [ASC|DESC], ...)`.
// The current token is INDEX. A per-column ASC/DESC direction is accepted and
// consumed (the index is maintained in ascending canonical order regardless).
func (p *Parser) parseCreateIndexBody(unique bool) (ast.Statement, error) {
	p.next() // consume INDEX
	idxName, err := p.parseIdentRequired("expected index name")
	if err != nil {
		return nil, err
	}

	if !p.expect(TokenOn) {
		return nil, p.errorf("expected ON after index name")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name after ON")
	}
	table := p.parseQualifiedIdent()

	if !p.expect(TokenLParen) {
		return nil, p.errorf("expected ( after table name")
	}

	columns := make([]ast.Identifier, 0, 2)
	for {
		if p.cur.Type != TokenIdent {
			return nil, p.errorf("expected indexed column name")
		}
		columns = append(columns, ast.Identifier{Name: p.cur.Literal})
		p.next()

		// Optional per-column sort direction (accepted for compatibility).
		if p.cur.Type == TokenAsc || p.cur.Type == TokenDesc {
			p.next()
		}

		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}

	if !p.expect(TokenRParen) {
		return nil, p.errorf("expected ) after indexed column")
	}

	return &ast.CreateIndex{Name: idxName, Table: table, Columns: columns, Unique: unique}, nil
}

// CREATE SCHEMA schema
func (p *Parser) parseCreateSchema() (ast.Statement, error) {
	p.next()
	ifNotExists := false
	if p.cur.Type == TokenIf {
		p.next()
		if p.cur.Type != TokenNot {
			return nil, p.errorf("expected NOT after IF")
		}
		p.next()
		if p.cur.Type != TokenExists {
			return nil, p.errorf("expected EXISTS after IF NOT")
		}
		p.next()
		ifNotExists = true
	}
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected schema name")
	}
	schema := p.cur.Literal
	p.next()
	return &ast.CreateSchema{Name: schema, IfNotExists: ifNotExists}, nil
}

func (p *Parser) parseCreateTable() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	tableIdent := p.parseQualifiedIdent()
	stmt := &ast.CreateTable{Table: tableIdent}
	// parseQualifiedIdent already advances past the identifier

	if !p.expect(TokenLParen) {
		return nil, p.errorf("expected (")
	}

	for {
		// Check for table-level constraints (FOREIGN KEY, PRIMARY KEY, UNIQUE,
		// CHECK, or a named CONSTRAINT ...).
		if p.isTableConstraintStart() {
			constraint, err := p.parseTableLevelConstraint()
			if err != nil {
				return nil, err
			}
			stmt.Constraints = append(stmt.Constraints, constraint)
			if p.cur.Type == TokenComma {
				p.next()
				continue
			}
			break
		}

		// Parse column definition
		colDef, err := p.parseColumnDef()
		if err != nil {
			return nil, err
		}
		stmt.Columns = append(stmt.Columns, colDef)

		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}

	if !p.expect(TokenRParen) {
		return nil, p.errorf("expected )")
	}

	return stmt, nil
}

func (p *Parser) parseTableLevelConstraint() (ast.Constraint, error) {
	// Optional CONSTRAINT <name> prefix. The name is retained for CHECK
	// constraints (used in error messages); for PK/FK/UNIQUE it is consumed.
	name := ""
	if p.cur.Type == TokenIdent && strings.EqualFold(p.cur.Literal, "CONSTRAINT") {
		p.next()
		id, err := p.parseIdentRequired("expected constraint name after CONSTRAINT")
		if err != nil {
			return nil, err
		}
		name = id.Name
	}

	switch p.cur.Type {
	case TokenIdent:
		if strings.EqualFold(p.cur.Literal, "CHECK") {
			return p.parseCheckConstraint(name)
		}
		return nil, p.errorf("unexpected constraint %q", p.cur.Literal)
	case TokenPrimary:
		p.next()
		if err := p.expectOrError(TokenKey, "expected KEY after PRIMARY"); err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenLParen, "expected ( after PRIMARY KEY"); err != nil {
			return nil, err
		}
		id, err := p.parseIdentRequired("expected column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenRParen, "expected ) after column name"); err != nil {
			return nil, err
		}
		return &ast.PrimaryKeyConstraint{ColumnName: id.Name}, nil

	case TokenForeign:
		p.next()
		if err := p.expectOrError(TokenKey, "expected KEY after FOREIGN"); err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenLParen, "expected ( after FOREIGN KEY"); err != nil {
			return nil, err
		}
		id, err := p.parseIdentRequired("expected column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenRParen, "expected ) after column name"); err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenReferences, "expected REFERENCES after FOREIGN KEY"); err != nil {
			return nil, err
		}
		refTable, err := p.parseIdentRequired("expected referenced table name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenLParen, "expected ( after table name"); err != nil {
			return nil, err
		}
		refCol, err := p.parseIdentRequired("expected referenced column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenRParen, "expected ) after referenced column"); err != nil {
			return nil, err
		}
		onDelete, onUpdate, err := p.parseReferentialActions()
		if err != nil {
			return nil, err
		}
		return &ast.ForeignKeyConstraint{
			ColumnName:      id.Name,
			ReferencedTable: refTable.Name,
			ReferencedCol:   refCol.Name,
			OnDelete:        onDelete,
			OnUpdate:        onUpdate,
		}, nil

	case TokenUnique:
		p.next()
		if err := p.expectOrError(TokenLParen, "expected ( after UNIQUE"); err != nil {
			return nil, err
		}
		id, err := p.parseIdentRequired("expected column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenRParen, "expected ) after column name"); err != nil {
			return nil, err
		}
		return &ast.UniqueConstraint{ColumnName: id.Name}, nil

	default:
		return nil, p.errorf("unexpected constraint")
	}
}

func (p *Parser) parseInsert() (ast.Statement, error) {
	p.next()
	if !p.expect(TokenInto) {
		return nil, p.errorf("expected INTO")
	}
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	tableIdent := p.parseQualifiedIdent()
	stmt := &ast.Insert{Table: tableIdent}
	// parseQualifiedIdent already advances past the identifier

	if p.cur.Type == TokenLParen {
		p.next()
		cols, err := p.parseIdentList()
		if err != nil {
			return nil, err
		}
		stmt.Columns = cols
		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected ) after columns")
		}
	}

	if !p.expect(TokenValues) {
		return nil, p.errorf("expected VALUES")
	}

	// Parse one or more parenthesized value tuples: (...), (...), ...
	for {
		if !p.expect(TokenLParen) {
			return nil, p.errorf("expected (")
		}

		var row []ast.Literal
		for {
			lit, err := p.parseLiteral()
			if err != nil {
				return nil, err
			}
			row = append(row, lit)
			if p.cur.Type == TokenComma {
				p.next()
				continue
			}
			break
		}

		if !p.expect(TokenRParen) {
			return nil, p.errorf("expected ) after values")
		}
		stmt.Rows = append(stmt.Rows, row)

		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}

	// Values mirrors the first row for backward compatibility.
	stmt.Values = stmt.Rows[0]

	return stmt, nil
}

func (p *Parser) parseIdentList() ([]ast.Identifier, error) {
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected identifier")
	}
	var ids []ast.Identifier
	for {
		if p.cur.Type != TokenIdent {
			return nil, p.errorf("expected identifier")
		}
		ids = append(ids, ast.Identifier{Name: p.cur.Literal})
		p.next()
		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}
	return ids, nil
}

func (p *Parser) parseLiteral() (ast.Literal, error) {
	switch p.cur.Type {
	case TokenString:
		lit := ast.Literal{Kind: "string", Value: p.cur.Literal}
		p.next()
		return lit, nil
	case TokenNumber:
		lit := ast.Literal{Kind: "number", Value: p.cur.Literal}
		p.next()
		return lit, nil
	case TokenNull:
		// SQL NULL literal: stored as the "null" kind so the executor can map it
		// to a Go nil cell rather than the empty string.
		p.next()
		return ast.Literal{Kind: "null", Value: ""}, nil
	case TokenTrue:
		p.next()
		return ast.Literal{Kind: "bool", Value: "true"}, nil
	case TokenFalse:
		p.next()
		return ast.Literal{Kind: "bool", Value: "false"}, nil
	case TokenIdent:
		// Allow identifiers for procedure parameters
		lit := ast.Literal{Kind: "identifier", Value: p.cur.Literal}
		p.next()
		return lit, nil
	default:
		return ast.Literal{}, p.errorf("expected literal")
	}
}

func (p *Parser) expect(tt TokenType) bool {
	if p.cur.Type != tt {
		return false
	}
	p.next()
	return true
}

func (p *Parser) errorf(format string, args ...any) error {
	return fmt.Errorf("parse error at %d: %s", p.cur.Pos, fmt.Sprintf(format, args...))
}

func (p *Parser) parseSet() (ast.Statement, error) {
	// SET variable_name = value
	// or SET variable_name TO value
	log.Printf("[parser] parseSet called, cur=%v", p.cur.Type)

	// Move past SET keyword
	p.next()

	// Expect variable name (identifier)
	if p.cur.Type != TokenIdent {
		return nil, fmt.Errorf("SET: expected variable name, got %v", p.cur.Type)
	}
	varName := p.cur.Literal
	log.Printf("[parser] parseSet variable: %s", varName)
	p.next()

	// Expect = or TO
	if p.cur.Type != TokenEq && !strings.EqualFold(p.cur.Literal, "TO") {
		return nil, fmt.Errorf("SET: expected = or TO, got %v (%s)", p.cur.Type, p.cur.Literal)
	}
	p.next()

	// Collect the value tokens until ; or EOF (commas separate list items,
	// e.g. SET search_path TO tienda, public). Values may be quoted.
	var values []string
	for p.cur.Type != TokenSemicolon && p.cur.Type != TokenEOF {
		if p.cur.Type != TokenComma {
			values = append(values, strings.Trim(p.cur.Literal, "\"'"))
		}
		p.next()
	}

	return &ast.Set{Name: varName, Values: values}, nil
}

func (p *Parser) parseCall() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected procedure name")
	}
	stmt := &ast.CallProcedure{Name: ast.Identifier{Name: p.cur.Literal}}
	p.next()

	if !p.expect(TokenLParen) {
		return nil, p.errorf("expected ( after procedure name")
	}

	// Parse arguments
	for p.cur.Type != TokenRParen && p.cur.Type != TokenEOF {
		lit, err := p.parseLiteral()
		if err != nil {
			return nil, err
		}
		stmt.Arguments = append(stmt.Arguments, lit)

		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}

	if !p.expect(TokenRParen) {
		return nil, p.errorf("expected ) after arguments")
	}

	return stmt, nil
}

func (p *Parser) parseUpdate() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	tableIdent := p.parseQualifiedIdent()
	stmt := &ast.Update{Table: tableIdent}
	// parseQualifiedIdent already advances past the identifier

	if !p.expect(TokenSet) {
		return nil, p.errorf("expected SET")
	}

	// Parse one or more comma-separated assignments: col = value, col = value ...
	for {
		col, err := p.parseIdentRequired("expected column name")
		if err != nil {
			return nil, err
		}
		if err := p.expectOrError(TokenEq, "expected ="); err != nil {
			return nil, err
		}
		lit, err := p.parseLiteral()
		if err != nil {
			return nil, err
		}
		stmt.Assignments = append(stmt.Assignments, ast.Assignment{Column: col, Value: lit})
		if p.cur.Type == TokenComma {
			p.next()
			continue
		}
		break
	}
	// Mirror the first assignment for backward compatibility.
	stmt.Column = stmt.Assignments[0].Column
	stmt.Value = stmt.Assignments[0].Value

	where, err := p.parseWhereClause()
	if err != nil {
		return nil, err
	}
	if where != nil {
		stmt.Where = where
	}

	return stmt, nil
}

func (p *Parser) parseDelete() (ast.Statement, error) {
	p.next()
	if !p.expect(TokenFrom) {
		return nil, p.errorf("expected FROM")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name")
	}
	tableIdent := p.parseQualifiedIdent()
	stmt := &ast.Delete{Table: tableIdent}
	// parseQualifiedIdent already advances past the identifier

	where, err := p.parseWhereClause()
	if err != nil {
		return nil, err
	}
	if where != nil {
		stmt.Where = where
	}

	return stmt, nil
}

// parseQualifiedIdent parsea un identificador calificado: schema.tabla o solo tabla
func (p *Parser) parseQualifiedIdent() ast.Identifier {
	var schema, name string
	if p.cur.Type == TokenIdent {
		// Handle cases where lexer returned a dotted identifier as a single token (e.g. "schema.table")
		if strings.Contains(p.cur.Literal, ".") {
			parts := strings.SplitN(p.cur.Literal, ".", 2)
			schema = parts[0]
			name = parts[1]
			p.next()
			return ast.Identifier{Name: name, Alias: schema}
		}

		if p.peek.Type == TokenDot {
			schema = p.cur.Literal
			p.next() // ident
			p.next() // dot
			if p.cur.Type == TokenIdent {
				name = p.cur.Literal
				p.next()
			}
		} else {
			name = p.cur.Literal
			p.next()
		}
	}
	return ast.Identifier{Name: name, Alias: schema}
}

// CREATE JOB job_name INTERVAL n UNIT unit [ENABLED] BEGIN ... END
func (p *Parser) parseCreateJob() (ast.Statement, error) {
	p.next()
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected job name")
	}
	jobName := ast.Identifier{Name: p.cur.Literal}
	p.next()

	if p.cur.Type != TokenInterval {
		return nil, p.errorf("expected INTERVAL after job name")
	}
	p.next()

	if p.cur.Type != TokenNumber {
		return nil, p.errorf("expected interval number")
	}
	interval := 0
	_, err := fmt.Sscanf(p.cur.Literal, "%d", &interval)
	if err != nil {
		return nil, p.errorf("invalid interval number")
	}
	p.next()

	if p.cur.Type != TokenUnit {
		return nil, p.errorf("expected UNIT after interval")
	}
	p.next()

	// Parse unit (MINUTE, HOUR, DAY as tokens or identifier)
	var unit string
	switch p.cur.Type {
	case TokenMinute:
		unit = "MINUTE"
	case TokenHour:
		unit = "HOUR"
	case TokenDay:
		unit = "DAY"
	case TokenIdent:
		unit = strings.ToUpper(p.cur.Literal)
	default:
		return nil, p.errorf("expected unit name (MINUTE, HOUR, DAY)")
	}
	p.next()

	body, bodyText, err := p.parseBeginEndBlock()
	if err != nil {
		return nil, err
	}

	return &ast.CreateJob{
		Name:     jobName,
		Interval: interval,
		Unit:     unit,
		Body:     body,
		BodyText: bodyText,
		Enabled:  true, // Jobs are enabled by default
	}, nil
}

// ALTER [TABLE|JOB] ...
func (p *Parser) parseAlter() (ast.Statement, error) {
	p.next()
	if parse, ok := alterParsers[p.cur.Type]; ok {
		return parse(p)
	}
	return nil, p.errorf("expected TABLE or JOB after ALTER")
}

// ALTER TABLE table_name action
func (p *Parser) parseAlterTable() (ast.Statement, error) {
	p.next() // consume TABLE
	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected table name after ALTER TABLE")
	}
	tableIdent := p.parseQualifiedIdent()

	// Parse action
	action, err := p.parseAlterTableAction()
	if err != nil {
		return nil, err
	}

	return &ast.AlterTable{Table: tableIdent, Action: action}, nil
}

func (p *Parser) parseAlterTableAction() (ast.AlterAction, error) {
	switch p.cur.Type {
	case TokenAdd:
		return p.parseAddColumn()
	case TokenDrop:
		return p.parseDropColumn()
	case TokenAlter:
		return p.parseAlterColumnAction()
	case TokenRename:
		return p.parseRenameColumn()
	default:
		return nil, p.errorf("expected ALTER TABLE action (ADD, DROP, ALTER, RENAME)")
	}
}

func (p *Parser) parseAddColumn() (ast.AlterAction, error) {
	p.next() // consume ADD
	if !p.expect(TokenColumn) {
		return nil, p.errorf("expected COLUMN after ADD")
	}

	// Parse column definition
	colDef, err := p.parseColumnDef()
	if err != nil {
		return nil, err
	}

	return &ast.AddColumn{Column: colDef}, nil
}

func (p *Parser) parseDropColumn() (ast.AlterAction, error) {
	p.next() // consume DROP
	if !p.expect(TokenColumn) {
		return nil, p.errorf("expected COLUMN after DROP")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected column name after DROP COLUMN")
	}
	colName := p.cur.Literal
	p.next()

	return &ast.DropColumn{ColumnName: colName}, nil
}

func (p *Parser) parseAlterColumnAction() (ast.AlterAction, error) {
	p.next() // consume ALTER
	if !p.expect(TokenColumn) {
		return nil, p.errorf("expected COLUMN after ALTER")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected column name after ALTER COLUMN")
	}
	colName := p.cur.Literal
	p.next()

	// Expect TYPE keyword
	if !p.expect(TokenDataType) {
		return nil, p.errorf("expected TYPE after column name")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected new type after TYPE")
	}
	newType := p.cur.Literal
	p.next()

	return &ast.AlterColumn{ColumnName: colName, NewType: newType}, nil
}

func (p *Parser) parseRenameColumn() (ast.AlterAction, error) {
	p.next() // consume RENAME
	if !p.expect(TokenColumn) {
		return nil, p.errorf("expected COLUMN after RENAME")
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected old column name after RENAME COLUMN")
	}
	oldName := p.cur.Literal
	p.next()

	// Optional TO keyword
	if p.cur.Type == TokenTo {
		p.next()
	}

	if p.cur.Type != TokenIdent {
		return nil, p.errorf("expected new column name")
	}
	newName := p.cur.Literal
	p.next()

	return &ast.RenameColumn{OldName: oldName, NewName: newName}, nil
}

// ALTER JOB job_name [ENABLE|DISABLE]
func (p *Parser) parseAlterJob() (ast.Statement, error) {
	p.next() // consume JOB
	jobName, err := p.parseIdentRequired("expected job name after ALTER JOB")
	if err != nil {
		return nil, err
	}

	// Parse action (ENABLE or DISABLE)
	var action string
	switch p.cur.Type {
	case TokenEnable:
		action = "ENABLE"
		p.next()
	case TokenDisable:
		action = "DISABLE"
		p.next()
	default:
		return nil, p.errorf("expected ENABLE or DISABLE after job name")
	}

	return &ast.AlterJob{Name: jobName, Action: action}, nil
}

package s3select

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// The SQL dialect is the subset of PartiQL that S3 Select accepts:
//
//	SELECT * | expr [AS alias], ... FROM S3Object[path] [[AS] alias]
//	[WHERE condition] [LIMIT n]
//
// with comparison, arithmetic, AND/OR/NOT, LIKE, BETWEEN, IN, IS [NOT]
// NULL, IS [NOT] MISSING, ||, CASE, CAST and the functions in funcs.go.

// Error is a query error with an S3 Select error code.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func parseErr(format string, args ...any) error {
	return &Error{"ParseUnexpectedToken", fmt.Sprintf(format, args...)}
}

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tQuoted // "identifier"
	tString // 'literal'
	tNumber
	tOp
)

type token struct {
	kind tokKind
	text string
	pos  int
}

func lex(src string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case unicode.IsSpace(rune(c)):
			i++
		case c == '\'':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(src) {
					return nil, &Error{"ParseInvalidString", "unterminated string literal"}
				}
				if src[j] == '\'' {
					if j+1 < len(src) && src[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(src[j])
				j++
			}
			toks = append(toks, token{tString, b.String(), i})
			i = j + 1
		case c == '"':
			j := strings.IndexByte(src[i+1:], '"')
			if j < 0 {
				return nil, parseErr("unterminated quoted identifier")
			}
			toks = append(toks, token{tQuoted, src[i+1 : i+1+j], i})
			i += j + 2
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9':
			j := i
			for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '.' || src[j] == 'e' || src[j] == 'E' ||
				(src[j] == '-' || src[j] == '+') && j > i && (src[j-1] == 'e' || src[j-1] == 'E')) {
				j++
			}
			toks = append(toks, token{tNumber, src[i:j], i})
			i = j
		case c == '_' || unicode.IsLetter(rune(c)):
			j := i
			for j < len(src) && (src[j] == '_' || unicode.IsLetter(rune(src[j])) || unicode.IsDigit(rune(src[j]))) {
				j++
			}
			toks = append(toks, token{tIdent, src[i:j], i})
			i = j
		default:
			for _, op := range []string{"<>", "!=", "<=", ">=", "||", "=", "<", ">", "+", "-", "*", "/", "%", "(", ")", ",", ".", "[", "]"} {
				if strings.HasPrefix(src[i:], op) {
					toks = append(toks, token{tOp, op, i})
					i += len(op)
					goto next
				}
			}
			return nil, parseErr("unexpected character %q at %d", c, i)
		next:
		}
	}
	return append(toks, token{tEOF, "", len(src)}), nil
}

// Query is a parsed SELECT.
type Query struct {
	Star      bool
	Items     []selectItem
	From      []pathStep // after S3Object
	Alias     string
	Where     expr
	Limit     int64 // -1 for none
	aggregate bool
}

type selectItem struct {
	e     expr
	alias string
}

type pathStep struct {
	name  string // field; empty with star or index
	quote bool
	star  bool // [*]
	index int  // [n], when name == "" && !star
}

type parser struct {
	toks []token
	i    int
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) isKw(kw string) bool {
	t := p.peek()
	return t.kind == tIdent && strings.EqualFold(t.text, kw)
}

func (p *parser) acceptKw(kw string) bool {
	if p.isKw(kw) {
		p.i++
		return true
	}
	return false
}

func (p *parser) expectKw(kw string) error {
	if !p.acceptKw(kw) {
		return parseErr("expected %s at %d, found %q", kw, p.peek().pos, p.peek().text)
	}
	return nil
}

func (p *parser) isOp(op string) bool { t := p.peek(); return t.kind == tOp && t.text == op }

func (p *parser) acceptOp(op string) bool {
	if p.isOp(op) {
		p.i++
		return true
	}
	return false
}

func (p *parser) expectOp(op string) error {
	if !p.acceptOp(op) {
		return parseErr("expected %q at %d, found %q", op, p.peek().pos, p.peek().text)
	}
	return nil
}

var reserved = map[string]bool{"select": true, "from": true, "where": true, "limit": true, "and": true, "or": true,
	"not": true, "as": true, "is": true, "null": true, "like": true, "between": true, "in": true, "case": true,
	"when": true, "then": true, "else": true, "end": true, "true": true, "false": true, "missing": true, "escape": true, "cast": true}

// Parse parses a SELECT statement.
func Parse(src string) (*Query, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	q := &Query{Limit: -1}
	if err := p.expectKw("select"); err != nil {
		return nil, err
	}
	if p.acceptOp("*") {
		q.Star = true
	} else {
		for {
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			it := selectItem{e: e}
			if p.acceptKw("as") {
				t := p.next()
				if t.kind != tIdent && t.kind != tQuoted {
					return nil, parseErr("expected an alias after AS")
				}
				it.alias = t.text
			} else if t := p.peek(); t.kind == tQuoted || t.kind == tIdent && !reserved[strings.ToLower(t.text)] {
				it.alias = p.next().text
			}
			q.Items = append(q.Items, it)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if err := p.expectKw("from"); err != nil {
		return nil, err
	}
	if t := p.next(); t.kind != tIdent || !strings.EqualFold(t.text, "s3object") {
		return nil, &Error{"InvalidTableAlias", "the FROM clause must name S3Object"}
	}
	for {
		switch {
		case p.acceptOp("["):
			if p.acceptOp("*") {
				q.From = append(q.From, pathStep{star: true})
			} else {
				t := p.next()
				n, err := strconv.Atoi(t.text)
				if t.kind != tNumber || err != nil {
					return nil, parseErr("expected an index or * in the FROM path")
				}
				q.From = append(q.From, pathStep{index: n})
			}
			if err := p.expectOp("]"); err != nil {
				return nil, err
			}
			continue
		case p.acceptOp("."):
			t := p.next()
			if t.kind != tIdent && t.kind != tQuoted {
				return nil, parseErr("expected a field name in the FROM path")
			}
			q.From = append(q.From, pathStep{name: t.text, quote: t.kind == tQuoted})
			continue
		}
		break
	}
	if p.acceptKw("as") {
		t := p.next()
		if t.kind != tIdent && t.kind != tQuoted {
			return nil, parseErr("expected an alias after AS")
		}
		q.Alias = t.text
	} else if t := p.peek(); t.kind == tIdent && !reserved[strings.ToLower(t.text)] {
		q.Alias = p.next().text
	}
	if p.acceptKw("where") {
		if q.Where, err = p.expr(); err != nil {
			return nil, err
		}
		if hasAggregate(q.Where) {
			return nil, &Error{"InvalidAggregate", "aggregate functions are not allowed in WHERE"}
		}
	}
	if p.acceptKw("limit") {
		t := p.next()
		n, err := strconv.ParseInt(t.text, 10, 64)
		if t.kind != tNumber || err != nil || n < 0 {
			return nil, parseErr("LIMIT needs a non-negative integer")
		}
		q.Limit = n
	}
	if p.peek().kind != tEOF {
		return nil, parseErr("unexpected %q at %d", p.peek().text, p.peek().pos)
	}
	aggs := 0
	for _, it := range q.Items {
		if hasAggregate(it.e) {
			aggs++
		}
	}
	if aggs > 0 && aggs != len(q.Items) {
		return nil, &Error{"InvalidAggregate", "a select list cannot mix aggregate functions and plain values"}
	}
	q.aggregate = aggs > 0
	return q, nil
}

// Expression grammar, lowest precedence first:
//
//	or      := and {OR and}
//	and     := not {AND not}
//	not     := NOT not | cmp
//	cmp     := concat [(=|<>|...) concat | [NOT] LIKE | [NOT] BETWEEN | [NOT] IN | IS [NOT] NULL|MISSING]
//	concat  := add {|| add}
//	add     := mul {(+|-) mul}
//	mul     := unary {(*|/|%) unary}
//	unary   := - unary | primary
func (p *parser) expr() (expr, error) { return p.or() }

func (p *parser) or() (expr, error) {
	l, err := p.and()
	for err == nil && p.acceptKw("or") {
		var r expr
		if r, err = p.and(); err == nil {
			l = &logicExpr{op: "or", l: l, r: r}
		}
	}
	return l, err
}

func (p *parser) and() (expr, error) {
	l, err := p.not()
	for err == nil && p.acceptKw("and") {
		var r expr
		if r, err = p.not(); err == nil {
			l = &logicExpr{op: "and", l: l, r: r}
		}
	}
	return l, err
}

func (p *parser) not() (expr, error) {
	if p.acceptKw("not") {
		e, err := p.not()
		return &notExpr{e}, err
	}
	return p.cmp()
}

func (p *parser) cmp() (expr, error) {
	l, err := p.concat()
	if err != nil {
		return nil, err
	}
	for _, op := range []string{"=", "<>", "!=", "<=", ">=", "<", ">"} {
		if p.acceptOp(op) {
			r, err := p.concat()
			if op == "!=" {
				op = "<>"
			}
			return &cmpExpr{op: op, l: l, r: r}, err
		}
	}
	if p.acceptKw("is") {
		neg := p.acceptKw("not")
		switch {
		case p.acceptKw("null"):
			return &isExpr{e: l, missing: false, neg: neg}, nil
		case p.acceptKw("missing"):
			return &isExpr{e: l, missing: true, neg: neg}, nil
		}
		return nil, parseErr("expected NULL or MISSING after IS")
	}
	neg := p.acceptKw("not")
	switch {
	case p.acceptKw("like"):
		pat, err := p.concat()
		if err != nil {
			return nil, err
		}
		var esc expr
		if p.acceptKw("escape") {
			if esc, err = p.concat(); err != nil {
				return nil, err
			}
		}
		return negate(&likeExpr{e: l, pattern: pat, escape: esc}, neg), nil
	case p.acceptKw("between"):
		lo, err := p.concat()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("and"); err != nil {
			return nil, err
		}
		hi, err := p.concat()
		if err != nil {
			return nil, err
		}
		return negate(&betweenExpr{e: l, lo: lo, hi: hi}, neg), nil
	case p.acceptKw("in"):
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		var list []expr
		for {
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			list = append(list, e)
			if !p.acceptOp(",") {
				break
			}
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return negate(&inExpr{e: l, list: list}, neg), nil
	}
	if neg {
		return nil, parseErr("expected LIKE, BETWEEN or IN after NOT")
	}
	return l, nil
}

func negate(e expr, neg bool) expr {
	if neg {
		return &notExpr{e}
	}
	return e
}

func (p *parser) concat() (expr, error) {
	l, err := p.add()
	for err == nil && p.acceptOp("||") {
		var r expr
		if r, err = p.add(); err == nil {
			l = &concatExpr{l, r}
		}
	}
	return l, err
}

func (p *parser) add() (expr, error) {
	l, err := p.mul()
	for err == nil && (p.isOp("+") || p.isOp("-")) {
		op := p.next().text
		var r expr
		if r, err = p.mul(); err == nil {
			l = &arithExpr{op: op, l: l, r: r}
		}
	}
	return l, err
}

func (p *parser) mul() (expr, error) {
	l, err := p.unary()
	for err == nil && (p.isOp("*") || p.isOp("/") || p.isOp("%")) {
		op := p.next().text
		var r expr
		if r, err = p.unary(); err == nil {
			l = &arithExpr{op: op, l: l, r: r}
		}
	}
	return l, err
}

func (p *parser) unary() (expr, error) {
	if p.acceptOp("-") {
		e, err := p.unary()
		return &arithExpr{op: "-", l: &literal{int64(0)}, r: e}, err
	}
	if p.acceptOp("+") {
		return p.unary()
	}
	return p.primary()
}

func (p *parser) primary() (expr, error) {
	t := p.peek()
	switch {
	case t.kind == tNumber:
		p.next()
		if !strings.ContainsAny(t.text, ".eE") {
			if n, err := strconv.ParseInt(t.text, 10, 64); err == nil {
				return &literal{n}, nil
			}
		}
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, parseErr("bad number %q", t.text)
		}
		return &literal{f}, nil
	case t.kind == tString:
		p.next()
		return &literal{t.text}, nil
	case p.acceptOp("("):
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		return e, p.expectOp(")")
	case p.acceptKw("null"):
		return &literal{nil}, nil
	case p.acceptKw("missing"):
		return &literal{missing{}}, nil
	case p.acceptKw("true"):
		return &literal{true}, nil
	case p.acceptKw("false"):
		return &literal{false}, nil
	case p.acceptKw("case"):
		return p.caseExpr()
	case p.acceptKw("cast"):
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("as"); err != nil {
			return nil, err
		}
		typ := p.next()
		if typ.kind != tIdent {
			return nil, parseErr("expected a type in CAST")
		}
		if !castTypes[strings.ToUpper(typ.text)] {
			return nil, &Error{"InvalidCast", "unknown type " + typ.text}
		}
		return &castExpr{e: e, typ: strings.ToUpper(typ.text)}, p.expectOp(")")
	case t.kind == tIdent && p.toks[p.i+1].kind == tOp && p.toks[p.i+1].text == "(":
		return p.call()
	case t.kind == tIdent || t.kind == tQuoted:
		return p.ref()
	}
	return nil, parseErr("unexpected %q at %d", t.text, t.pos)
}

func (p *parser) caseExpr() (expr, error) {
	c := &caseExpr{}
	if !p.isKw("when") {
		v, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.subject = v
	}
	for p.acceptKw("when") {
		w, err := p.expr()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("then"); err != nil {
			return nil, err
		}
		t, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.whens = append(c.whens, [2]expr{w, t})
	}
	if len(c.whens) == 0 {
		return nil, parseErr("CASE needs at least one WHEN")
	}
	if p.acceptKw("else") {
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.els = e
	}
	return c, p.expectKw("end")
}

func (p *parser) call() (expr, error) {
	name := strings.ToUpper(p.next().text)
	p.next() // (
	c := &callExpr{name: name}
	if name == "COUNT" && p.acceptOp("*") {
		c.star = true
		return p.closeCall(c)
	}
	if name == "SUBSTRING" {
		// SUBSTRING(s FROM start [FOR len]) or SUBSTRING(s, start[, len]).
		s, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.args = append(c.args, s)
		if p.acceptKw("from") {
			start, err := p.expr()
			if err != nil {
				return nil, err
			}
			c.args = append(c.args, start)
			if p.acceptKw("for") {
				n, err := p.expr()
				if err != nil {
					return nil, err
				}
				c.args = append(c.args, n)
			}
			return p.closeCall(c)
		}
		for p.acceptOp(",") {
			a, err := p.expr()
			if err != nil {
				return nil, err
			}
			c.args = append(c.args, a)
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		return c.validate()
	}
	if name == "TRIM" {
		// TRIM([[LEADING|TRAILING|BOTH] [chars] FROM] s)
		mode := "BOTH"
		for _, m := range []string{"LEADING", "TRAILING", "BOTH"} {
			if p.acceptKw(m) {
				mode = m
			}
		}
		c.mode = mode
		first, err := p.expr()
		if err != nil {
			return nil, err
		}
		if p.acceptKw("from") {
			s, err := p.expr()
			if err != nil {
				return nil, err
			}
			c.args = []expr{s, first}
		} else {
			c.args = []expr{first}
		}
		return p.closeCall(c)
	}
	if name == "EXTRACT" {
		part := p.next()
		if part.kind != tIdent {
			return nil, parseErr("expected a date part in EXTRACT")
		}
		if err := p.expectKw("from"); err != nil {
			return nil, err
		}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.mode = strings.ToUpper(part.text)
		c.args = []expr{e}
		return p.closeCall(c)
	}
	if name == "DATE_ADD" || name == "DATE_DIFF" {
		// The date part is a bare keyword: DATE_ADD(day, 1, ts).
		if t := p.peek(); t.kind == tIdent && datePart[strings.ToLower(t.text)] {
			p.next()
			c.args = append(c.args, &literal{v: strings.ToLower(t.text)})
			if err := p.expectOp(","); err != nil {
				return nil, err
			}
		}
	}
	if !p.isOp(")") {
		for {
			a, err := p.expr()
			if err != nil {
				return nil, err
			}
			c.args = append(c.args, a)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return c.validate()
}

var datePart = map[string]bool{"year": true, "month": true, "day": true, "hour": true, "minute": true, "second": true}

func (p *parser) closeCall(c *callExpr) (expr, error) {
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return c.validate()
}

// ref parses a column reference: name {. name | [n] | [*]}.
func (p *parser) ref() (expr, error) {
	t := p.next()
	r := &refExpr{}
	r.path = append(r.path, pathStep{name: t.text, quote: t.kind == tQuoted})
	for {
		switch {
		case p.acceptOp("."):
			if p.acceptOp("*") {
				r.path = append(r.path, pathStep{star: true})
				continue
			}
			t := p.next()
			if t.kind != tIdent && t.kind != tQuoted {
				return nil, parseErr("expected a field name after '.'")
			}
			r.path = append(r.path, pathStep{name: t.text, quote: t.kind == tQuoted})
			continue
		case p.acceptOp("["):
			t := p.next()
			switch t.kind {
			case tNumber:
				n, err := strconv.Atoi(t.text)
				if err != nil {
					return nil, parseErr("bad index %q", t.text)
				}
				r.path = append(r.path, pathStep{index: n})
			case tString:
				r.path = append(r.path, pathStep{name: t.text, quote: true})
			default:
				return nil, parseErr("expected an index")
			}
			if err := p.expectOp("]"); err != nil {
				return nil, err
			}
			continue
		}
		return r, nil
	}
}

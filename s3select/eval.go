package s3select

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Values are nil (NULL), missing{} (MISSING), string, int64, float64,
// bool, time.Time, *object and []any.

type missing struct{}

// object is a JSON object that keeps its key order.
type object struct {
	keys []string
	vals map[string]any
}

func (o *object) get(name string, fold bool) (any, bool) {
	if v, ok := o.vals[name]; ok {
		return v, true
	}
	if fold {
		for _, k := range o.keys {
			if strings.EqualFold(k, name) {
				return o.vals[k], true
			}
		}
	}
	return nil, false
}

func (o *object) set(k string, v any) {
	if o.vals == nil {
		o.vals = map[string]any{}
	}
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

// record is one input row.
type record interface {
	// column resolves the first step of a column reference.
	column(step pathStep) any
	// whole returns the record as a value, for SELECT * and bare aliases.
	whole() any
}

type expr interface {
	eval(r record, q *Query) (any, error)
}

type literal struct{ v any }

func (l *literal) eval(record, *Query) (any, error) { return l.v, nil }

type refExpr struct{ path []pathStep }

func (e *refExpr) eval(r record, q *Query) (any, error) {
	path := e.path
	if first := path[0]; !first.quote && (q.Alias != "" && strings.EqualFold(first.name, q.Alias) || strings.EqualFold(first.name, "s3object")) {
		path = path[1:]
	}
	if len(path) == 0 {
		return r.whole(), nil
	}
	v := r.column(path[0])
	for _, st := range path[1:] {
		v = step(v, st)
	}
	return v, nil
}

// step applies one path step to a value.
func step(v any, st pathStep) any {
	switch x := v.(type) {
	case *object:
		if st.star || st.name == "" {
			return missing{}
		}
		if got, ok := x.get(st.name, !st.quote); ok {
			return got
		}
	case []any:
		if st.name == "" && !st.star && st.index >= 0 && st.index < len(x) {
			return x[st.index]
		}
	}
	return missing{}
}

func isAbsent(v any) bool {
	switch v.(type) {
	case nil, missing:
		return true
	}
	return false
}

type logicExpr struct {
	op   string
	l, r expr
}

// truth converts to SQL three-valued logic: true, false or nil (unknown).
func truth(v any) (any, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case nil, missing:
		return nil, nil
	case string:
		if b, err := strconv.ParseBool(x); err == nil {
			return b, nil
		}
	}
	return nil, &Error{"EvaluatorTypeMismatch", fmt.Sprintf("%v is not a boolean", show(v))}
}

func (e *logicExpr) eval(r record, q *Query) (any, error) {
	lv, err := e.l.eval(r, q)
	if err != nil {
		return nil, err
	}
	lt, err := truth(lv)
	if err != nil {
		return nil, err
	}
	if e.op == "and" && lt == false || e.op == "or" && lt == true {
		return lt, nil
	}
	rv, err := e.r.eval(r, q)
	if err != nil {
		return nil, err
	}
	rt, err := truth(rv)
	if err != nil {
		return nil, err
	}
	if e.op == "and" {
		if rt == false {
			return false, nil
		}
		if lt == nil || rt == nil {
			return nil, nil
		}
		return true, nil
	}
	if rt == true {
		return true, nil
	}
	if lt == nil || rt == nil {
		return nil, nil
	}
	return false, nil
}

type notExpr struct{ e expr }

func (e *notExpr) eval(r record, q *Query) (any, error) {
	v, err := e.e.eval(r, q)
	if err != nil {
		return nil, err
	}
	t, err := truth(v)
	if b, ok := t.(bool); ok {
		return !b, nil
	}
	return nil, err
}

// number converts a value to int64 or float64 for arithmetic and
// comparison; strings that look like numbers count, as CSV fields are
// strings.
func number(v any) (any, bool) {
	switch x := v.(type) {
	case int64, float64:
		return x, true
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, true
		}
	}
	return nil, false
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return math.NaN()
}

// compare returns -1, 0 or 1, or ok=false when the values cannot be
// compared.
func compare(a, b any) (int, bool) {
	_, as := a.(string)
	_, bs := b.(string)
	if !(as && bs) {
		na, oka := number(a)
		nb, okb := number(b)
		if oka && okb {
			if ia, ok := na.(int64); ok {
				if ib, ok := nb.(int64); ok {
					return cmp3(ia < ib, ia > ib), true
				}
			}
			fa, fb := toFloat(na), toFloat(nb)
			return cmp3(fa < fb, fa > fb), true
		}
	}
	switch x := a.(type) {
	case string:
		if y, ok := b.(string); ok {
			return strings.Compare(x, y), true
		}
		if y, ok := b.(time.Time); ok {
			if t, err := parseTime(x); err == nil {
				return t.Compare(y), true
			}
		}
	case bool:
		if y, ok := b.(bool); ok {
			return cmp3(!x && y, x && !y), true
		}
	case time.Time:
		switch y := b.(type) {
		case time.Time:
			return x.Compare(y), true
		case string:
			if t, err := parseTime(y); err == nil {
				return x.Compare(t), true
			}
		}
	}
	return 0, false
}

func cmp3(less, more bool) int {
	switch {
	case less:
		return -1
	case more:
		return 1
	}
	return 0
}

type cmpExpr struct {
	op   string
	l, r expr
}

func (e *cmpExpr) eval(r record, q *Query) (any, error) {
	a, err := e.l.eval(r, q)
	if err != nil {
		return nil, err
	}
	b, err := e.r.eval(r, q)
	if err != nil {
		return nil, err
	}
	if isAbsent(a) || isAbsent(b) {
		return nil, nil
	}
	c, ok := compare(a, b)
	if !ok {
		if e.op == "=" {
			return false, nil
		}
		if e.op == "<>" {
			return true, nil
		}
		return nil, &Error{"EvaluatorTypeMismatch", fmt.Sprintf("cannot compare %s and %s", show(a), show(b))}
	}
	switch e.op {
	case "=":
		return c == 0, nil
	case "<>":
		return c != 0, nil
	case "<":
		return c < 0, nil
	case "<=":
		return c <= 0, nil
	case ">":
		return c > 0, nil
	}
	return c >= 0, nil
}

type isExpr struct {
	e            expr
	missing, neg bool
}

func (e *isExpr) eval(r record, q *Query) (any, error) {
	v, err := e.e.eval(r, q)
	if err != nil {
		return nil, err
	}
	var res bool
	if e.missing {
		_, res = v.(missing)
	} else {
		res = isAbsent(v)
	}
	return res != e.neg, nil
}

type betweenExpr struct{ e, lo, hi expr }

func (e *betweenExpr) eval(r record, q *Query) (any, error) {
	ge, err := (&cmpExpr{">=", e.e, e.lo}).eval(r, q)
	if err != nil {
		return nil, err
	}
	le, err := (&cmpExpr{"<=", e.e, e.hi}).eval(r, q)
	if err != nil {
		return nil, err
	}
	return (&logicExpr{"and", &literal{ge}, &literal{le}}).eval(r, q)
}

type inExpr struct {
	e    expr
	list []expr
}

func (e *inExpr) eval(r record, q *Query) (any, error) {
	v, err := e.e.eval(r, q)
	if err != nil {
		return nil, err
	}
	if isAbsent(v) {
		return nil, nil
	}
	for _, it := range e.list {
		w, err := it.eval(r, q)
		if err != nil {
			return nil, err
		}
		if c, ok := compare(v, w); ok && c == 0 {
			return true, nil
		}
	}
	return false, nil
}

type likeExpr struct{ e, pattern, escape expr }

var likeCache = struct {
	sync.Mutex
	m map[string]*regexp.Regexp
}{m: map[string]*regexp.Regexp{}}

func likeRegexp(pat string, esc rune) *regexp.Regexp {
	key := pat + "\x00" + string(esc)
	likeCache.Lock()
	defer likeCache.Unlock()
	if re, ok := likeCache.m[key]; ok {
		return re
	}
	var b strings.Builder
	b.WriteString("(?s)^")
	escaped := false
	for _, c := range pat {
		switch {
		case escaped:
			b.WriteString(regexp.QuoteMeta(string(c)))
			escaped = false
		case esc != 0 && c == esc:
			escaped = true
		case c == '%':
			b.WriteString(".*")
		case c == '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re := regexp.MustCompile(b.String())
	if len(likeCache.m) < 256 {
		likeCache.m[key] = re
	}
	return re
}

func (e *likeExpr) eval(r record, q *Query) (any, error) {
	v, err := e.e.eval(r, q)
	if err != nil {
		return nil, err
	}
	p, err := e.pattern.eval(r, q)
	if err != nil {
		return nil, err
	}
	if isAbsent(v) || isAbsent(p) {
		return nil, nil
	}
	var esc rune
	if e.escape != nil {
		ev, err := e.escape.eval(r, q)
		if err != nil {
			return nil, err
		}
		s, _ := ev.(string)
		if utf8.RuneCountInString(s) != 1 {
			return nil, &Error{"InvalidEscapeSequence", "the ESCAPE value must be one character"}
		}
		esc, _ = utf8.DecodeRuneInString(s)
	}
	return likeRegexp(text(p), esc).MatchString(text(v)), nil
}

type concatExpr struct{ l, r expr }

func (e *concatExpr) eval(r record, q *Query) (any, error) {
	a, err := e.l.eval(r, q)
	if err != nil {
		return nil, err
	}
	b, err := e.r.eval(r, q)
	if err != nil {
		return nil, err
	}
	if isAbsent(a) || isAbsent(b) {
		return nil, nil
	}
	return text(a) + text(b), nil
}

type arithExpr struct {
	op   string
	l, r expr
}

func (e *arithExpr) eval(r record, q *Query) (any, error) {
	a, err := e.l.eval(r, q)
	if err != nil {
		return nil, err
	}
	b, err := e.r.eval(r, q)
	if err != nil {
		return nil, err
	}
	if isAbsent(a) || isAbsent(b) {
		return nil, nil
	}
	na, oka := number(a)
	nb, okb := number(b)
	if !oka || !okb {
		return nil, &Error{"EvaluatorTypeMismatch", fmt.Sprintf("%s %s %s: operands must be numbers", show(a), e.op, show(b))}
	}
	return arith(e.op, na, nb)
}

func arith(op string, a, b any) (any, error) {
	ia, aInt := a.(int64)
	ib, bInt := b.(int64)
	if aInt && bInt {
		switch op {
		case "+":
			return ia + ib, nil
		case "-":
			return ia - ib, nil
		case "*":
			return ia * ib, nil
		case "/":
			if ib == 0 {
				return nil, &Error{"DivisionByZero", "division by zero"}
			}
			return ia / ib, nil
		case "%":
			if ib == 0 {
				return nil, &Error{"DivisionByZero", "division by zero"}
			}
			return ia % ib, nil
		}
	}
	fa, fb := toFloat(a), toFloat(b)
	switch op {
	case "+":
		return fa + fb, nil
	case "-":
		return fa - fb, nil
	case "*":
		return fa * fb, nil
	case "/":
		if fb == 0 {
			return nil, &Error{"DivisionByZero", "division by zero"}
		}
		return fa / fb, nil
	}
	if fb == 0 {
		return nil, &Error{"DivisionByZero", "division by zero"}
	}
	return math.Mod(fa, fb), nil
}

type caseExpr struct {
	subject expr
	whens   [][2]expr
	els     expr
}

func (e *caseExpr) eval(r record, q *Query) (any, error) {
	var subj any
	if e.subject != nil {
		v, err := e.subject.eval(r, q)
		if err != nil {
			return nil, err
		}
		subj = v
	}
	for _, w := range e.whens {
		c, err := w[0].eval(r, q)
		if err != nil {
			return nil, err
		}
		hit := false
		if e.subject != nil {
			cv, ok := compare(subj, c)
			hit = ok && cv == 0 && !isAbsent(subj)
		} else {
			t, err := truth(c)
			if err != nil {
				return nil, err
			}
			hit = t == true
		}
		if hit {
			return w[1].eval(r, q)
		}
	}
	if e.els != nil {
		return e.els.eval(r, q)
	}
	return nil, nil
}

var castTypes = map[string]bool{"INT": true, "INTEGER": true, "BIGINT": true, "FLOAT": true, "REAL": true,
	"DOUBLE": true, "DECIMAL": true, "NUMERIC": true, "STRING": true, "VARCHAR": true, "CHAR": true,
	"BOOL": true, "BOOLEAN": true, "TIMESTAMP": true}

type castExpr struct {
	e   expr
	typ string
}

func (e *castExpr) eval(r record, q *Query) (any, error) {
	v, err := e.e.eval(r, q)
	if err != nil || isAbsent(v) {
		return v, err
	}
	return cast(v, e.typ)
}

func cast(v any, typ string) (any, error) {
	fail := func() (any, error) {
		return nil, &Error{"CastFailed", fmt.Sprintf("cannot cast %s to %s", show(v), typ)}
	}
	switch typ {
	case "INT", "INTEGER", "BIGINT":
		switch x := v.(type) {
		case int64:
			return x, nil
		case float64:
			return int64(x), nil
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case string:
			s := strings.TrimSpace(x)
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, nil
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return int64(f), nil
			}
		}
		return fail()
	case "FLOAT", "REAL", "DOUBLE", "DECIMAL", "NUMERIC":
		switch x := v.(type) {
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return f, nil
			}
		}
		return fail()
	case "STRING", "VARCHAR", "CHAR":
		return text(v), nil
	case "BOOL", "BOOLEAN":
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			return x != 0, nil
		case string:
			if b, err := strconv.ParseBool(strings.TrimSpace(x)); err == nil {
				return b, nil
			}
		}
		return fail()
	case "TIMESTAMP":
		switch x := v.(type) {
		case time.Time:
			return x, nil
		case string:
			if t, err := parseTime(x); err == nil {
				return t, nil
			}
		}
		return fail()
	}
	return fail()
}

var timeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04",
	"2006-01-02", "2006-01", "2006", "2006-01-02 15:04:05"}

func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range timeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("not a timestamp: %q", s)
}

// text formats a value the way CSV output shows it.
func text(v any) string {
	switch x := v.(type) {
	case nil, missing:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	b, _ := jsonValue(v)
	return string(b)
}

func show(v any) string {
	switch v.(type) {
	case nil:
		return "NULL"
	case missing:
		return "MISSING"
	case string:
		return "'" + v.(string) + "'"
	}
	return text(v)
}

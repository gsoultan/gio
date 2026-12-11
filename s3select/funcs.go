package s3select

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

type callExpr struct {
	name string
	args []expr
	star bool   // COUNT(*)
	mode string // TRIM mode, EXTRACT part
	agg  *aggState
}

type aggState struct {
	count   int64
	sum     any // int64 or float64
	best    any // MIN, MAX
	numeric bool
}

var funcArity = map[string][2]int{ // min, max arguments
	"COUNT": {1, 1}, "SUM": {1, 1}, "AVG": {1, 1}, "MIN": {1, 1}, "MAX": {1, 1},
	"LOWER": {1, 1}, "UPPER": {1, 1}, "CHAR_LENGTH": {1, 1}, "CHARACTER_LENGTH": {1, 1},
	"SUBSTRING": {2, 3}, "TRIM": {1, 2}, "COALESCE": {1, 64}, "NULLIF": {2, 2}, "ABS": {1, 1},
	"UTCNOW": {0, 0}, "TO_TIMESTAMP": {1, 1}, "TO_STRING": {1, 2}, "DATE_ADD": {3, 3}, "DATE_DIFF": {3, 3},
	"EXTRACT": {1, 1},
}

var aggregates = map[string]bool{"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true}

func (c *callExpr) validate() (expr, error) {
	ar, ok := funcArity[c.name]
	if !ok {
		return nil, &Error{"UnsupportedFunction", "function " + c.name + " is not supported"}
	}
	if n := len(c.args); !c.star && (n < ar[0] || n > ar[1]) {
		return nil, &Error{"IncorrectSqlFunctionArgumentType", fmt.Sprintf("wrong number of arguments to %s", c.name)}
	}
	if aggregates[c.name] {
		for _, a := range c.args {
			if hasAggregate(a) {
				return nil, &Error{"InvalidAggregate", "aggregate functions cannot be nested"}
			}
		}
		c.agg = &aggState{}
	}
	return c, nil
}

// walk visits e and every expression under it.
func walk(e expr, fn func(expr)) {
	if e == nil {
		return
	}
	fn(e)
	switch x := e.(type) {
	case *logicExpr:
		walk(x.l, fn)
		walk(x.r, fn)
	case *notExpr:
		walk(x.e, fn)
	case *cmpExpr:
		walk(x.l, fn)
		walk(x.r, fn)
	case *isExpr:
		walk(x.e, fn)
	case *betweenExpr:
		walk(x.e, fn)
		walk(x.lo, fn)
		walk(x.hi, fn)
	case *inExpr:
		walk(x.e, fn)
		for _, l := range x.list {
			walk(l, fn)
		}
	case *likeExpr:
		walk(x.e, fn)
		walk(x.pattern, fn)
		walk(x.escape, fn)
	case *concatExpr:
		walk(x.l, fn)
		walk(x.r, fn)
	case *arithExpr:
		walk(x.l, fn)
		walk(x.r, fn)
	case *caseExpr:
		walk(x.subject, fn)
		for _, w := range x.whens {
			walk(w[0], fn)
			walk(w[1], fn)
		}
		walk(x.els, fn)
	case *castExpr:
		walk(x.e, fn)
	case *callExpr:
		if x.agg == nil { // an aggregate's argument is evaluated per row
			for _, a := range x.args {
				walk(a, fn)
			}
		}
	}
}

func hasAggregate(e expr) bool {
	found := false
	walk(e, func(x expr) {
		if c, ok := x.(*callExpr); ok && aggregates[c.name] {
			found = true
		}
	})
	return found
}

// accumulate feeds one record to every aggregate in e.
func accumulate(e expr, r record, q *Query) error {
	var err error
	walk(e, func(x expr) {
		c, ok := x.(*callExpr)
		if !ok || c.agg == nil || err != nil {
			return
		}
		err = c.agg.add(c, r, q)
	})
	return err
}

func (a *aggState) add(c *callExpr, r record, q *Query) error {
	if c.star {
		a.count++
		return nil
	}
	v, err := c.args[0].eval(r, q)
	if err != nil {
		return err
	}
	if isAbsent(v) {
		return nil
	}
	a.count++
	switch c.name {
	case "SUM", "AVG":
		n, ok := number(v)
		if !ok {
			return &Error{"EvaluatorTypeMismatch", fmt.Sprintf("%s(%s): not a number", c.name, show(v))}
		}
		if a.sum == nil {
			a.sum = n
		} else if a.sum, err = arith("+", a.sum, n); err != nil {
			return err
		}
	case "MIN", "MAX":
		if n, ok := number(v); ok {
			v = n
		}
		if a.best == nil {
			a.best = v
			return nil
		}
		cmp, ok := compare(v, a.best)
		if !ok {
			return &Error{"EvaluatorTypeMismatch", fmt.Sprintf("%s: cannot compare %s and %s", c.name, show(v), show(a.best))}
		}
		if c.name == "MIN" && cmp < 0 || c.name == "MAX" && cmp > 0 {
			a.best = v
		}
	}
	return nil
}

func (a *aggState) result(name string) any {
	switch name {
	case "COUNT":
		return a.count
	case "SUM":
		return a.sum
	case "AVG":
		if a.count == 0 || a.sum == nil {
			return nil
		}
		return toFloat(a.sum) / float64(a.count)
	}
	return a.best
}

func (c *callExpr) eval(r record, q *Query) (any, error) {
	if c.agg != nil {
		return c.agg.result(c.name), nil
	}
	args := make([]any, len(c.args))
	for i, a := range c.args {
		v, err := a.eval(r, q)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	switch c.name {
	case "COALESCE":
		for _, a := range args {
			if !isAbsent(a) {
				return a, nil
			}
		}
		return nil, nil
	case "NULLIF":
		if cmp, ok := compare(args[0], args[1]); ok && cmp == 0 {
			return nil, nil
		}
		return args[0], nil
	case "UTCNOW":
		return time.Now().UTC(), nil
	}
	if len(args) > 0 && isAbsent(args[0]) {
		return nil, nil
	}
	switch c.name {
	case "LOWER":
		return strings.ToLower(text(args[0])), nil
	case "UPPER":
		return strings.ToUpper(text(args[0])), nil
	case "CHAR_LENGTH", "CHARACTER_LENGTH":
		return int64(utf8.RuneCountInString(text(args[0]))), nil
	case "ABS":
		n, ok := number(args[0])
		if !ok {
			return nil, &Error{"EvaluatorTypeMismatch", "ABS needs a number"}
		}
		if i, ok := n.(int64); ok {
			if i < 0 {
				return -i, nil
			}
			return i, nil
		}
		return math.Abs(n.(float64)), nil
	case "SUBSTRING":
		runes := []rune(text(args[0]))
		start, ok := number(args[1])
		if !ok {
			return nil, &Error{"EvaluatorTypeMismatch", "SUBSTRING start must be a number"}
		}
		from := int64(toFloat(start))
		to := int64(len(runes)) + 1
		if len(args) == 3 {
			n, ok := number(args[2])
			if !ok || toFloat(n) < 0 {
				return nil, &Error{"InvalidArgument", "SUBSTRING length must be a non-negative number"}
			}
			to = from + int64(toFloat(n))
		}
		// Positions count from 1; positions before 1 are dropped.
		lo, hi := max(from, 1), min(to, int64(len(runes))+1)
		if hi <= lo {
			return "", nil
		}
		return string(runes[lo-1 : hi-1]), nil
	case "TRIM":
		s := text(args[0])
		chars := " "
		if len(args) == 2 {
			chars = text(args[1])
		}
		switch c.mode {
		case "LEADING":
			return strings.TrimLeft(s, chars), nil
		case "TRAILING":
			return strings.TrimRight(s, chars), nil
		}
		return strings.Trim(s, chars), nil
	case "TO_TIMESTAMP":
		return cast(args[0], "TIMESTAMP")
	case "TO_STRING":
		t, err := cast(args[0], "TIMESTAMP")
		if err != nil {
			return nil, err
		}
		if len(args) == 2 {
			return formatTime(t.(time.Time), text(args[1])), nil
		}
		return t.(time.Time).Format(time.RFC3339Nano), nil
	case "EXTRACT":
		t, err := cast(args[0], "TIMESTAMP")
		if err != nil {
			return nil, err
		}
		tt := t.(time.Time)
		switch c.mode {
		case "YEAR":
			return int64(tt.Year()), nil
		case "MONTH":
			return int64(tt.Month()), nil
		case "DAY":
			return int64(tt.Day()), nil
		case "HOUR":
			return int64(tt.Hour()), nil
		case "MINUTE":
			return int64(tt.Minute()), nil
		case "SECOND":
			return int64(tt.Second()), nil
		case "TIMEZONE_HOUR":
			_, off := tt.Zone()
			return int64(off / 3600), nil
		case "TIMEZONE_MINUTE":
			_, off := tt.Zone()
			return int64(off % 3600 / 60), nil
		}
		return nil, &Error{"InvalidArgument", "EXTRACT does not know " + c.mode}
	case "DATE_ADD":
		n, ok := number(args[1])
		t, err := cast(args[2], "TIMESTAMP")
		if !ok || err != nil {
			return nil, &Error{"EvaluatorTypeMismatch", "DATE_ADD(part, number, timestamp)"}
		}
		k := int(toFloat(n))
		tt := t.(time.Time)
		switch strings.ToLower(text(args[0])) {
		case "year":
			return tt.AddDate(k, 0, 0), nil
		case "month":
			return tt.AddDate(0, k, 0), nil
		case "day":
			return tt.AddDate(0, 0, k), nil
		case "hour":
			return tt.Add(time.Duration(k) * time.Hour), nil
		case "minute":
			return tt.Add(time.Duration(k) * time.Minute), nil
		case "second":
			return tt.Add(time.Duration(k) * time.Second), nil
		}
		return nil, &Error{"InvalidArgument", "DATE_ADD does not know " + text(args[0])}
	case "DATE_DIFF":
		a, err1 := cast(args[1], "TIMESTAMP")
		b, err2 := cast(args[2], "TIMESTAMP")
		if err1 != nil || err2 != nil {
			return nil, &Error{"EvaluatorTypeMismatch", "DATE_DIFF(part, timestamp, timestamp)"}
		}
		ta, tb := a.(time.Time), b.(time.Time)
		d := tb.Sub(ta)
		switch strings.ToLower(text(args[0])) {
		case "year":
			return int64(tb.Year() - ta.Year()), nil
		case "month":
			return int64((tb.Year()-ta.Year())*12 + int(tb.Month()) - int(ta.Month())), nil
		case "day":
			return int64(d / (24 * time.Hour)), nil
		case "hour":
			return int64(d / time.Hour), nil
		case "minute":
			return int64(d / time.Minute), nil
		case "second":
			return int64(d / time.Second), nil
		}
		return nil, &Error{"InvalidArgument", "DATE_DIFF does not know " + text(args[0])}
	}
	return nil, &Error{"UnsupportedFunction", "function " + c.name + " is not supported"}
}

// formatTime supports the common TO_STRING pattern letters.
func formatTime(t time.Time, pattern string) string {
	r := strings.NewReplacer("yyyy", "2006", "yy", "06", "MMMM", "January", "MMM", "Jan", "MM", "01", "M", "1",
		"dd", "02", "d", "2", "HH", "15", "hh", "03", "h", "3", "mm", "04", "m", "4", "ss", "05", "s", "5",
		"a", "PM", "XXX", "Z07:00", "X", "Z07")
	return t.Format(r.Replace(pattern))
}

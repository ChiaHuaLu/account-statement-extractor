package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Transforms
//
// In JSON a transform is either a bare string for ops that need no options:
//     "trim"
// or an object:
//     {"op": "replace", "from": "-", "to": ""}
// ---------------------------------------------------------------------------

type Transform struct {
	Op           string   `json:"op"`
	From         string   `json:"from"`
	To           string   `json:"to"`
	Value        string   `json:"value"`
	Pattern      string   `json:"pattern"`
	Group        *int     `json:"group"`
	By           *float64 `json:"by"`
	Decimals     *int     `json:"decimals"`
	Thousands    bool     `json:"thousands"`
	Start        int      `json:"start"`
	Length       int      `json:"length"`
	InputFormat  string   `json:"input_format"`
	OutputFormat string   `json:"output_format"`

	re    *regexp.Regexp
	group int
}

func (t *Transform) UnmarshalJSON(b []byte) error {
	var op string
	if err := json.Unmarshal(b, &op); err == nil {
		*t = Transform{Op: op}
		return nil
	}
	type plain Transform // same fields, no UnmarshalJSON method (avoids recursion)
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*t = Transform(p)
	return nil
}

// compile validates the options for the op and pre-compiles any regex.
func (t *Transform) compile() error {
	switch t.Op {
	case "trim", "upper", "lower", "collapse_spaces", "prefix", "suffix", "default", "substring",
		"to_number", "abs", "negate":
	case "replace":
		if t.From == "" {
			return errors.New(`"replace" needs "from"`)
		}
	case "remove":
		if t.Value == "" {
			return errors.New(`"remove" needs "value"`)
		}
	case "regex_replace", "regex_extract":
		re, err := regexp.Compile(t.Pattern)
		if err != nil {
			return fmt.Errorf("%s pattern: %w", t.Op, err)
		}
		t.re = re
		t.group = 0
		if re.NumSubexp() > 0 {
			t.group = 1
		}
		if t.Group != nil {
			t.group = *t.Group
		}
		if t.group < 0 || t.group > re.NumSubexp() {
			return fmt.Errorf("group %d does not exist in pattern", t.group)
		}
	case "pad_left":
		if t.Length <= 0 {
			return errors.New(`"pad_left" needs a positive "length"`)
		}
	case "add", "multiply":
		if t.By == nil {
			return fmt.Errorf(`%q needs "by"`, t.Op)
		}
	case "round", "format_number":
		if d := t.decimals(); d < 0 || d > 15 {
			return errors.New(`"decimals" must be between 0 and 15`)
		}
	case "date_format":
		if t.InputFormat == "" || t.OutputFormat == "" {
			return errors.New(`"date_format" needs "input_format" and "output_format"`)
		}
	case "":
		return errors.New(`missing "op"`)
	default:
		return fmt.Errorf("unknown op %q", t.Op)
	}
	return nil
}

func (t *Transform) decimals() int {
	if t.Decimals != nil {
		return *t.Decimals
	}
	return 2
}

func applyAll(s string, ts []Transform) (string, error) {
	var err error
	for i := range ts {
		if s, err = ts[i].apply(s); err != nil {
			return "", fmt.Errorf("transform %q: %w", ts[i].Op, err)
		}
	}
	return s, nil
}

func (t *Transform) apply(s string) (string, error) {
	switch t.Op {
	case "trim":
		return strings.TrimSpace(s), nil
	case "upper":
		return strings.ToUpper(s), nil
	case "lower":
		return strings.ToLower(s), nil
	case "collapse_spaces":
		return strings.Join(strings.Fields(s), " "), nil
	case "replace":
		return strings.ReplaceAll(s, t.From, t.To), nil
	case "remove":
		return strings.ReplaceAll(s, t.Value, ""), nil
	case "regex_replace":
		return t.re.ReplaceAllString(s, t.To), nil
	case "regex_extract":
		m := t.re.FindStringSubmatch(s)
		if m == nil {
			return "", fmt.Errorf("pattern did not match %q", s)
		}
		return m[t.group], nil
	case "prefix":
		return t.Value + s, nil
	case "suffix":
		return s + t.Value, nil
	case "default":
		if strings.TrimSpace(s) == "" {
			return t.Value, nil
		}
		return s, nil
	case "substring":
		r := []rune(s)
		start := t.Start
		if start < 0 {
			start += len(r)
		}
		if start < 0 {
			start = 0
		}
		if start > len(r) {
			start = len(r)
		}
		end := len(r)
		if t.Length > 0 && start+t.Length < end {
			end = start + t.Length
		}
		return string(r[start:end]), nil
	case "pad_left":
		pad := ' '
		if t.Value != "" {
			pad, _ = utf8.DecodeRuneInString(t.Value)
		}
		for utf8.RuneCountInString(s) < t.Length {
			s = string(pad) + s
		}
		return s, nil
	case "date_format":
		if strings.TrimSpace(s) == "" {
			return "", nil
		}
		d, err := time.Parse(goLayout(t.InputFormat), strings.TrimSpace(s))
		if err != nil {
			return "", fmt.Errorf("cannot parse %q using format %q", s, t.InputFormat)
		}
		return d.Format(goLayout(t.OutputFormat)), nil
	case "to_number", "abs", "negate", "add", "multiply", "round", "format_number":
		if strings.TrimSpace(s) == "" {
			return "", nil // empty stays empty so optional fields don't cause errors
		}
		f, err := parseNumber(s)
		if err != nil {
			return "", err
		}
		switch t.Op {
		case "abs":
			f = math.Abs(f)
		case "negate":
			f = -f
		case "add":
			f += *t.By
		case "multiply":
			f *= *t.By
		case "round":
			p := math.Pow(10, float64(t.decimals()))
			f = math.Round(f*p) / p
		case "format_number":
			return formatNumber(f, t.decimals(), t.Thousands), nil
		}
		return numStr(f), nil
	}
	return "", fmt.Errorf("unknown op %q", t.Op)
}

// ---------------------------------------------------------------------------
// Number helpers
// ---------------------------------------------------------------------------

// parseNumber is forgiving: it accepts "1,234.50", "$12.00", "(45.10)" and
// "45.10-" (the last two are negative).
func parseNumber(s string) (float64, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, errors.New("empty value is not a number")
	}
	neg := false
	if strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		neg = true
		t = t[1 : len(t)-1]
	}
	if strings.HasSuffix(t, "-") {
		neg = !neg
		t = strings.TrimSuffix(t, "-")
	}
	t = strings.Map(func(r rune) rune {
		switch r {
		case ',', '$', '€', '£', '¥', ' ', '\u00a0':
			return -1
		}
		return r
	}, t)
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("cannot parse %q as a number", s)
	}
	if neg {
		f = -f
	}
	return f, nil
}

// numStr is the internal canonical text form of a number (no trailing zeros,
// float noise rounded away).
func numStr(f float64) string {
	f = math.Round(f*1e9) / 1e9
	if f == 0 {
		f = 0 // turns -0 into 0
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func formatNumber(f float64, decimals int, thousands bool) string {
	s := strconv.FormatFloat(f, 'f', decimals, 64)
	if strings.HasPrefix(s, "-") && strings.Trim(s, "-0.") == "" {
		s = s[1:] // avoid "-0.00"
	}
	if !thousands {
		return s
	}
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	intPart, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i:]
	}
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	s = b.String() + frac
	if neg {
		s = "-" + s
	}
	return s
}

// ---------------------------------------------------------------------------
// Date formats. Config files use friendly tokens instead of Go's reference
// date: YYYY YY MMMM MMM MM M DD D HH mm ss   (e.g. "MM/DD/YYYY").
// ---------------------------------------------------------------------------

var layoutReplacer = strings.NewReplacer(
	"YYYY", "2006", "YY", "06",
	"MMMM", "January", "MMM", "Jan", "MM", "01", "M", "1",
	"DD", "02", "D", "2",
	"HH", "15", "mm", "04", "ss", "05",
)

func goLayout(format string) string { return layoutReplacer.Replace(format) }

// ---------------------------------------------------------------------------
// Tiny arithmetic evaluator for "computed" fields: + - * / ( ), numbers and
// field names. In dry mode (config validation) division by zero is ignored.
// ---------------------------------------------------------------------------

type exprParser struct {
	s      string
	pos    int
	lookup func(string) (float64, error)
	dry    bool
}

func evalExpr(expr string, lookup func(string) (float64, error), dry bool) (float64, error) {
	p := &exprParser{s: expr, lookup: lookup, dry: dry}
	v, err := p.expr()
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("unexpected %q in expression %q", p.s[p.pos:], expr)
	}
	return v, nil
}

func (p *exprParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *exprParser) expr() (float64, error) {
	v, err := p.term()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.s) || (p.s[p.pos] != '+' && p.s[p.pos] != '-') {
			return v, nil
		}
		op := p.s[p.pos]
		p.pos++
		r, err := p.term()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			v += r
		} else {
			v -= r
		}
	}
}

func (p *exprParser) term() (float64, error) {
	v, err := p.factor()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.s) || (p.s[p.pos] != '*' && p.s[p.pos] != '/') {
			return v, nil
		}
		op := p.s[p.pos]
		p.pos++
		r, err := p.factor()
		if err != nil {
			return 0, err
		}
		if op == '*' {
			v *= r
		} else {
			if r == 0 {
				if !p.dry {
					return 0, errors.New("division by zero")
				}
				r = 1
			}
			v /= r
		}
	}
}

func (p *exprParser) factor() (float64, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return 0, errors.New("unexpected end of expression")
	}
	c := p.s[p.pos]
	switch {
	case c == '-' || c == '+':
		p.pos++
		v, err := p.factor()
		if c == '-' {
			v = -v
		}
		return v, err
	case c == '(':
		p.pos++
		v, err := p.expr()
		if err != nil {
			return 0, err
		}
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, errors.New("missing closing parenthesis")
		}
		p.pos++
		return v, nil
	case isDigit(c) || c == '.':
		start := p.pos
		for p.pos < len(p.s) && (isDigit(p.s[p.pos]) || p.s[p.pos] == '.') {
			p.pos++
		}
		return strconv.ParseFloat(p.s[start:p.pos], 64)
	case isLetter(c):
		start := p.pos
		for p.pos < len(p.s) && (isLetter(p.s[p.pos]) || isDigit(p.s[p.pos])) {
			p.pos++
		}
		return p.lookup(p.s[start:p.pos])
	}
	return 0, fmt.Errorf("unexpected character %q in expression", string(c))
}

func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLetter(c byte) bool { return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

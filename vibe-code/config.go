package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
)

// ---------------------------------------------------------------------------
// Config types (these map 1:1 to the JSON file)
// ---------------------------------------------------------------------------

type Config struct {
	Description string   `json:"description"`
	FilePattern string   `json:"file_pattern"` // glob, case-insensitive; default "*.pdf"
	Text        TextOpts `json:"text"`
	Fields      []*Field `json:"fields"`
	Output      Output   `json:"output"`
}

type TextOpts struct {
	// Collapse all whitespace runs (including newlines) into a single space
	// before matching. Default: true.
	NormalizeWhitespace *bool `json:"normalize_whitespace"`
}

// Field describes one value to extract (or compute) from each PDF.
type Field struct {
	Name        string `json:"name"`
	Description string `json:"description"`

	// Source: "text" (default) | "filename" | "constant" | "computed"
	Source string `json:"source"`

	// text / filename sources
	Pattern string `json:"pattern"` // Go (RE2) regular expression
	Group   *int   `json:"group"`   // capture group to keep (default: 1 if the pattern has groups, else 0)
	Page    int    `json:"page"`    // 1-based page to search; 0 = all pages (text only)
	Scope   *Scope `json:"scope"`   // restrict the search to a region of the text (text only)
	Match   string `json:"match"`   // "first" (default) | "last" | "all"
	Index   int    `json:"index"`   // 1-based n-th match; overrides "match"

	// constant / computed sources
	Value string `json:"value"`
	Expr  string `json:"expr"` // arithmetic over earlier fields: + - * / ( )

	// Combining several matches into one value: first | last | join | sum | min | max | count
	Aggregate string  `json:"aggregate"`
	Separator *string `json:"separator"` // for "join" (default ", ")

	Required bool    `json:"required"`
	Default  *string `json:"default"` // used when nothing matches

	Transforms     []Transform `json:"transforms"`      // applied to each match, before aggregating
	PostTransforms []Transform `json:"post_transforms"` // applied to the final value

	re    *regexp.Regexp
	group int
}

// Scope limits matching to the text between two patterns.
type Scope struct {
	Start string `json:"start"` // text after the first match of this is searched
	End   string `json:"end"`   // search stops at the first match of this after Start

	startRe, endRe *regexp.Regexp
}

type Output struct {
	File       string   `json:"file"`
	Delimiter  *string  `json:"delimiter"`   // any string, e.g. ",", ";", "\t", ", " (default ",")
	Header     *bool    `json:"header"`      // default true
	QuoteAll   bool     `json:"quote_all"`   // quote every cell
	LineEnding string   `json:"line_ending"` // "lf" (default) | "crlf"
	BOM        bool     `json:"bom"`         // write a UTF-8 byte-order mark (helps Excel)
	OnError    string   `json:"on_error"`    // "skip" (default) | "blank" | "fail"
	Sort       *Sort    `json:"sort"`
	Columns    []Column `json:"columns"`
}

type Sort struct {
	By         string `json:"by"`          // field name
	Type       string `json:"type"`        // "string" (default) | "number" | "date"
	DateFormat string `json:"date_format"` // for type "date", e.g. "MM/DD/YYYY"
	Order      string `json:"order"`       // "asc" (default) | "desc"
}

type Column struct {
	Header      string      `json:"header"` // defaults to the field name
	Field       string      `json:"field"`
	Description string      `json:"description"`
	Transforms  []Transform `json:"transforms"` // presentation-only transforms
}

// ---------------------------------------------------------------------------
// Loading and validation
// ---------------------------------------------------------------------------

func defaultConfig() *Config {
	t := true
	return &Config{FilePattern: "*.pdf", Text: TextOpts{NormalizeWhitespace: &t}}
}

func LoadConfig(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // catch typos in option names
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &c, nil
}

func (c *Config) usesText() bool {
	for _, f := range c.Fields {
		if f.Source == "text" {
			return true
		}
	}
	return false
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c *Config) validate() error {
	if c.FilePattern == "" {
		c.FilePattern = "*.pdf"
	}
	if _, err := path.Match(c.FilePattern, "x"); err != nil {
		return fmt.Errorf("file_pattern: %w", err)
	}
	if c.Text.NormalizeWhitespace == nil {
		t := true
		c.Text.NormalizeWhitespace = &t
	}
	if len(c.Fields) == 0 {
		return errors.New("\"fields\" must contain at least one field")
	}
	known := map[string]bool{}
	for i, f := range c.Fields {
		if err := f.validate(known); err != nil {
			return fmt.Errorf("fields[%d] (%q): %w", i, f.Name, err)
		}
		known[f.Name] = true
	}
	return c.Output.validate(known)
}

func (f *Field) validate(known map[string]bool) error {
	if !identRe.MatchString(f.Name) {
		return errors.New("name must use letters, digits and underscores only, and not start with a digit")
	}
	if known[f.Name] {
		return errors.New("duplicate field name")
	}
	if f.Source == "" {
		f.Source = "text"
	}
	if f.Page < 0 || f.Index < 0 {
		return errors.New("page and index must not be negative")
	}

	switch f.Source {
	case "text", "filename":
		if f.Pattern == "" {
			if f.Source == "text" {
				return errors.New("\"pattern\" is required for source \"text\"")
			}
		} else {
			re, err := regexp.Compile(f.Pattern)
			if err != nil {
				return fmt.Errorf("pattern: %w", err)
			}
			f.re = re
			f.group = 0
			if re.NumSubexp() > 0 {
				f.group = 1
			}
			if f.Group != nil {
				f.group = *f.Group
			}
			if f.group < 0 || f.group > re.NumSubexp() {
				return fmt.Errorf("group %d does not exist (pattern has %d capture group(s))", f.group, re.NumSubexp())
			}
		}
		if f.Source == "filename" && (f.Page != 0 || f.Scope != nil) {
			return errors.New("\"page\" and \"scope\" only apply to source \"text\"")
		}
		if f.Scope != nil {
			var err error
			if f.Scope.Start != "" {
				if f.Scope.startRe, err = regexp.Compile(f.Scope.Start); err != nil {
					return fmt.Errorf("scope.start: %w", err)
				}
			}
			if f.Scope.End != "" {
				if f.Scope.endRe, err = regexp.Compile(f.Scope.End); err != nil {
					return fmt.Errorf("scope.end: %w", err)
				}
			}
		}
	case "constant":
		// nothing to check
	case "computed":
		if f.Expr == "" {
			return errors.New("\"expr\" is required for source \"computed\"")
		}
		lookup := func(name string) (float64, error) {
			if known[name] {
				return 1, nil
			}
			return 0, fmt.Errorf("unknown field %q (fields can only use fields defined before them)", name)
		}
		if _, err := evalExpr(f.Expr, lookup, true); err != nil {
			return fmt.Errorf("expr: %w", err)
		}
	default:
		return fmt.Errorf("unknown source %q (use text, filename, constant or computed)", f.Source)
	}

	switch f.Match {
	case "":
		f.Match = "first"
	case "first", "last", "all":
	default:
		return fmt.Errorf("unknown match %q (use first, last or all)", f.Match)
	}
	if f.Aggregate == "" {
		if f.Match == "all" {
			f.Aggregate = "join"
		} else {
			f.Aggregate = "first"
		}
	}
	switch f.Aggregate {
	case "first", "last", "join", "sum", "min", "max", "count":
	default:
		return fmt.Errorf("unknown aggregate %q", f.Aggregate)
	}

	for i := range f.Transforms {
		if err := f.Transforms[i].compile(); err != nil {
			return fmt.Errorf("transforms[%d]: %w", i, err)
		}
	}
	for i := range f.PostTransforms {
		if err := f.PostTransforms[i].compile(); err != nil {
			return fmt.Errorf("post_transforms[%d]: %w", i, err)
		}
	}
	return nil
}

func (o *Output) validate(known map[string]bool) error {
	if o.File == "" {
		o.File = "statements_summary.csv"
	}
	if o.Delimiter != nil && *o.Delimiter == "" {
		return errors.New("output.delimiter must not be empty")
	}
	switch o.LineEnding {
	case "", "lf", "crlf":
	default:
		return fmt.Errorf("output.line_ending: unknown value %q (use lf or crlf)", o.LineEnding)
	}
	if o.OnError == "" {
		o.OnError = "skip"
	}
	switch o.OnError {
	case "skip", "blank", "fail":
	default:
		return fmt.Errorf("output.on_error: unknown value %q (use skip, blank or fail)", o.OnError)
	}
	if len(o.Columns) == 0 {
		return errors.New("output.columns must contain at least one column")
	}
	for i := range o.Columns {
		col := &o.Columns[i]
		if !known[col.Field] {
			return fmt.Errorf("output.columns[%d]: unknown field %q", i, col.Field)
		}
		if col.Header == "" {
			col.Header = col.Field
		}
		for j := range col.Transforms {
			if err := col.Transforms[j].compile(); err != nil {
				return fmt.Errorf("output.columns[%d].transforms[%d]: %w", i, j, err)
			}
		}
	}
	if s := o.Sort; s != nil {
		if !known[s.By] {
			return fmt.Errorf("output.sort.by: unknown field %q", s.By)
		}
		if s.Type == "" {
			s.Type = "string"
		}
		switch s.Type {
		case "string", "number", "date":
		default:
			return fmt.Errorf("output.sort.type: unknown value %q", s.Type)
		}
		if s.Type == "date" && s.DateFormat == "" {
			return errors.New("output.sort.date_format is required when type is \"date\"")
		}
		if s.Order == "" {
			s.Order = "asc"
		}
		if s.Order != "asc" && s.Order != "desc" {
			return fmt.Errorf("output.sort.order: unknown value %q", s.Order)
		}
	}
	return nil
}

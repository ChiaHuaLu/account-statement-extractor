// stream-summary: a config-driven PDF-to-CSV extractor.
//
// Usage:
//
//	go run . [flags] <directory> [output.csv]
//
// The directory holds the PDFs plus a JSON config (default: <directory>/extract.json)
// describing which fields to extract, how to transform them, and what the CSV
// should look like. See extract.json for a worked example.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
)

// Row is the result of processing one PDF.
type Row struct {
	File  string
	Vals  map[string]string // every field's final value
	Cells []string          // output cells, in column order
	Errs  []error
}

func main() {
	configPath := flag.String("config", "", "path to the JSON config (default: <directory>/extract.json)")
	outPath := flag.String("out", "", "output CSV path (overrides output.file in the config)")
	dump := flag.Bool("dump-text", false, "print the text extracted from each PDF and exit (useful for writing patterns)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] <directory> [output.csv]\n\nFlags:\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 || flag.NArg() > 2 {
		flag.Usage()
		os.Exit(2)
	}
	dir := flag.Arg(0)
	if flag.NArg() == 2 && *outPath == "" {
		*outPath = flag.Arg(1)
	}

	cfgFile := *configPath
	if cfgFile == "" {
		cfgFile = filepath.Join(dir, "extract.json")
	}
	cfg, err := LoadConfig(cfgFile)
	if err != nil {
		if *dump && errors.Is(err, os.ErrNotExist) {
			cfg = defaultConfig() // dumping text before a config exists is fine
		} else {
			fatal(err)
		}
	}

	files, err := listFiles(dir, cfg.FilePattern)
	if err != nil {
		fatal(err)
	}
	if len(files) == 0 {
		fatal(fmt.Errorf("no files matching %q in %s", cfg.FilePattern, dir))
	}

	if *dump {
		dumpText(files, *cfg.Text.NormalizeWhitespace)
		return
	}

	var rows []*Row
	for _, f := range files {
		row := processFile(f, cfg)
		if len(row.Errs) > 0 {
			for _, e := range row.Errs {
				fmt.Fprintf(os.Stderr, "%s: %v\n", row.File, e)
			}
			switch cfg.Output.OnError {
			case "fail":
				fatal(errors.New(`stopping because output.on_error is "fail"`))
			case "skip":
				fmt.Fprintf(os.Stderr, "  -> skipping %s\n", row.File)
				continue
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		fatal(errors.New("no rows to write"))
	}

	sortRows(rows, cfg.Output.Sort)

	out := cfg.Output.File
	if *outPath != "" {
		out = *outPath
	}
	if err := writeCSV(out, &cfg.Output, rows); err != nil {
		fatal(err)
	}
	fmt.Printf("Wrote %d row(s) to %s\n", len(rows), out)
}

// ---------------------------------------------------------------------------
// Files and PDF text
// ---------------------------------------------------------------------------

func listFiles(dir, pattern string) ([]string, error) {
	entries, err := os.ReadDir(dir) // sorted by file name
	if err != nil {
		return nil, err
	}
	pat := strings.ToLower(pattern)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ok, err := path.Match(pat, strings.ToLower(e.Name()))
		if err != nil {
			return nil, fmt.Errorf("bad file_pattern %q: %w", pattern, err)
		}
		if ok {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// extractPages returns the text of each page.
func extractPages(file string, normalize bool) (pages []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("PDF parser crashed: %v", r)
		}
	}()
	f, r, err := pdf.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			pages = append(pages, "")
			continue
		}
		txt, err := p.GetPlainText(nil)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", i, err)
		}
		if normalize {
			txt = strings.Join(strings.Fields(txt), " ")
		}
		pages = append(pages, txt)
	}
	return pages, nil
}

func dumpText(files []string, normalize bool) {
	for _, f := range files {
		fmt.Printf("===== %s =====\n", filepath.Base(f))
		pages, err := extractPages(f, normalize)
		if err != nil {
			fmt.Printf("ERROR: %v\n", err)
			continue
		}
		for i, p := range pages {
			fmt.Printf("--- page %d ---\n%s\n", i+1, p)
		}
	}
}

// ---------------------------------------------------------------------------
// Per-file pipeline
// ---------------------------------------------------------------------------

func processFile(fullPath string, cfg *Config) *Row {
	row := &Row{File: filepath.Base(fullPath), Vals: map[string]string{}}

	var pages []string
	var textErr error
	if cfg.usesText() {
		pages, textErr = extractPages(fullPath, *cfg.Text.NormalizeWhitespace)
		if textErr != nil {
			row.Errs = append(row.Errs, fmt.Errorf("reading PDF text: %w", textErr))
		}
	}

	failed := map[string]bool{}
	for _, f := range cfg.Fields {
		if f.Source == "text" && textErr != nil {
			failed[f.Name] = true // already reported
			row.Vals[f.Name] = ""
			continue
		}
		v, err := f.extract(row.File, pages, row.Vals)
		if err != nil {
			row.Errs = append(row.Errs, fmt.Errorf("field %q: %w", f.Name, err))
			failed[f.Name] = true
			v = ""
		}
		row.Vals[f.Name] = v
	}

	for _, col := range cfg.Output.Columns {
		if failed[col.Field] {
			row.Cells = append(row.Cells, "")
			continue
		}
		v, err := applyAll(row.Vals[col.Field], col.Transforms)
		if err != nil {
			row.Errs = append(row.Errs, fmt.Errorf("column %q: %w", col.Header, err))
			v = ""
		}
		row.Cells = append(row.Cells, v)
	}
	return row
}

// extract produces the field's final value for one PDF.
func (f *Field) extract(fileName string, pages []string, vals map[string]string) (string, error) {
	var raw []string

	switch f.Source {
	case "constant":
		raw = []string{f.Value}
	case "computed":
		lookup := func(name string) (float64, error) {
			s, ok := vals[name]
			if !ok {
				return 0, fmt.Errorf("unknown field %q", name)
			}
			n, err := parseNumber(s)
			if err != nil {
				return 0, fmt.Errorf("field %q: %w", name, err)
			}
			return n, nil
		}
		n, err := evalExpr(f.Expr, lookup, false)
		if err != nil {
			return "", err
		}
		raw = []string{numStr(n)}
	case "filename":
		if f.re == nil {
			raw = []string{fileName}
		} else {
			raw = f.find(fileName)
		}
	case "text":
		text, err := f.selectText(pages)
		if err != nil {
			return "", err
		}
		raw = f.find(text)
	}

	if len(raw) == 0 {
		switch {
		case f.Match == "all" && (f.Aggregate == "sum" || f.Aggregate == "count"):
			// no matches is a legitimate 0 for these; fall through to aggregate
		case f.Default != nil:
			return applyAll(*f.Default, f.PostTransforms)
		case f.Required:
			return "", errors.New("no match found")
		default:
			return "", nil
		}
	}

	for i := range raw {
		v, err := applyAll(raw[i], f.Transforms)
		if err != nil {
			return "", err
		}
		raw[i] = v
	}

	sep := ", "
	if f.Separator != nil {
		sep = *f.Separator
	}
	v, err := aggregate(f.Aggregate, sep, raw)
	if err != nil {
		return "", err
	}
	return applyAll(v, f.PostTransforms)
}

func (f *Field) selectText(pages []string) (string, error) {
	var text string
	if f.Page > 0 {
		if f.Page > len(pages) {
			return "", fmt.Errorf("page %d requested but the PDF has %d page(s)", f.Page, len(pages))
		}
		text = pages[f.Page-1]
	} else {
		text = strings.Join(pages, "\n")
	}
	if f.Scope != nil {
		var ok bool
		if text, ok = f.Scope.cut(text); !ok {
			return "", nil
		}
	}
	return text, nil
}

// cut returns the text after Start and before End. ok is false if Start is set but not found.
func (s *Scope) cut(text string) (string, bool) {
	if s.startRe != nil {
		loc := s.startRe.FindStringIndex(text)
		if loc == nil {
			return "", false
		}
		text = text[loc[1]:]
	}
	if s.endRe != nil {
		if loc := s.endRe.FindStringIndex(text); loc != nil {
			text = text[:loc[0]]
		}
	}
	return text, true
}

// find returns the selected capture group of the selected match(es).
func (f *Field) find(text string) []string {
	all := f.re.FindAllStringSubmatch(text, -1)
	if len(all) == 0 {
		return nil
	}
	switch {
	case f.Index > 0:
		if f.Index > len(all) {
			return nil
		}
		return []string{all[f.Index-1][f.group]}
	case f.Match == "all":
		out := make([]string, len(all))
		for i, m := range all {
			out[i] = m[f.group]
		}
		return out
	case f.Match == "last":
		return []string{all[len(all)-1][f.group]}
	}
	return []string{all[0][f.group]}
}

func aggregate(kind, sep string, vals []string) (string, error) {
	switch kind {
	case "first":
		return vals[0], nil
	case "last":
		return vals[len(vals)-1], nil
	case "join":
		return strings.Join(vals, sep), nil
	case "count":
		return strconv.Itoa(len(vals)), nil
	case "sum", "min", "max":
		var nums []float64
		for _, s := range vals {
			if strings.TrimSpace(s) == "" {
				continue
			}
			n, err := parseNumber(s)
			if err != nil {
				return "", err
			}
			nums = append(nums, n)
		}
		if len(nums) == 0 {
			if kind == "sum" {
				return "0", nil
			}
			return "", nil
		}
		acc := nums[0]
		for _, n := range nums[1:] {
			switch kind {
			case "sum":
				acc += n
			case "min":
				acc = math.Min(acc, n)
			case "max":
				acc = math.Max(acc, n)
			}
		}
		return numStr(acc), nil
	}
	return "", fmt.Errorf("unknown aggregate %q", kind)
}

// ---------------------------------------------------------------------------
// Sorting and CSV output
// ---------------------------------------------------------------------------

func sortRows(rows []*Row, s *Sort) {
	if s == nil {
		return
	}
	layout := goLayout(s.DateFormat)
	key := func(v string) float64 { // unparseable values sort first
		switch s.Type {
		case "number":
			if n, err := parseNumber(v); err == nil {
				return n
			}
		case "date":
			if t, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
				return float64(t.Unix())
			}
		}
		return -math.MaxFloat64
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].Vals[s.By], rows[j].Vals[s.By]
		var c int
		if s.Type == "string" {
			c = strings.Compare(a, b)
		} else {
			ka, kb := key(a), key(b)
			switch {
			case ka < kb:
				c = -1
			case ka > kb:
				c = 1
			}
		}
		if s.Order == "desc" {
			return c > 0
		}
		return c < 0
	})
}

func writeCSV(file string, o *Output, rows []*Row) error {
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)

	delim := ","
	if o.Delimiter != nil {
		delim = *o.Delimiter
	}
	nl := "\n"
	if o.LineEnding == "crlf" {
		nl = "\r\n"
	}
	writeRow := func(cells []string) {
		for i, c := range cells {
			if i > 0 {
				w.WriteString(delim)
			}
			w.WriteString(quoteCell(c, delim, o.QuoteAll))
		}
		w.WriteString(nl)
	}

	if o.BOM {
		w.WriteString("\ufeff")
	}
	if o.Header == nil || *o.Header {
		headers := make([]string, len(o.Columns))
		for i, c := range o.Columns {
			headers[i] = c.Header
			fmt.Println("Header:", c.Header)
		}
		writeRow(headers)
	}
	for _, r := range rows {
		writeRow(r.Cells)
	}

	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func quoteCell(s, delim string, all bool) string {
	sep := delim
	if t := strings.TrimSpace(delim); t != "" {
		sep = t // for ", " only the comma matters
	}
	if all || strings.ContainsAny(s, "\"\r\n") || strings.Contains(s, sep) {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ERROR:", err)
	os.Exit(1)
}

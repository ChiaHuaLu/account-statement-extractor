// stream-summary: reads Stream Financial monthly statement PDFs in a directory
// and writes one summary CSV with a row per statement.
//
// Usage:
//
//	go run . <directory> [output.csv]
//
// If output.csv is omitted, "statements_summary.csv" is created in the current
// working directory (where the program is run from).
package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
)

// Statement holds the key fields from one PDF.
type Statement struct {
	FileName         string
	StatementDate    string
	CurrentDue       float64
	BeginningBalance float64
	Payment          float64
	Interest         float64
	Principal        float64
	EndingBalance    float64
	parsedDate       time.Time
}

const num = `(-?[\d,]+\.\d{2})`

var (
	reStatementDate = regexp.MustCompile(`Statement\s*Date:\s*(\d{2}/\d{2}/\d{4})`)
	reCurrentDue    = regexp.MustCompile(`Total\s*Current\s*Due:\s*` + num)
	reBeginning     = regexp.MustCompile(`Beginning\s*Balance\s*` + num)
	reEnding        = regexp.MustCompile(`Ending\s*Balance\s*` + num)
	// Transaction row: "<date> <amount> Payment <principal> <interest> <balance>"
	// "Total Payment Due" is not matched because it is not preceded by an amount
	// and not followed by two amounts.
	rePayment = regexp.MustCompile(num + `\s*Payment\s*` + num + `\s*` + num)
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <directory> [output.csv]\n", filepath.Base(os.Args[0]))
		os.Exit(1)
	}
	dir := os.Args[1]
	outPath := "statements_summary.csv" // relative path = current working directory
	if len(os.Args) >= 3 {
		outPath = os.Args[2]
	}

	files, err := filepath.Glob(filepath.Join(dir, "*.pdf"))
	if err != nil {
		fatal(err)
	}
	// Also pick up upper-case extensions.
	more, _ := filepath.Glob(filepath.Join(dir, "*.PDF"))
	files = append(files, more...)
	if len(files) == 0 {
		fatal(fmt.Errorf("no PDF files found in %q", dir))
	}

	var statements []Statement
	for _, f := range files {
		st, err := parseStatement(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: skipping %s: %v\n", filepath.Base(f), err)
			continue
		}
		statements = append(statements, st)
	}
	if len(statements) == 0 {
		fatal(fmt.Errorf("no statements could be parsed"))
	}

	// Chronological order.
	sort.Slice(statements, func(i, j int) bool {
		if statements[i].parsedDate.Equal(statements[j].parsedDate) {
			return statements[i].FileName < statements[j].FileName
		}
		return statements[i].parsedDate.Before(statements[j].parsedDate)
	})

	if err := writeCSV(outPath, statements); err != nil {
		fatal(err)
	}
	fmt.Printf("Wrote %d row(s) to %s\n", len(statements), outPath)
}

func parseStatement(path string) (Statement, error) {
	text, err := extractText(path)
	if err != nil {
		return Statement{}, err
	}

	st := Statement{FileName: filepath.Base(path)}

	m := reStatementDate.FindStringSubmatch(text)
	if m == nil {
		return st, fmt.Errorf("Statement Date not found")
	}
	st.StatementDate = m[1]
	st.parsedDate, _ = time.Parse("01/02/2006", m[1])

	if st.CurrentDue, err = findAmount(reCurrentDue, text, "Total Current Due"); err != nil {
		return st, err
	}
	if st.BeginningBalance, err = findAmount(reBeginning, text, "Beginning Balance"); err != nil {
		return st, err
	}
	if st.EndingBalance, err = findAmount(reEnding, text, "Ending Balance"); err != nil {
		return st, err
	}

	// Sum all payment rows in the period (normally just one). Absolute values.
	for _, pm := range rePayment.FindAllStringSubmatch(text, -1) {
		amt, _ := parseAmount(pm[1])
		principal, _ := parseAmount(pm[2])
		interest, _ := parseAmount(pm[3])
		st.Payment += abs(amt)
		st.Principal += abs(principal)
		st.Interest += abs(interest)
	}
	return st, nil
}

func extractText(path string) (string, error) {
	f, r, err := pdf.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	reader, err := r.GetPlainText()
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func findAmount(re *regexp.Regexp, text, label string) (float64, error) {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0, fmt.Errorf("%s not found", label)
	}
	return parseAmount(m[1])
}

func parseAmount(s string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64)
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func writeCSV(path string, rows []Statement) error {
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()

	w := csv.NewWriter(out)
	defer w.Flush()

	header := []string{"File Name", "Statement Date", "Current Due", "Beginning Balance",
		"Payment Amount", "Interest", "Principal", "Ending Balance"}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, s := range rows {
		rec := []string{
			s.FileName,
			s.StatementDate,
			fmt.Sprintf("$%.2f", s.CurrentDue),
			fmt.Sprintf("$%.2f", s.BeginningBalance),
			fmt.Sprintf("$%.2f", s.Payment),
			fmt.Sprintf("$%.2f", s.Interest),
			fmt.Sprintf("$%.2f", s.Principal),
			fmt.Sprintf("$%.2f", s.EndingBalance),
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	return w.Error()
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ERROR:", err)
	os.Exit(1)
}

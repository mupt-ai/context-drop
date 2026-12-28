package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// tableWriter prints rows in columns as wide as their widest cell. Nothing is printed until flush. At a
// terminal the headings are dim and each status has a mark.
type tableWriter struct {
	out     io.Writer
	columns []string
	rows    *[][]string
}

// newTable starts a table with a row of column names, or with none.
func newTable(out io.Writer, columns ...string) tableWriter {
	return tableWriter{out: out, columns: columns, rows: new([][]string)}
}

func (t tableWriter) row(cells ...string) {
	for i := range cells {
		plain(&cells[i])
	}
	*t.rows = append(*t.rows, cells)
}

func (t tableWriter) flush() error {
	p := paintFor(t.out)
	if !p {
		w := tabwriter.NewWriter(t.out, 0, 4, 2, ' ', 0)
		if len(t.columns) > 0 {
			fmt.Fprintln(w, strings.Join(t.columns, "\t"))
		}
		for _, r := range *t.rows {
			fmt.Fprintln(w, strings.Join(r, "\t"))
		}
		return w.Flush()
	}
	var rows [][]string
	if len(t.columns) > 0 {
		head := make([]string, len(t.columns))
		for i, c := range t.columns {
			head[i] = p.heading(c)
		}
		rows = append(rows, head)
	}
	for _, r := range *t.rows {
		cells := append([]string(nil), r...)
		for i := range cells {
			switch {
			case i < len(t.columns) && t.columns[i] == "STATUS":
				cells[i] = p.status(cells[i])
			case cells[i] == "-":
				cells[i] = p.dim("-")
			}
		}
		rows = append(rows, cells)
	}
	var widths []int
	for _, r := range rows {
		for i, cell := range r {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], visibleWidth(cell))
		}
	}
	var b strings.Builder
	for _, r := range rows {
		for i, cell := range r {
			if i < len(r)-1 {
				cell = padRight(cell, widths[i]) + "  "
			}
			b.WriteString(cell)
		}
		b.WriteString("\n")
	}
	_, err := io.WriteString(t.out, b.String())
	return err
}

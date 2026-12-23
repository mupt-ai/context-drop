package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// tableWriter prints rows in columns as wide as their widest cell. Nothing is printed until flush.
type tableWriter struct{ w *tabwriter.Writer }

// newTable starts a table with a row of column names, or with none.
func newTable(out io.Writer, columns ...string) tableWriter {
	t := tableWriter{tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)}
	if len(columns) > 0 {
		t.row(columns...)
	}
	return t
}

func (t tableWriter) row(cells ...string) { fmt.Fprintln(t.w, strings.Join(cells, "\t")) }

func (t tableWriter) flush() error { return t.w.Flush() }

package shell

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	dbengine "github.com/wilfex81/DB_Engine"
)

// formatValue is how one value looks in a table
func formatValue(v dbengine.Value, null string) string {
	if v.IsNull() {
		return null
	}
	switch v.Type() {
	case dbengine.Float:
		s := strconv.FormatFloat(v.Float(), 'g', -1, 64)
		if !strings.ContainsAny(s, ".eEIN") {
			s += ".0" // so that 3.0 is not mistaken for the interger 3
		}
		return s
	case dbengine.Text:
		return escapeText(v.Text())
	}
	return v.String()
}

// escapeText keeps a value on one line
func escapeText(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s)
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func pad(s string, width int, right bool) string {
	gap := width - runeLen(s)
	if gap <= 0 {
		return s
	}
	if right {
		return strings.Repeat(" ", gap) + s
	}
	return s + strings.Repeat(" ", gap)
}

// renderTable draws a result like psql does: a header, a rule, the rows and
// a count. Numbers are right aligned and everything else is left aligned.
func renderTable(cols []dbengine.Column, rows [][]dbengine.Value, null string) string {
	numeric := make([]bool, len(cols))
	widths := make([]int, len(cols))
	for i, c := range cols {
		numeric[i] = c.Type == dbengine.Int || c.Type == dbengine.Float
		widths[i] = runeLen(c.Name)
	}
	cells := make([][]string, len(rows))
	for r, row := range rows {
		cells[r] = make([]string, len(row))
		for c, v := range row {
			s := formatValue(v, null)
			cells[r][c] = s
			if n := runeLen(s); n > widths[c] {
				widths[c] = n
			}
		}
	}

	var b strings.Builder
	line := func(vals []string) {
		var l strings.Builder
		for i, s := range vals {
			if i > 0 {
				l.WriteString(" | ")
			}
			l.WriteString(pad(s, widths[i], numeric[i]))
		}
		b.WriteString(strings.TrimRight(" "+l.String(), " ") + "\n")
	}

	names := make([]string, len(cols))
	rules := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
		rules[i] = strings.Repeat("-", widths[i]+2)
	}
	line(names)
	b.WriteString(strings.Join(rules, "+") + "\n")
	for _, row := range cells {
		line(row)
	}
	if len(rows) == 1 {
		b.WriteString("(1 row)\n")
	} else {
		fmt.Fprintf(&b, "(%d rows)\n", len(rows))
	}
	return b.String()
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%.3f ms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%.3f s", d.Seconds())
}

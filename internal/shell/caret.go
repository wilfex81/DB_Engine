package shell

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	dbengine "github.com/wilfex81/DB_Engine"
	"github.com/wilfex81/DB_Engine/internal/sql"
)

// position finds the place in the SQL text that an error is about, if it has one.
func position(err error) (sql.Pos, string, bool) {
	var se *dbengine.SyntaxError
	var be *dbengine.BindError
	var re *dbengine.RuntimeError
	switch {
	case errors.As(err, &se):
		return se.Pos, se.Msg, true
	case errors.As(err, &be):
		return be.Pos, be.Msg, true
	case errors.As(err, &re):
		return re.Pos, re.Msg, true
	}
	return sql.Pos{}, "", false
}

// formatError shows an error and, when it has a position, the line of src it
// points at with a caret under the column.
func formatError(src string, err error) string {
	pos, msg, ok := position(err)
	if !ok {
		return "error: " + err.Error()
	}
	lines := strings.Split(src, "\n")
	if pos.Line < 1 || pos.Line > len(lines) {
		return "error: " + msg
	}

	// a tab counts as one character in a position, so it is shown as one space
	runes := []rune(strings.ReplaceAll(strings.TrimRight(lines[pos.Line-1], "\r"), "\t", " "))
	col := pos.Col - 1

	// a long line is cut to a window of 100 characters around the column
	start, end := 0, len(runes)
	prefix, suffix := "", ""
	if len(runes) > 100 {
		start = max(0, col-40)
		end = min(len(runes), start+100)
		start = min(start, end)
		if start > 0 {
			prefix = "..."
		}
		if end < len(runes) {
			suffix = "..."
		}
	}
	shown := prefix + string(runes[start:end]) + suffix
	caret := max(0, len([]rune(prefix))+col-start)

	w := len(strconv.Itoa(pos.Line))
	return fmt.Sprintf("error: %s\n %*d | %s\n %s | %s^", msg, w, pos.Line, shown, strings.Repeat(" ", w), strings.Repeat(" ", caret))
}

package output

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/charmbracelet/lipgloss"
)

var (
	headerStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#A78BFA")).Bold(true)
	keyStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#9CA3AF"))
	emptyStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("#6B7280")).Italic(true)
)

func Print(w io.Writer, format string, data any) error {
	if raw, ok := data.(json.RawMessage); ok && len(raw) > 0 {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		data = v
	}
	if format == "json" {
		return printJSON(w, data)
	}
	return printTable(w, data)
}

func printJSON(w io.Writer, data any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(data)
}

func printTable(w io.Writer, data any) error {
	if data == nil {
		_, err := fmt.Fprintln(w, emptyStyle.Render("null"))
		return err
	}

	switch v := data.(type) {
	case map[string]any:
		return printMap(w, v)
	case []any:
		return printSlice(w, v)
	default:
		return printJSON(w, data)
	}
}

func printMap(w io.Writer, m map[string]any) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	keys := sortedKeys(m)
	for _, k := range keys {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", keyStyle.Render(k), formatCell(m[k])); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func printSlice(w io.Writer, items []any) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, emptyStyle.Render("(empty)"))
		return err
	}

	rows := make([]map[string]any, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return printJSON(w, items)
		}
		rows = append(rows, m)
	}

	cols := preferredColumns(rows)
	if len(cols) == 0 {
		return printJSON(w, items)
	}

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	headers := make([]string, len(cols))
	for i, c := range cols {
		headers[i] = headerStyle.Render(c)
	}
	if _, err := fmt.Fprintln(tw, strings.Join(headers, "\t")); err != nil {
		return err
	}
	for _, m := range rows {
		cells := make([]string, len(cols))
		for i, col := range cols {
			cells[i] = formatCell(m[col])
		}
		if _, err := fmt.Fprintln(tw, strings.Join(cells, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func preferredColumns(rows []map[string]any) []string {
	preferred := []string{"name", "slug", "status", "email", "region", "createdAt", "updatedAt"}
	var cols []string
	for _, key := range preferred {
		for _, row := range rows {
			if _, ok := row[key]; ok {
				cols = append(cols, key)
				break
			}
		}
	}
	if len(cols) > 0 {
		return cols
	}
	const maxColumns = 6
	keys := sortedKeys(rows[0])
	return keys[:min(len(keys), maxColumns)]
}

func formatCell(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%g", t)
	case bool:
		return fmt.Sprintf("%t", t)
	case map[string]any, []any:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		s := string(b)
		if len(s) > 48 {
			return s[:45] + "..."
		}
		return s
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Ptr && rv.IsNil() {
			return ""
		}
		return fmt.Sprint(v)
	}
}

func sortedKeys(m map[string]any) []string {
	preferred := []string{"name", "slug", "email", "status", "region", "createdAt", "updatedAt"}
	var keys []string
	for _, key := range preferred {
		if _, ok := m[key]; ok {
			keys = append(keys, key)
		}
	}
	start := len(keys)
	for key := range m {
		if key != "_id" && key != "id" && key != "__v" && !slices.Contains(preferred, key) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys[start:])
	return keys
}

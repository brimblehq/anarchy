package output

import (
	"errors"
	"io"
	"slices"
	"testing"
)

func TestTableColumns(t *testing.T) {
	row := map[string]any{"_id": 1, "id": 2, "__v": 3, "g": 4, "b": 5, "f": 6, "d": 7, "e": 8, "c": 9, "a": 10}
	if got := preferredColumns([]map[string]any{row}); !slices.Equal(got, []string{"a", "b", "c", "d", "e", "f"}) {
		t.Fatalf("fallback columns = %v", got)
	}
	rows := []map[string]any{{"email": "foo"}, {"status": "ready", "name": "demo"}}
	if got := preferredColumns(rows); !slices.Equal(got, []string{"name", "status", "email"}) {
		t.Fatalf("preferred columns = %v", got)
	}
}

func TestTableWriteError(t *testing.T) {
	reader, writer := io.Pipe()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	row := map[string]any{"name": "example"}
	for _, data := range []any{nil, []any{}, row, []any{row}} {
		if err := Print(writer, "table", data); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("printing %T returned %v", data, err)
		}
	}
}

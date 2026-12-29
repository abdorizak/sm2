package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrintLastLines(t *testing.T) {
	long := strings.Repeat("x", 3<<20) // longer than any line buffer
	cases := []struct {
		name, content string
		n             int
		want          string
	}{
		{"fewer lines than n", "a\nb\n", 5, "a\nb\n"},
		{"last two", "a\nb\nc\n", 2, "b\nc\n"},
		{"no trailing newline", "a\nb\nc", 2, "b\nc\n"},
		{"all", "a\nb\n", 0, "a\nb\n"},
		{"empty", "", 3, ""},
		{"blank lines", "a\n\n\n", 2, "\n\n"},
		{"after a huge line", "first\n" + long + "\nlast\n", 1, "last\n"},
		{"huge line itself", "first\n" + long + "\nlast\n", 2, long + "\nlast\n"},
	}
	for _, c := range cases {
		path := filepath.Join(t.TempDir(), "log")
		if err := os.WriteFile(path, []byte(c.content), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := printLastLines(&out, f, c.n); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if out.String() != c.want {
			t.Errorf("%s: got %d bytes, want %d", c.name, out.Len(), len(c.want))
		}
		if pos, _ := f.Seek(0, io.SeekCurrent); pos != int64(len(c.content)) {
			t.Errorf("%s: offset %d after printing, want end of file %d", c.name, pos, len(c.content))
		}
		f.Close()
	}
}

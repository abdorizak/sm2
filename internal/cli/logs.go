package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/abdorizak/sm2/internal/paths"
)

func newLogsCmd() *cobra.Command {
	var (
		follow bool
		stderr bool
		lines  int
	)

	cmd := &cobra.Command{
		Use:   "logs <name>",
		Short: "Show logs for an application",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := paths.StdoutLog(args[0])
			if stderr {
				path = paths.StderrLog(args[0])
			}

			f, err := os.Open(path)
			if err != nil {
				if os.IsNotExist(err) {
					return fmt.Errorf("no logs for %q yet", args[0])
				}
				return err
			}
			defer f.Close()

			if err := printLastLines(os.Stdout, f, lines); err != nil {
				return err
			}
			if !follow {
				return nil
			}
			return tail(f)
		},
	}

	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "stream new log lines as they arrive")
	cmd.Flags().BoolVar(&stderr, "stderr", false, "show the stderr log instead of stdout")
	cmd.Flags().IntVarP(&lines, "lines", "n", 50, "number of trailing lines to show")
	return cmd
}

// printLastLines writes up to n trailing lines of f to w and leaves the offset
// at the end of what it printed. Only the tail of the file is read, so a large
// log costs no more than a small one, and lines may be of any length.
// n <= 0 prints the whole file.
func printLastLines(w io.Writer, f *os.File, n int) error {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	var start int64
	if n > 0 {
		if start, err = tailOffset(f, size, n); err != nil {
			return err
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(w, io.LimitReader(f, size-start)); err != nil {
		return err
	}
	// Finish an unterminated last line so the shell prompt starts cleanly.
	if size > start {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, size-1); err == nil && last[0] != '\n' {
			_, err = io.WriteString(w, "\n")
			return err
		}
	}
	return nil
}

// tailOffset returns the offset at which the last n lines of the first size
// bytes of f begin, scanning backwards in blocks.
func tailOffset(f io.ReaderAt, size int64, n int) (int64, error) {
	const block = 64 * 1024
	buf := make([]byte, block)
	found := 0
	for end := size; end > 0; {
		start := end - block
		if start < 0 {
			start = 0
		}
		b := buf[:end-start]
		if _, err := f.ReadAt(b, start); err != nil && err != io.EOF {
			return 0, err
		}
		i := len(b) - 1
		if end == size && b[i] == '\n' {
			i-- // the newline that ends the last line starts no new one
		}
		for ; i >= 0; i-- {
			if b[i] == '\n' {
				if found++; found == n {
					return start + int64(i) + 1, nil
				}
			}
		}
		end = start
	}
	return 0, nil
}

// tail polls the file for appended content and prints it until interrupted.
func tail(f *os.File) error {
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			fmt.Print(line)
			continue
		}
		if err == io.EOF {
			time.Sleep(300 * time.Millisecond)
			// Rotation and flush truncate the file in place; start over from
			// the top instead of waiting for it to outgrow our old position.
			pos, err := f.Seek(0, io.SeekCurrent)
			if err != nil {
				return err
			}
			if info, err := f.Stat(); err == nil && info.Size() < pos {
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return err
				}
				r.Reset(f)
			}
			continue
		}
		if err != nil {
			return err
		}
	}
}

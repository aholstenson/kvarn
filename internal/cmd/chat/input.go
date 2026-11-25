package chat

import (
	"bufio"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// readLines reads r line by line on its own goroutine, so the chat view can
// wait for a line and for session events at the same time. The channel is
// closed at end of input. The goroutine stays blocked on r after the view
// returns; the process ends soon after, so that costs nothing.
func readLines(r io.Reader) <-chan string {
	lines := make(chan string)
	go func() {
		defer close(lines)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				lines <- strings.TrimRight(line, "\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	return lines
}

// terminal is where the chat view reads and writes. Commands use the process's
// own streams; tests give their own.
type terminal struct {
	lines <-chan string
	// in is stdin as one stream, for a first message given as "-". It is
	// set only when lines is not, because two readers of one stream would
	// each get part of it.
	in     io.Reader
	out    io.Writer
	errOut io.Writer
	// tty is true when a person types at a terminal. Only then does the view
	// draw a prompt, because in a pipe the prompt is noise between the lines.
	tty bool
	// signals delivers Ctrl-C.
	signals <-chan os.Signal
}

func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

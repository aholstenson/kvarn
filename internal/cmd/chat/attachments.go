package chat

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aholstenson/kvarn/internal/attachment"
)

// stagedFile is a file /attach read for the next message.
type stagedFile struct {
	// path is where the file was read from, so the list can show it.
	path string
	file attachment.File
	// mediaType is the type the checks detected. It is shown to the user
	// only: the orchestrator detects the type again, so a file is typed the
	// same way whichever client sent it.
	mediaType string
}

// stageFiles reads the files named by args ([DELIVERY=]PATH each) and checks
// them together with the files already staged, because the limits and the
// unique names apply to the whole message.
func stageFiles(staged []stagedFile, args []string) ([]stagedFile, error) {
	files, err := attachment.ReadArgs(args)
	if err != nil {
		return nil, err
	}
	prepared, err := attachment.Prepare(append(stagedFiles(staged), files...))
	if err != nil {
		return nil, err
	}
	added := make([]stagedFile, len(files))
	for i, f := range files {
		_, path, _ := attachment.ParseArg(args[i])
		added[i] = stagedFile{path: path, file: f, mediaType: prepared[len(staged)+i].MediaType}
	}
	return added, nil
}

// stagedFiles returns the files of staged as they were read.
func stagedFiles(staged []stagedFile) []attachment.File {
	out := make([]attachment.File, 0, len(staged))
	for _, s := range staged {
		out = append(out, s.file)
	}
	return out
}

func stagedBytes(staged []stagedFile) int64 {
	var n int64
	for _, s := range staged {
		n += int64(len(s.file.Data))
	}
	return n
}

// describe names a staged file with its size and type, and with its delivery
// when the user chose one.
func (s stagedFile) describe() string {
	desc := fmt.Sprintf("%s (%s, %s", s.file.Name, formatBytes(int64(len(s.file.Data))), s.mediaType)
	if s.file.Delivery != attachment.DeliveryAuto {
		desc += ", delivery " + string(s.file.Delivery)
	}
	return desc + ")"
}

// countFiles is "1 file" or "N files".
func countFiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// formatBytes renders a file size in the units a person reads.
func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// splitArgs splits the arguments of a command line into words, with the
// quoting a shell uses: a word can be in single or double quotes, and a
// backslash outside single quotes keeps the next character. Paths often have
// spaces, and a terminal that gets a file dropped on it writes the path with
// each space after a backslash.
func splitArgs(s string) ([]string, error) {
	var (
		words   []string
		word    strings.Builder
		inWord  bool
		quote   rune
		escaped bool
	)
	for _, r := range s {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\\':
			escaped = true
			inWord = true
		case quote == '"':
			if r == '"' {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	switch {
	case quote != 0:
		return nil, fmt.Errorf("a %c quote is not closed", quote)
	case escaped:
		return nil, errors.New("the line ends in a backslash")
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

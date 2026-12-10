package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/danhper/isess/internal/config"
	"github.com/ergochat/readline"
)

type dynamicCompleter struct {
	active readline.AutoCompleter
}

func (d *dynamicCompleter) Do(line []rune, pos int) ([][]rune, int) {
	if d == nil || d.active == nil {
		return nil, 0
	}
	return d.active.Do(line, pos)
}

// linePrompter abstracts interactive line reading for `isess setup`.
// On a real TTY it uses ergochat/readline (providing line editing and Tab path
// completion); on non-TTY / test inputs it falls back to a plain bufio.Reader.
type linePrompter struct {
	out    io.Writer
	reader *bufio.Reader
	rl     *readline.Instance
	comp   *dynamicCompleter
	// autoAccept answers every prompt with its default without reading input
	// (`isess setup --yes`). Each question and the accepted answer are echoed.
	autoAccept bool
}

func newLinePrompter(in io.Reader, out io.Writer, interactive bool) (*linePrompter, error) {
	if in == nil {
		in = os.Stdin
	}
	if !interactive {
		return &linePrompter{
			out:    out,
			reader: bufio.NewReader(in),
		}, nil
	}

	comp := &dynamicCompleter{}
	rl, err := readline.NewFromConfig(&readline.Config{
		Prompt:                 "",
		HistoryLimit:           -1,
		DisableAutoSaveHistory: true,
		AutoComplete:           comp,
		InterruptPrompt:        "^C",
		EOFPrompt:              "",
	})
	if err != nil {
		// Fall back gracefully to basic line reading if raw mode cannot be initialized.
		return &linePrompter{
			out:    out,
			reader: bufio.NewReader(in),
		}, nil
	}
	return &linePrompter{
		out:  out,
		rl:   rl,
		comp: comp,
	}, nil
}

func (p *linePrompter) Close() {
	if p != nil && p.rl != nil {
		_ = p.rl.Close()
		p.rl = nil
	}
}

// ReadLine prints prompt and reads one line, using completer for Tab completion
// when running in readline mode. Ctrl-C and EOF both return io.EOF.
func (p *linePrompter) ReadLine(prompt string, completer readline.AutoCompleter) (string, error) {
	if p.autoAccept {
		fmt.Fprintln(p.out, prompt)
		return "", nil
	}
	if p.rl != nil {
		p.rl.SetPrompt(prompt)
		p.comp.active = completer
		line, err := p.rl.ReadLine()
		if err != nil {
			if errors.Is(err, readline.ErrInterrupt) || errors.Is(err, io.EOF) {
				return "", io.EOF
			}
			return "", err
		}
		return line, nil
	}

	fmt.Fprint(p.out, prompt)
	line, err := p.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if errors.Is(err, io.EOF) && line == "" {
		return "", io.EOF
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (p *linePrompter) PromptLine(label, defaultVal string, completer readline.AutoCompleter) (string, error) {
	if p.autoAccept {
		fmt.Fprintf(p.out, "%s: %s\n", label, nonEmpty(defaultVal, "(none)"))
		return defaultVal, nil
	}
	prompt := label + ": "
	if defaultVal != "" {
		prompt = fmt.Sprintf("%s [%s]: ", label, defaultVal)
	}
	line, err := p.ReadLine(prompt, completer)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return defaultVal, nil
	}
	return val, nil
}

func (p *linePrompter) PromptYesNo(label string, defaultYes bool) (bool, error) {
	if p.autoAccept {
		ans := "no"
		if defaultYes {
			ans = "yes"
		}
		fmt.Fprintf(p.out, "%s %s\n", label, ans)
		return defaultYes, nil
	}
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	prompt := fmt.Sprintf("%s %s: ", label, hint)
	for {
		line, err := p.ReadLine(prompt, nil)
		if err != nil {
			return false, err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans == "" {
			return defaultYes, nil
		}
		switch ans {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(p.out, "  Please enter y or n.")
		}
	}
}

// pathCompleter implements readline.AutoCompleter for filesystem paths (with
// ~/ expansion, symlink-to-dir resolution, optional file extensions, and
// optional comma-separated multi-path lists).
type pathCompleter struct {
	home      string
	fileExts  []string // file extensions to include in addition to directories (e.g. ".vscdb")
	commaList bool     // when true, complete the segment after the last ','
}

func (c *pathCompleter) Do(line []rune, pos int) ([][]rune, int) {
	pos = max(0, min(pos, len(line)))
	prefix := string(line[:pos])
	segment := prefix
	if c.commaList {
		if idx := strings.LastIndexByte(prefix, ','); idx >= 0 {
			segment = prefix[idx+1:]
		}
	}
	segment = strings.TrimLeft(segment, " \t")

	if segment == "~" {
		return [][]rune{[]rune("/")}, 1
	}

	var dirPart, basePrefix string
	if segment == "" {
		dirPart = "."
		basePrefix = ""
	} else if strings.HasSuffix(segment, "/") || (filepath.Separator != '/' && strings.HasSuffix(segment, string(filepath.Separator))) {
		dirPart = segment
		basePrefix = ""
	} else {
		lastSep := strings.LastIndexAny(segment, "/"+string(filepath.Separator))
		if lastSep >= 0 {
			dirPart = segment[:lastSep+1]
			basePrefix = segment[lastSep+1:]
		} else {
			dirPart = "."
			basePrefix = segment
		}
	}

	fsDir := config.ExpandPathWith(strings.TrimSpace(dirPart), c.home)
	if fsDir == "" {
		fsDir = "."
	}
	entries, err := os.ReadDir(fsDir)
	if err != nil {
		return nil, 0
	}

	showHidden := strings.HasPrefix(basePrefix, ".")
	var matches []string
	for _, entry := range entries {
		name := entry.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if !strings.HasPrefix(name, basePrefix) {
			continue
		}
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if info, serr := os.Stat(filepath.Join(fsDir, name)); serr == nil && info.IsDir() {
				isDir = true
			}
		}
		if isDir {
			matches = append(matches, name+"/")
			continue
		}
		if c.matchesExt(name) {
			matches = append(matches, name)
		}
	}
	if len(matches) == 0 {
		return nil, 0
	}
	sort.Slice(matches, func(i, j int) bool {
		return strings.TrimSuffix(matches[i], "/") < strings.TrimSuffix(matches[j], "/")
	})

	offset := len([]rune(basePrefix))
	candidates := make([][]rune, 0, len(matches))
	for _, m := range matches {
		candidates = append(candidates, []rune(m[len(basePrefix):]))
	}
	return candidates, offset
}

func (c *pathCompleter) matchesExt(name string) bool {
	if len(c.fileExts) == 0 {
		return false
	}
	lower := strings.ToLower(name)
	for _, ext := range c.fileExts {
		if strings.HasSuffix(lower, strings.ToLower(ext)) {
			return true
		}
	}
	return false
}

// wordCompleter completes from a fixed list of choices (e.g. agent names).
type wordCompleter struct {
	words []string
}

func (w *wordCompleter) Do(line []rune, pos int) ([][]rune, int) {
	pos = max(0, min(pos, len(line)))
	prefix := strings.ToLower(strings.TrimSpace(string(line[:pos])))
	var out [][]rune
	for _, word := range w.words {
		if strings.HasPrefix(strings.ToLower(word), prefix) {
			out = append(out, []rune(word[len(prefix):]))
		}
	}
	return out, len([]rune(prefix))
}

package tool

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Intellexie/intellexor/internal/store"
)

var skipDirs = map[string]bool{"node_modules": true, ".git": true, "dist": true, "build": true, "target": true, "__pycache__": true, ".venv": true, "venv": true, ".idea": true, ".next": true, ".nuxt": true}

type GrepTool struct{}

func (GrepTool) Name() string { return "grep" }

func (GrepTool) Description() string {
	return `Fast content search tool that works with any codebase size
- Searches file contents using regular expressions
- Supports full regex syntax (eg. "log.*Error", "function\s+\w+", etc.)
- Filter files by pattern with the include parameter (eg. "*.js", "*.{ts,tsx}")
- Returns matches as file:line: text entries
- Each matching line is truncated to 300 characters with the match kept in view
- Use this tool when you need to find files containing specific patterns
- If you need to identify/count the number of matches within files, use the Bash tool with 'rg' (ripgrep) directly. Do NOT use 'grep'.
- When you are doing an open ended search that may require multiple rounds of globbing and grepping, use the Agent tool instead`
}

func (GrepTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "The regex pattern to search for in file contents"},
			"path":    map[string]any{"type": "string", "description": "The directory to search in. Defaults to the current working directory."},
			"include": map[string]any{"type": "string", "description": "File pattern to include in the search (e.g. \"*.js\", \"*.{ts,tsx}\")"},
		},
		"required": []any{"pattern"},
	}
}

type grepMatch struct {
	file   string
	lineNo int
	text   string
}

func globToReg(glob string) *regexp.Regexp {
	// translate simple glob to regex on file names
	var sb strings.Builder
	sb.WriteString("^")
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch c {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				sb.WriteString(".*")
				i++
				if i+1 < len(glob) && glob[i+1] == '.' {
					i++
				}
				continue
			}
			sb.WriteString("[^.]*")
		case '?':
			sb.WriteString("[^.]")
		case '.':
			sb.WriteString("\\.")
		case '{':
			end := strings.IndexByte(glob[i:], '}')
			if end >= 0 {
				opts := strings.Split(glob[i+1:i+end], ",")
				sb.WriteString("(?:")
				for j, o := range opts {
					if j > 0 {
						sb.WriteString("|")
					}
					sb.WriteString(regexp.QuoteMeta(strings.ReplaceAll(o, ".", "\\.")))
				}
				sb.WriteString(")")
				i += end
				continue
			}
			sb.WriteString("\\{")
		default:
			if strings.ContainsAny(string(c), `+()|^$[]\`) {
				sb.WriteString("\\" + string(c))
			} else {
				sb.WriteString(string(c))
			}
		}
	}
	sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	if err != nil {
		return nil
	}
	return re
}

// underDataDir reports whether path lies inside the agent's own data dir
// (session storage, tool output, attachments, ...). Its location is
// configurable (INTELLEXOR_DATA / XDG_DATA_HOME), so it is resolved at call
// time rather than hardcoded. Searching it is self-referential and its
// message-JSON blobs are megabyte-scale single lines that blow the context
// window, so it is always excluded from search.
func underDataDir(path string) bool {
	dataDir := store.DataDir()
	if dataDir == "" {
		return false
	}
	rel, err := filepath.Rel(dataDir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func walkFiles(root string, fn func(path string, d fs.DirEntry) bool) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || underDataDir(p)) {
				return fs.SkipDir
			}
			return nil
		}
		if underDataDir(p) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !fn(p, d) {
			return filepath.SkipDir
		}
		return nil
	})
}

func (GrepTool) Run(c *Ctx, args json.RawMessage) (Result, error) {
	var p struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Include string `json:"include"`
	}
	_ = json.Unmarshal(args, &p)
	if p.Pattern == "" {
		return Result{}, errors.New("pattern is required")
	}
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		return Result{}, fmt.Errorf("Invalid pattern: %s", err)
	}
	var incRe *regexp.Regexp
	if p.Include != "" {
		incRe = globToReg(p.Include)
	}

	search := c.Directory
	if p.Path != "" {
		search = absPath(c, p.Path)
		fi, err := os.Stat(search)
		if err != nil {
			return Result{}, fmt.Errorf("Path not found: %s", search)
		}
		if !fi.IsDir() {
			search = filepath.Dir(search)
		}
	}

	if c.Ask != nil {
		if err := c.Ask(AskInput{Permission: "grep", Patterns: []string{p.Pattern}, Always: []string{"*"}, Metadata: map[string]any{"pattern": p.Pattern, "path": search}}); err != nil {
			return Result{}, err
		}
	}

	const limit = 100
	var mu sync.Mutex
	var matches []grepMatch
	found := false
	deadline := time.Now().Add(20 * time.Second)
	walkFiles(search, func(path string, d fs.DirEntry) bool {
		if incRe != nil && !incRe.MatchString(d.Name()) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		f, err := os.Open(path)
		if err != nil {
			return true
		}
		defer f.Close()
		buf := make([]byte, 64*1024)
		n, err := f.Read(buf)
		if err != nil && n == 0 {
			return true
		}
		if isBinary(buf[:n]) {
			return true
		}
		f.Seek(0, 0)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if re.MatchString(line) {
				found = true
				mu.Lock()
				matches = append(matches, grepMatch{path, lineNo, truncateMatchLine(line, re)})
				mu.Unlock()
				if len(matches) >= limit {
					return false
				}
			}
		}
		return true
	})

	if !found && len(matches) == 0 {
		return Result{Title: p.Pattern, Metadata: map[string]any{"matches": 0, "truncated": false}, Output: "No files found"}, nil
	}
	truncated := len(matches) >= limit

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].file != matches[j].file {
			return matches[i].file < matches[j].file
		}
		return matches[i].lineNo < matches[j].lineNo
	})

	var sb strings.Builder
	if truncated {
		sb.WriteString(fmt.Sprintf("Found %d matches (more matches available)\n", len(matches)))
	} else {
		sb.WriteString(fmt.Sprintf("Found %d matches\n", len(matches)))
	}
	for _, m := range matches {
		sb.WriteString(fmt.Sprintf("%s:%d: %s\n", m.file, m.lineNo, strings.TrimSpace(m.text)))
	}
	if truncated {
		sb.WriteString("\n(Results truncated. Consider using a more specific path or pattern.)")
	}
	return Result{Title: p.Pattern, Metadata: map[string]any{"matches": len(matches), "truncated": truncated}, Output: sb.String()}, nil
}

// maxMatchLine caps how much of a matching line is returned. Long-line files
// (minified JS, message-JSON blobs, ...) otherwise push megabytes into the
// model's context from a single match.
const maxMatchLine = 300

// truncateMatchLine shortens line to at most maxMatchLine bytes, keeping the
// regex match inside the visible window (centered on it when possible).
func truncateMatchLine(line string, re *regexp.Regexp) string {
	if len(line) <= maxMatchLine {
		return line
	}
	lo, hi := 0, maxMatchLine
	if loc := re.FindStringIndex(line); loc != nil {
		half := (maxMatchLine - (loc[1] - loc[0])) / 2
		if half < 0 {
			half = 0
		}
		lo = loc[0] - half
		if lo < 0 {
			lo = 0
		}
		hi = lo + maxMatchLine
		if hi > len(line) {
			hi = len(line)
			lo = hi - maxMatchLine
			if lo < 0 {
				lo = 0
			}
		}
	}
	// don't cut through a multi-byte rune
	for lo > 0 && !utf8.RuneStart(line[lo]) {
		lo++
	}
	for hi < len(line) && !utf8.RuneStart(line[hi]) {
		hi++
	}
	prefix, suffix := "", ""
	if lo > 0 {
		prefix = "…"
	}
	if hi < len(line) {
		suffix = "…"
	}
	return prefix + line[lo:hi] + suffix
}

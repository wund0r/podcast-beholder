package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Keep untouched lines byte-for-byte, including CRLF and opaque plug-in data.
// Only direct children of REAPER_PROJECT are candidates for replacement.
type rppEntry struct {
	key        string
	start, end int
}
type rppProject struct {
	lines   []string
	entries []rppEntry
	newline string
	closing int
}

func parseRPP(data []byte) (*rppProject, error) {
	p := &rppProject{lines: strings.SplitAfter(string(data), "\n"), newline: "\n", closing: -1}
	if strings.Contains(string(data), "\r\n") {
		p.newline = "\r\n"
	}
	depth, active := 0, -1
	opened := false
	for i, raw := range p.lines {
		line := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
		if line == "" {
			continue
		}
		if depth == 0 {
			if opened || !strings.HasPrefix(line, "<REAPER_PROJECT") {
				return nil, fmt.Errorf("expected a single REAPER_PROJECT block")
			}
			opened = true
		} else if depth == 1 && line != ">" {
			key := strings.TrimPrefix(strings.Fields(line)[0], "<")
			p.entries = append(p.entries, rppEntry{key, i, i + 1})
			active = len(p.entries) - 1
		}
		if strings.HasPrefix(line, "<") {
			depth++
		}
		if line == ">" {
			depth--
			if depth == 1 && active >= 0 {
				p.entries[active].end = i + 1
			}
			if depth == 0 {
				p.closing = i
			}
		}
	}
	if depth != 0 || p.closing < 0 {
		return nil, fmt.Errorf("incomplete REAPER project")
	}
	return p, nil
}

func (p *rppProject) entry(key string) (rppEntry, bool, error) {
	var found rppEntry
	ok := false
	for _, e := range p.entries {
		if e.key == key {
			if ok {
				return found, false, fmt.Errorf("multiple %s entries in REAPER project", key)
			}
			found, ok = e, true
		}
	}
	return found, ok, nil
}

func (p *rppProject) rewrite(changes map[string]string) ([]byte, error) {
	byLine := map[int]rppEntry{}
	var missing []string
	for key := range changes {
		e, ok, err := p.entry(key)
		if err != nil {
			return nil, err
		}
		if ok {
			byLine[e.start] = e
		} else if changes[key] != "" {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	var b strings.Builder
	write := func(value string) { b.WriteString(strings.ReplaceAll(value, "\n", p.newline)) }
	for i := 0; i < len(p.lines); i++ {
		if i == p.closing {
			for _, key := range missing {
				write(changes[key])
			}
		}
		if e, ok := byLine[i]; ok {
			write(changes[e.key])
			i = e.end - 1
		} else {
			b.WriteString(p.lines[i])
		}
	}
	return []byte(b.String()), nil
}

// REAPER/WDL tokens use one of three quote characters, without JSON-style escapes.
func rppTokens(line string) ([]string, error) {
	var tokens []string
	for line = strings.TrimSpace(line); line != ""; line = strings.TrimSpace(line) {
		if strings.ContainsRune("\"'`", rune(line[0])) {
			end := strings.IndexByte(line[1:], line[0])
			if end < 0 {
				return nil, fmt.Errorf("unterminated REAPER string")
			}
			tokens = append(tokens, line[1:end+1])
			line = line[end+2:]
		} else {
			end := strings.IndexAny(line, " \t\r\n")
			if end < 0 {
				end = len(line)
			}
			tokens = append(tokens, line[:end])
			line = line[end:]
		}
	}
	return tokens, nil
}

func rppQuote(value string) (string, error) {
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("REAPER metadata must fit on one line")
	}
	for _, q := range []string{"\"", "'", "`"} {
		if !strings.Contains(value, q) {
			return q + value + q, nil
		}
	}
	return "", fmt.Errorf("REAPER metadata contains all three quote characters; simplify its quotes")
}

func (p *rppProject) metadata() (map[string]string, error) {
	values := map[string]string{}
	e, ok, err := p.entry("RENDER_METADATA")
	if err != nil || !ok {
		return values, err
	}
	depth := 1
	for _, raw := range p.lines[e.start+1 : e.end-1] {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "<") {
			depth++
		}
		if line == ">" {
			depth--
		}
		words := strings.Fields(line)
		if depth != 1 || len(words) == 0 || words[0] != "TAG" {
			continue
		}
		fields, err := rppTokens(line)
		if err != nil {
			return nil, err
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid REAPER metadata line: %s", line)
		}
		values[fields[1]] = fields[2]
	}
	return values, nil
}

// A nil value removes a managed tag (e.g. numeric track tags on bonus episodes).
func (p *rppProject) withMetadata(values map[string]*string) ([]byte, error) {
	e, exists, err := p.entry("RENDER_METADATA")
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("  <RENDER_METADATA\n")
	if exists {
		depth := 1
		for _, raw := range p.lines[e.start+1 : e.end-1] {
			line := strings.TrimSpace(raw)
			if strings.HasPrefix(line, "<") {
				depth++
			}
			if line == ">" {
				depth--
			}
			words := strings.Fields(line)
			if depth == 1 && len(words) > 0 && words[0] == "TAG" {
				fields, err := rppTokens(line)
				if err != nil || len(fields) != 3 {
					return nil, fmt.Errorf("invalid metadata line: %s", line)
				}
				if _, managed := values[fields[1]]; managed {
					continue
				}
			}
			b.WriteString(strings.TrimRight(raw, "\r\n") + "\n")
		}
	}
	var keys []string
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if values[key] == nil {
			continue
		}
		v, err := rppQuote(*values[key])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		k, _ := rppQuote(key)
		if !strings.ContainsAny(key, " \t") {
			k = key
		}
		fmt.Fprintf(&b, "    TAG %s %s\n", k, v)
	}
	b.WriteString("  >\n")
	flags, err := p.renderFlags()
	if err != nil {
		return nil, err
	}
	return p.rewrite(map[string]string{"RENDER_METADATA": b.String(), "RENDER_STEMS": fmt.Sprintf("  RENDER_STEMS %d\n", flags|512)})
}

func (p *rppProject) renderFlags() (int, error) {
	e, ok, err := p.entry("RENDER_STEMS")
	if err != nil || !ok {
		return 0, err
	}
	fields := strings.Fields(p.lines[e.start])
	if len(fields) != 2 {
		return 0, fmt.Errorf("invalid RENDER_STEMS")
	}
	return strconv.Atoi(fields[1])
}

func (p *rppProject) bounds() (float64, float64, error) {
	var start, end float64
	starts, ends := 0, 0
	for _, e := range p.entries {
		if e.key != "MARKER" {
			continue
		}
		f, err := rppTokens(p.lines[e.start])
		if err != nil {
			return 0, 0, err
		}
		if len(f) < 4 || (f[3] != "=START" && f[3] != "=END") {
			continue
		}
		t, err := strconv.ParseFloat(f[2], 64)
		if err != nil || math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, 0, fmt.Errorf("invalid %s marker time", f[3])
		}
		if f[3] == "=START" {
			start = t
			starts++
		} else {
			end = t
			ends++
		}
	}
	if starts != 1 || ends != 1 || start < 0 || end <= start {
		return 0, 0, fmt.Errorf("audio rendering needs one =START and one later =END marker")
	}
	return start, end, nil
}

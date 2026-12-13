package gocker

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Instruction is one parsed Dockerfile/Gockerfile line. Args is the raw text
// after the instruction word, with continuations joined.
type Instruction struct {
	Cmd  string
	Args string
	Line int
}

func (i Instruction) String() string {
	if i.Args == "" {
		return i.Cmd
	}
	return i.Cmd + " " + i.Args
}

// ParseDockerfile parses Dockerfile syntax: comments, parser directives
// (# escape=`), line continuations and RUN heredocs (<<EOF).
func ParseDockerfile(data []byte) ([]Instruction, error) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	escape := byte('\\')

	// Parser directives are only recognized before the first instruction.
	i := 0
	for ; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "#") {
			break
		}
		body := strings.TrimSpace(strings.TrimPrefix(t, "#"))
		k, v, ok := strings.Cut(body, "=")
		if !ok {
			break
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "escape" {
			if v != "\\" && v != "`" {
				return nil, fmt.Errorf("invalid escape directive %q", v)
			}
			escape = v[0]
		}
	}

	var out []Instruction
	for i < len(lines) {
		line := lines[i]
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			i++
			continue
		}

		start := i + 1
		var b strings.Builder
		for {
			trimmed := strings.TrimRight(line, " \t")
			if len(trimmed) > 0 && trimmed[len(trimmed)-1] == escape {
				b.WriteString(trimmed[:len(trimmed)-1])
				i++
				// Comments and blank lines inside a continuation are dropped.
				for i < len(lines) {
					next := strings.TrimSpace(lines[i])
					if next == "" || strings.HasPrefix(next, "#") {
						i++
						continue
					}
					break
				}
				if i >= len(lines) {
					break
				}
				line = lines[i]
				continue
			}
			b.WriteString(line)
			i++
			break
		}

		full := strings.TrimSpace(b.String())
		if full == "" {
			continue
		}
		cmd, args := splitInstruction(full)

		if cmd == "RUN" {
			newArgs, consumed, err := consumeHeredocs(args, lines[i:])
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", start, err)
			}
			i += consumed
			args = newArgs
		} else if (cmd == "COPY" || cmd == "ADD") && len(findHeredocMarkers(args)) > 0 {
			return nil, fmt.Errorf("line %d: heredoc %s is not supported", start, cmd)
		}

		out = append(out, Instruction{Cmd: cmd, Args: args, Line: start})
	}
	return out, nil
}

func splitInstruction(s string) (cmd, args string) {
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' {
			break
		}
		i++
	}
	return strings.ToUpper(s[:i]), strings.TrimSpace(s[i:])
}

// parseJSONArray parses the exec form of RUN/CMD/ENTRYPOINT/SHELL/VOLUME.
func parseJSONArray(s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") {
		return nil, false
	}
	var arr []string
	if err := json.Unmarshal([]byte(s), &arr); err != nil {
		return nil, false
	}
	for _, v := range arr {
		if v == "" {
			return nil, false
		}
	}
	return arr, true
}

// splitWords is a small shell-like tokenizer used by ENV, COPY, FROM, ...
// It understands single/double quotes and backslash escapes.
func splitWords(s string) ([]string, error) {
	var (
		out   []string
		b     strings.Builder
		word  bool
		quote byte
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				word = true
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			b.WriteByte(c)
			word = true
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			word = true
		case '\\':
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				word = true
			}
		case ' ', '\t', '\n':
			if word {
				out = append(out, b.String())
				b.Reset()
				word = false
			}
		default:
			b.WriteByte(c)
			word = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if word {
		out = append(out, b.String())
	}
	return out, nil
}

// expandVars substitutes $name, ${name}, ${name:-default} and ${name:+alt}.
func expandVars(s string, vars map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 >= len(s) {
			b.WriteByte('$')
			continue
		}
		if s[i+1] == '$' {
			b.WriteByte('$')
			i++
			continue
		}
		if s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				b.WriteByte('$')
				continue
			}
			expr := s[i+2 : i+2+end]
			i += 2 + end
			name, op, word := expr, "", ""
			if j := strings.Index(expr, ":-"); j >= 0 {
				name, op, word = expr[:j], ":-", expr[j+2:]
			} else if j := strings.Index(expr, ":+"); j >= 0 {
				name, op, word = expr[:j], ":+", expr[j+2:]
			}
			val, set := vars[name]
			switch op {
			case ":-":
				if !set || val == "" {
					val = expandVars(word, vars)
				}
			case ":+":
				if set && val != "" {
					val = expandVars(word, vars)
				} else {
					val = ""
				}
			}
			b.WriteString(val)
			continue
		}
		j := i + 1
		for j < len(s) && (s[j] == '_' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z') {
			j++
		}
		if j == i+1 {
			b.WriteByte('$')
			continue
		}
		b.WriteString(vars[s[i+1:j]])
		i = j - 1
	}
	return b.String()
}

type heredocMarker struct {
	delim      string
	dash       bool
	start, end int
}

func findHeredocMarkers(s string) []heredocMarker {
	var out []heredocMarker
	for i := 0; i+2 < len(s); i++ {
		if s[i] != '<' || s[i+1] != '<' {
			continue
		}
		if i > 0 && s[i-1] == '<' {
			continue
		}
		j := i + 2
		dash := false
		if j < len(s) && s[j] == '-' {
			dash = true
			j++
		}
		if j < len(s) && s[j] == '<' {
			continue
		}
		for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		if j >= len(s) {
			continue
		}
		quote := byte(0)
		if s[j] == '\'' || s[j] == '"' {
			quote = s[j]
			j++
		}
		start := j
		for j < len(s) {
			c := s[j]
			if quote != 0 {
				if c == quote {
					break
				}
			} else if !(c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				break
			}
			j++
		}
		if j == start {
			continue
		}
		c := s[start]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			continue
		}
		delim := s[start:j]
		end := j
		if quote != 0 {
			if j >= len(s) || s[j] != quote {
				continue
			}
			end = j + 1
		}
		out = append(out, heredocMarker{delim: delim, dash: dash, start: i, end: end})
		i = end - 1
	}
	return out
}

func consumeHeredocs(args string, rest []string) (string, int, error) {
	markers := findHeredocMarkers(args)
	if len(markers) == 0 {
		return args, 0, nil
	}
	var bodies []string
	used := 0
	for _, m := range markers {
		var body []string
		found := false
		for used < len(rest) {
			line := rest[used]
			used++
			cmp := line
			if m.dash {
				cmp = strings.TrimLeft(cmp, "\t")
			}
			if cmp == m.delim {
				found = true
				break
			}
			body = append(body, line)
		}
		if !found {
			return "", used, fmt.Errorf("unterminated heredoc %q", m.delim)
		}
		bodies = append(bodies, strings.Join(body, "\n"))
	}

	if len(markers) == 1 {
		only := strings.TrimSpace(args[markers[0].start:markers[0].end])
		if strings.TrimSpace(args) == only {
			return bodies[0], used, nil
		}
	}

	var b strings.Builder
	b.WriteString(args)
	for i, body := range bodies {
		b.WriteByte('\n')
		b.WriteString(body)
		b.WriteByte('\n')
		b.WriteString(markers[i].delim)
	}
	return b.String(), used, nil
}

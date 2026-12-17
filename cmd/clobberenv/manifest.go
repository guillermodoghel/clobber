// Command clobberenv reads deploy/env/manifest.toml, the registry of every environment variable
// the Clobber system reads (see CLO-44), and checks it against the Vercel store and the source
// tree. This is the read only half: no pull, no exec, no set.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Var is one [[var]] entry in the manifest.
type Var struct {
	Name     string
	Service  string
	Tiers    []string
	Required bool
	Readable bool
	Consumer string
	Doc      string
}

// LoadManifest reads and parses a manifest.toml file at path.
func LoadManifest(path string) ([]Var, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseManifest(f)
}

// parseManifest is a hand written parser for the manifest's fixed schema: a sequence of
// [[var]] tables, each with a fixed set of string, bool and string-array keys. The module
// carries no TOML library and the schema is not expected to grow past this shape; adding a
// dependency for it was not worth doing without saying so, per CLAUDE.md.
func parseManifest(r io.Reader) ([]Var, error) {
	var vars []Var
	var cur *Var
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if text == "[[var]]" {
			if cur != nil {
				if err := validateVar(*cur); err != nil {
					return nil, fmt.Errorf("manifest: line %d: %w", lineNo, err)
				}
				vars = append(vars, *cur)
			}
			cur = &Var{}
			continue
		}
		if cur == nil {
			return nil, fmt.Errorf("manifest: line %d: content before the first [[var]]: %q", lineNo, text)
		}
		key, val, ok := strings.Cut(text, "=")
		if !ok {
			return nil, fmt.Errorf("manifest: line %d: malformed line %q", lineNo, text)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		var err error
		switch key {
		case "name":
			cur.Name, err = parseTOMLString(val)
		case "service":
			cur.Service, err = parseTOMLString(val)
		case "tiers":
			cur.Tiers, err = parseTOMLStringArray(val)
		case "required":
			cur.Required, err = strconv.ParseBool(val)
		case "readable":
			cur.Readable, err = strconv.ParseBool(val)
		case "consumer":
			cur.Consumer, err = parseTOMLString(val)
		case "doc":
			cur.Doc, err = parseTOMLString(val)
		default:
			err = fmt.Errorf("unknown key %q", key)
		}
		if err != nil {
			return nil, fmt.Errorf("manifest: line %d: %w", lineNo, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if cur != nil {
		if err := validateVar(*cur); err != nil {
			return nil, fmt.Errorf("manifest: %w", err)
		}
		vars = append(vars, *cur)
	}
	return vars, nil
}

func validateVar(v Var) error {
	if v.Name == "" {
		return fmt.Errorf("var with no name")
	}
	if v.Service == "" {
		return fmt.Errorf("%s: no service", v.Name)
	}
	if len(v.Tiers) == 0 {
		return fmt.Errorf("%s: no tiers", v.Name)
	}
	return nil
}

func parseTOMLString(raw string) (string, error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", fmt.Errorf("expected a quoted string, got %q", raw)
	}
	body := raw[1 : len(raw)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '\\' && i+1 < len(body) {
			i++
			switch body[i] {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(body[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func parseTOMLStringArray(raw string) ([]string, error) {
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil, fmt.Errorf("expected an array, got %q", raw)
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return nil, nil
	}
	parts := strings.Split(inner, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		s, err := parseTOMLString(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

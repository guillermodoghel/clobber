package controlplane

import (
	"fmt"
	"strconv"
	"strings"
)

// promtext is a small, dependency-free parser for the Prometheus text exposition format
// (gateway/metrics.go's Render is what this package scrapes). It understands exactly what a
// cell's /metrics ever emits: "# HELP", "# TYPE" comment lines and sample lines of the shape
// `name{label="value",...} value` or `name value`, one metric point per line. It does not group
// a histogram's _bucket/_sum/_count lines under their base name: W6-B5 only reads counters and
// gauges (clobber_commands_total, clobber_refusals_total, clobber_engine_seconds_total,
// clobber_price_levels, clobber_resting_orders, clobber_ws_connections), so a bucketed family is
// simply never looked up by its base name here.

// PromFamily is every sample seen under one metric name, plus its declared TYPE (empty if the
// body never declared one, which parses fine: TYPE is documentation, not a requirement of the
// format).
type PromFamily struct {
	Name    string
	Type    string
	Metrics []PromMetric
}

// PromMetric is one sample: its labels (empty map, never nil, for a label-less series) and its
// value.
type PromMetric struct {
	Labels map[string]string
	Value  float64
}

// ParsePromText parses one Prometheus text-exposition body into its metric families, keyed by
// name. A malformed sample line is an error; a comment line other than "# TYPE" (including
// "# HELP" and bare "#") is skipped, same as any real Prometheus client would.
func ParsePromText(body []byte) (map[string]*PromFamily, error) {
	families := make(map[string]*PromFamily)
	familyOf := func(name string) *PromFamily {
		f := families[name]
		if f == nil {
			f = &PromFamily{Name: name}
			families[name] = f
		}
		return f
	}

	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && fields[1] == "TYPE" {
				familyOf(fields[2]).Type = fields[3]
			}
			continue
		}
		name, labels, value, err := parsePromSample(line)
		if err != nil {
			return nil, err
		}
		f := familyOf(name)
		f.Metrics = append(f.Metrics, PromMetric{Labels: labels, Value: value})
	}
	return families, nil
}

// parsePromSample parses one sample line into its metric name, labels and value. The optional
// trailing timestamp field the format allows is read and discarded: none of gateway/metrics.go's
// Render ever writes one, so there is nothing here that needs it.
func parsePromSample(line string) (name string, labels map[string]string, value float64, err error) {
	brace := strings.IndexByte(line, '{')
	var rest string
	if brace < 0 {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return "", nil, 0, fmt.Errorf("promtext: malformed sample line %q", line)
		}
		name = fields[0]
		labels = map[string]string{}
		rest = fields[1]
	} else {
		name = strings.TrimSpace(line[:brace])
		closeBrace := labelSetEnd(line, brace+1)
		if closeBrace < 0 {
			return "", nil, 0, fmt.Errorf("promtext: unterminated label set in %q", line)
		}
		labels, err = parsePromLabels(line[brace+1 : closeBrace])
		if err != nil {
			return "", nil, 0, err
		}
		valueFields := strings.Fields(line[closeBrace+1:])
		if len(valueFields) < 1 {
			return "", nil, 0, fmt.Errorf("promtext: no value in %q", line)
		}
		rest = valueFields[0]
	}
	value, err = strconv.ParseFloat(rest, 64)
	if err != nil {
		return "", nil, 0, fmt.Errorf("promtext: parsing value in %q: %w", line, err)
	}
	return name, labels, value, nil
}

// labelSetEnd returns the index of the '}' that closes the label set whose contents start at
// from, or -1. A brace inside a quoted value is not the end: the gateway's route label carries
// chi templates ("GET /v1/accounts/{id}/balances"), and cutting at the first '}' failed every
// scrape from 2026-09-04 on, which left usage_minutes unwritten for every tenant.
func labelSetEnd(line string, from int) int {
	inQuote := false
	for i := from; i < len(line); i++ {
		switch c := line[i]; {
		case inQuote && c == '\\':
			i++
		case c == '"':
			inQuote = !inQuote
		case !inQuote && c == '}':
			return i
		}
	}
	return -1
}

// parsePromLabels parses the inside of one label set ("tenant=\"acme\",kind=\"place_order\"")
// into a map, respecting backslash escapes inside the quoted values (the format allows \", \\
// and \n; anything else after a backslash is passed through literally).
func parsePromLabels(s string) (map[string]string, error) {
	labels := map[string]string{}
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return nil, fmt.Errorf("promtext: malformed label at %q", s[i:])
		}
		key := s[i : i+eq]
		i += eq + 1
		if i >= n || s[i] != '"' {
			return nil, fmt.Errorf("promtext: label %q value is not quoted", key)
		}
		i++
		var val strings.Builder
		for i < n && s[i] != '"' {
			if s[i] == '\\' && i+1 < n {
				i++
				switch s[i] {
				case 'n':
					val.WriteByte('\n')
				default:
					val.WriteByte(s[i])
				}
			} else {
				val.WriteByte(s[i])
			}
			i++
		}
		if i >= n {
			return nil, fmt.Errorf("promtext: unterminated label value for %q", key)
		}
		i++ // the closing quote
		labels[key] = val.String()
	}
	return labels, nil
}

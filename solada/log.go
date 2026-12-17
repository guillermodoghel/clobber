package solada

import (
	"io"
	"log/slog"
	"strings"
	"time"
)

// The daemon's log shape, in one place because it has to be one shape. soladad writes it, the
// swap machine's tests read it, and the log intake parses it: three consumers of the same decision.
//
// Why JSON. clobberlogs forwards this box's journald stream to New Relic's Log API, and a text
// line arrives there as one opaque blob: nothing to facet, no monitor to build on a number that
// lives inside a sentence, and the numbers that matter (an amount, a duration, a transaction id)
// are exactly the ones prose hides. That is the argument DECISIONS 2026-08-26 made for clobberd
// when it moved to zerolog, and soladad was the last unit on the box still writing prose.
//
// Why the two remappings. The cell and the corridor should look the same in a log explorer even
// though one uses zerolog and the other slog: msg becomes message, which is the key the intake's
// own remapper reads, and the level word is lowercased so a single status remapper on level
// covers both services.

// NewLogger builds a logger from a level spec: a level word (debug, info, warn, error) and
// optionally the word console, comma separated. So "debug", "warn", "debug,console" and
// "console" are all valid, an empty spec is JSON at info, and a word it does not know leaves the
// level where it was rather than failing a daemon over a log setting.
func NewLogger(w io.Writer, spec string) *slog.Logger {
	level, console := slog.LevelInfo, false
	for _, raw := range strings.Split(spec, ",") {
		switch tok := strings.ToLower(strings.TrimSpace(raw)); tok {
		case "":
		case "console", "pretty", "text":
			console = true
		case "json":
			console = false
		default:
			level = ParseLogLevel(tok)
		}
	}
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.MessageKey:
			a.Key = "message"
		case slog.LevelKey:
			if lv, ok := a.Value.Any().(slog.Level); ok {
				a.Value = slog.StringValue(strings.ToLower(lv.String()))
			}
		}
		// A duration is nanoseconds to encoding/json, so a five minute TTL reads as
		// 300000000000 and a reader has to count zeros to find out it is five minutes. The
		// text handler used to spell it, and losing that on the way to JSON would be a
		// regression: it goes out as its own spelling. Anything meant to be graphed carries
		// its unit in the field name instead (duration_ms, state_ms), a float, on purpose.
		if d, ok := a.Value.Any().(time.Duration); ok {
			a.Value = slog.StringValue(d.String())
		}
		return a
	}}
	if console {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// ParseLogLevel reads one level word, defaulting to info.
func ParseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error", "err":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Package clog is the cell's structured log: zerolog under a small surface, JSON lines on
// stderr, one fact per field.
//
// Why it exists: every line clobberd wrote used to be interpolated prose
// ("clobberd: shipping /data to s3://b/p as epoch 17"), which journald forwards to the log intake as
// one opaque blob. Nothing can be faceted, no monitor can be built on a number inside a
// sentence, and the numbers that matter (a sequence, a byte count, a duration) are exactly the
// ones prose hides. Here the sentence is the message and the numbers are fields.
//
// # Levels
//
// The four levels mean specific things, and consistency is the whole point of having them:
//
//	debug  per-operation detail: a segment rotation, one shipped chunk, one group commit.
//	       Off in production; on when an operator is looking at one box.
//	info   state transitions an operator wants stamped with a time: start, boot inspection,
//	       replay, snapshot started and written, epoch claimed, drain, journal closed.
//	warn   recoverable degradation: an upload that will retry, an orphan .tmp found at boot,
//	       a stop that is taking longer than it should.
//	error  lost durability, lost data, an unclean start, shipping that has stopped working.
//	       Every error line is something an operator should see the same day.
//
// # Configuration
//
// One environment variable, CLOBBER_LOG_LEVEL, and one flag, -log-level, which overrides it.
// The value is a comma separated spec: a level (debug, info, warn, error; info by default) and
// optionally the word console, which swaps the JSON encoder for the human readable one. So
// "debug", "warn", "debug,console" and "console" are all valid. Production sets nothing and
// gets JSON at info.
//
// # Field vocabulary
//
// Keys are shared across packages so an attribute means one thing everywhere:
//
//	component        which subsystem wrote the line (journal, ship, cell, boot, ...)
//	seq              a journal sequence; from_seq and to_seq for a range
//	commands         a count of journal commands
//	bytes            a byte count
//	duration_ms      milliseconds, fractional to the microsecond
//	epoch            the shipping epoch
//	path, segment, snapshot, key   where something lives, on disk or in the bucket
//	cell_id, version, behaviour_version, format_version   identity
//	error            the failure, when there is one
package clog

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

func init() {
	// One shape for every line the binary writes. Set once, process wide, because the whole
	// value of the change is that two packages cannot disagree about what a field is called.
	zerolog.TimeFieldFormat = time.RFC3339Nano
	zerolog.TimestampFieldName = "time"
	zerolog.LevelFieldName = "level"
	zerolog.MessageFieldName = "message"
	zerolog.ErrorFieldName = "error"
}

// Level is how loud a line is. The four are the whole ladder on purpose: a fifth would be a
// level nobody could define, and an undefined level is a level used inconsistently.
type Level int8

// The levels, in order. The values match zerolog's so the mapping is a cast.
const (
	LevelDebug Level = Level(zerolog.DebugLevel)
	LevelInfo  Level = Level(zerolog.InfoLevel)
	LevelWarn  Level = Level(zerolog.WarnLevel)
	LevelError Level = Level(zerolog.ErrorLevel)
)

// String is the spelling ParseLevel accepts.
func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	}
	return "info"
}

// ParseLevel reads one level word. Unknown words are an error rather than a silent default:
// a typo in an env file must not quietly turn logging down.
func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug, nil
	case "info", "":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error", "err":
		return LevelError, nil
	}
	return LevelInfo, fmt.Errorf("clog: %q is not a log level (debug, info, warn, error)", s)
}

// Options is a parsed CLOBBER_LOG_LEVEL.
type Options struct {
	// Level is the floor: lines below it are not written and cost close to nothing.
	Level Level
	// Console swaps the JSON encoder for the human readable one. Development only; journald
	// and the log intake both want the JSON.
	Console bool
}

// DefaultOptions is what an unset CLOBBER_LOG_LEVEL means: JSON at info.
func DefaultOptions() Options { return Options{Level: LevelInfo} }

// ParseOptions reads the comma separated spec described in the package comment. An empty spec
// is DefaultOptions.
func ParseOptions(spec string) (Options, error) {
	opts := DefaultOptions()
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.ToLower(strings.TrimSpace(raw))
		switch tok {
		case "":
			continue
		case "console", "pretty":
			opts.Console = true
		case "json":
			opts.Console = false
		default:
			lv, err := ParseLevel(tok)
			if err != nil {
				return DefaultOptions(), err
			}
			opts.Level = lv
		}
	}
	return opts, nil
}

// Event is one line under construction. It is zerolog's, so the whole typed field API is
// available without this package re-declaring it; every method tolerates a nil receiver, which
// is what makes a disabled level free.
type Event = zerolog.Event

// Logger writes structured lines. The zero value is a working no-op, so a package can hold one
// before composition points it anywhere and never guard its calls.
type Logger struct{ z *zerolog.Logger }

// nop is what the zero value logs to.
var nop = zerolog.Nop()

// New builds a logger writing to w. Composition calls this once, with os.Stderr.
func New(w io.Writer, opts Options) Logger {
	var out io.Writer = w
	if opts.Console {
		out = zerolog.ConsoleWriter{Out: w, TimeFormat: "15:04:05.000"}
	}
	z := zerolog.New(out).Level(zerolog.Level(opts.Level)).With().Timestamp().Logger()
	return Logger{z: &z}
}

// Nop is a logger that writes nothing, for tests and for the offline tools.
func Nop() Logger { return Logger{} }

func (l Logger) zl() *zerolog.Logger {
	if l.z == nil {
		return &nop
	}
	return l.z
}

// Debug starts a debug line. See the package comment for what belongs at each level.
func (l Logger) Debug() *Event { return l.zl().Debug() }

// Info starts an info line.
func (l Logger) Info() *Event { return l.zl().Info() }

// Warn starts a warn line.
func (l Logger) Warn() *Event { return l.zl().Warn() }

// Error starts an error line.
func (l Logger) Error() *Event { return l.zl().Error() }

// At starts a line at the given level, for the few call sites that pick a level from a
// condition (a first failure is a warning, the tenth is an error).
func (l Logger) At(lv Level) *Event {
	switch lv {
	case LevelDebug:
		return l.Debug()
	case LevelWarn:
		return l.Warn()
	case LevelError:
		return l.Error()
	default:
		return l.Info()
	}
}

// Enabled reports whether a line at lv would be written. Use it only to skip work that costs
// more than the line itself; the level check inside Event is already free.
func (l Logger) Enabled(lv Level) bool {
	return zerolog.Level(lv) >= l.zl().GetLevel()
}

// Level reports the floor this logger writes at.
func (l Logger) Level() Level { return Level(l.zl().GetLevel()) }

// Component returns a child logger that stamps every line with component=name. One per
// subsystem, handed out at composition.
func (l Logger) Component(name string) Logger {
	z := l.zl().With().Str("component", name).Logger()
	return Logger{z: &z}
}

// Str returns a child logger that stamps every line with a fixed string field, which is how
// cell_id gets onto every line without every call site repeating it.
func (l Logger) Str(key, value string) Logger {
	z := l.zl().With().Str(key, value).Logger()
	return Logger{z: &z}
}

// Logf adapts this logger to the func(format string, args ...any) seam that predates it, for
// the components whose files this change does not own (the projector, the retention loop, the
// metrics exporter, the webhook dispatcher). The formatted text becomes the message, so the
// strings the runbook quotes keep matching; the fields those lines deserve come later, when
// their own packages are converted.
func (l Logger) Logf(lv Level) func(format string, args ...any) {
	return func(format string, args ...any) {
		l.At(lv).Msg(fmt.Sprintf(format, args...))
	}
}

// MS renders a duration as fractional milliseconds, which is what the duration_ms field holds
// everywhere. Microsecond resolution, so a sub-millisecond fsync is still a number.
func MS(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

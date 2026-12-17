package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/useragent"
)

// The shipper: journald JSON lines in, New Relic log batches out. It is deliberately dumb. No
// parsing of message contents, no sampling, no enrichment beyond what journald already knows
// (unit, priority, transport, pid); the intake's parsing does the rest. The one piece of state is
// the cursor of the last line the intake accepted, so a restart resumes where it left off.

// Intake limits: at most 1000 entries and 5 MB per request. The defaults sit well
// inside both; the box logs tens of lines an hour when healthy.
const (
	defaultBatch     = 500
	defaultFlush     = 3 * time.Second
	defaultMaxBuffer = 5000
	sendTimeout      = 10 * time.Second
	maxBackoff       = 60 * time.Second
)

// entry is one journald line after filtering and shaping.
type entry struct {
	cursor  string
	ts      int64 // unix milliseconds
	service string
	status  string
	message string
	tags    []string
}

type shipper struct {
	endpoint string
	apiKey   string
	client   *http.Client
	host     string
	baseTags []string
	// units are the systemd units to forward, with their .service suffix. Lines from any
	// other unit are dropped; the kernel is a separate switch because it has no unit.
	units  map[string]bool
	kernel bool

	batch      int
	flush      time.Duration
	maxBuffer  int
	cursorPath string
	logf       func(format string, args ...any)

	// fails collapses a run of failed sends. clog.Streak decides only what may be said, so it
	// works here without this binary having a clog logger: it forwards other processes' lines
	// and its own go to stderr as plain text, where journald picks them up like any other.
	fails clog.Streak

	// Counters, read by tests and printed on exit.
	sent, dropped, failures uint64
}

func (s *shipper) log(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

// priorities maps syslog PRIORITY to the level vocabulary, which is the same ladder.
var priorities = [...]string{"emergency", "alert", "critical", "error", "warning", "notice", "info", "debug"}

// parse turns one journalctl -o json line into an entry, or nil when the line is not one
// this shipper forwards (another unit, or unparseable, which is skipped rather than fatal:
// a forwarder that dies on a strange line stops exactly when the box gets interesting).
func (s *shipper) parse(line []byte) *entry {
	var fields map[string]any
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil
	}
	str := func(k string) string {
		v, _ := fields[k].(string)
		return v
	}
	e := &entry{cursor: str("__CURSOR")}
	transport := str("_TRANSPORT")
	unit := str("_SYSTEMD_UNIT")
	switch {
	case transport == "kernel":
		if !s.kernel {
			return nil
		}
		e.service = "kernel"
	case s.units[unit]:
		e.service = strings.TrimSuffix(unit, ".service")
	case s.units[str("UNIT")]:
		// systemd talking about one of our units: "Main process exited, code=killed,
		// status=9/KILL", "Scheduled restart job". Filed under the unit it concerns.
		e.service = strings.TrimSuffix(str("UNIT"), ".service")
		e.tags = append(e.tags, "logger:systemd")
	default:
		return nil
	}

	if us, err := strconv.ParseInt(str("__REALTIME_TIMESTAMP"), 10, 64); err == nil {
		e.ts = us / 1000
	} else {
		e.ts = time.Now().UnixMilli()
	}
	e.status = "info"
	if p, err := strconv.Atoi(str("PRIORITY")); err == nil && p >= 0 && p < len(priorities) {
		e.status = priorities[p]
	}
	switch m := fields["MESSAGE"].(type) {
	case string:
		e.message = m
	case []any:
		// journald emits non UTF-8 messages as byte arrays.
		b := make([]byte, 0, len(m))
		for _, x := range m {
			if f, ok := x.(float64); ok {
				b = append(b, byte(f))
			}
		}
		e.message = string(b)
	}
	if transport != "" {
		e.tags = append(e.tags, "transport:"+transport)
	}
	if id := str("SYSLOG_IDENTIFIER"); id != "" {
		e.tags = append(e.tags, "identifier:"+id)
	}
	return e
}

// run reads journald lines from r until EOF or ctx ends, shipping as it goes. It returns
// once the reader is exhausted and a final delivery was attempted.
func (s *shipper) run(ctx context.Context, r io.Reader) {
	in := make(chan *entry, 256)
	go func() {
		defer close(in)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			if e := s.parse(sc.Bytes()); e != nil {
				select {
				case in <- e:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	var pending []*entry
	var backoff time.Duration
	var nextTry time.Time
	consecutive := 0
	ticker := time.NewTicker(s.flush)
	defer ticker.Stop()

	deliver := func() {
		for len(pending) > 0 {
			if !nextTry.IsZero() && time.Now().Before(nextTry) {
				return
			}
			n := len(pending)
			if n > s.batch {
				n = s.batch
			}
			if err := s.send(ctx, pending[:n]); err != nil {
				s.failures++
				consecutive++
				if backoff == 0 {
					backoff = time.Second
				} else if backoff < maxBackoff {
					backoff *= 2
				}
				nextTry = time.Now().Add(backoff)
				// Spaced by time rather than by send count: the old rule ("the first and
				// every tenth") made the volume a function of the retry cadence, which the
				// backoff itself is already changing underneath it.
				if rep := s.fails.Fail(err.Error()); rep.Say {
					s.log("❌ send failed (%d in a row over %s, %d lines waiting, retry in %s): %v",
						rep.N, rep.Since.Round(time.Second), len(pending), backoff, err)
				}
				return
			}
			if n, since, ok := s.fails.Recovered(); ok {
				s.log("✅ recovered after %d failed sends over %s", n, since.Round(time.Second))
			}
			consecutive, backoff, nextTry = 0, 0, time.Time{}
			s.sent += uint64(n)
			s.saveCursor(pending[n-1].cursor)
			pending = pending[n:]
		}
	}

	for {
		select {
		case e, ok := <-in:
			if !ok {
				deliver()
				return
			}
			pending = append(pending, e)
			if len(pending) > s.maxBuffer {
				// The intake has been unreachable long enough that memory would grow without
				// bound; the oldest lines go, and the count says how many. Dropping the
				// newest instead would hide the most recent state, which is the one that
				// explains an incident.
				over := len(pending) - s.maxBuffer
				pending = pending[over:]
				s.dropped += uint64(over)
			}
			if len(pending) >= s.batch {
				deliver()
			}
		case <-ticker.C:
			deliver()
		case <-ctx.Done():
			// One last attempt with whatever is pending, on a fresh context: the parent's
			// is the one that just ended.
			flushCtx, cancel := context.WithTimeout(context.Background(), sendTimeout)
			if len(pending) > 0 {
				if err := s.send(flushCtx, pending); err == nil {
					s.sent += uint64(len(pending))
					s.saveCursor(pending[len(pending)-1].cursor)
				}
			}
			cancel()
			return
		}
	}
}

// send posts one batch. Anything but 202 is a failure with the start of the body in the
// error, so an invalid key reads as such.
func (s *shipper) send(ctx context.Context, batch []*entry) error {
	body, err := s.encodeNewRelic(batch)
	if err != nil {
		return err
	}
	return s.post(ctx, body)
}

// The New Relic Log API's detailed shape: one block of lines under a common attribute set. The
// host, the source and the box's own tags go in the common block rather than onto every line,
// for the same reason the metrics push does it: repetition is what an ingest budget is spent on.
type nrLogBlock struct {
	Common nrLogCommon `json:"common"`
	Logs   []nrLog     `json:"logs"`
}

type nrLogCommon struct {
	Attributes map[string]string `json:"attributes,omitempty"`
}

type nrLog struct {
	Timestamp  int64             `json:"timestamp"`
	Message    string            `json:"message"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// encodeNewRelic builds the same lines in New Relic's shape. Status becomes level, which is the
// attribute its log UI reads for severity; service and the line's own tags stay per line since
// they differ within a batch.
func (s *shipper) encodeNewRelic(batch []*entry) ([]byte, error) {
	common := map[string]string{"hostname": s.host, "source": "journald"}
	for _, t := range s.baseTags {
		if k, v, ok := strings.Cut(t, ":"); ok {
			common[k] = v
		}
	}
	logs := make([]nrLog, len(batch))
	for i, e := range batch {
		attrs := map[string]string{"service": e.service}
		if e.status != "" {
			attrs["level"] = e.status
		}
		for _, t := range e.tags {
			if k, v, ok := strings.Cut(t, ":"); ok {
				attrs[k] = v
			}
		}
		logs[i] = nrLog{Timestamp: e.ts, Message: e.message, Attributes: attrs}
	}
	return json.Marshal([]nrLogBlock{{Common: nrLogCommon{Attributes: common}, Logs: logs}})
}

// post ships one encoded body to one intake.
func (s *shipper) post(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Api-Key", s.apiKey)
	useragent.Set(req)
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("newrelic answered %d: %s", res.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// saveCursor persists the last accepted cursor atomically. A failure is logged and
// otherwise ignored: losing the cursor costs a gap on the next restart, not the stream.
func (s *shipper) saveCursor(cursor string) {
	if s.cursorPath == "" || cursor == "" {
		return
	}
	tmp := s.cursorPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(cursor), 0o600); err != nil {
		s.log("cursor: %v", err)
		return
	}
	if err := os.Rename(tmp, s.cursorPath); err != nil {
		s.log("cursor: %v", err)
	}
}

// loadCursor reads the saved cursor, empty when there is none.
func loadCursor(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// journalArgs is the journalctl invocation: JSON, every field in full (-a, or long ones come
// back null), quiet, following. With a cursor it resumes after it; without one it starts at
// the present rather than replaying the whole journal into the intake on first boot.
func journalArgs(cursor string) []string {
	args := []string{"-o", "json", "-a", "-q", "-f"}
	if cursor != "" {
		return append(args, "--after-cursor="+cursor)
	}
	return append(args, "-n", "0")
}

// ensureDir creates the cursor file's directory if the path names one.
func ensureDir(path string) error {
	if path == "" {
		return nil
	}
	return os.MkdirAll(filepath.Dir(path), 0o750)
}

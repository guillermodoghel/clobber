// Command clobberlogs forwards a cell box's journald stream to New Relic's Log API, with
// no agent on the box. It follows journalctl for the whole system journal, keeps the lines
// from the cell's units, systemd's own messages about those units (exits, kills, restarts)
// and the kernel (the OOM killer's verdicts), batches them and POSTs them with the same API
// key the cell pushes its metrics with. A cursor file makes it resume where it stopped, so
// the lines a box wrote just before a reboot arrive after it.
//
// It is a static binary plus one journalctl child, about 15 MiB together, which is the whole
// reason it exists instead of a vendor agent on a 1 GiB box.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

// quickExit is how soon a journalctl death after start counts as "the cursor is bad" rather
// than "the box is going down". A stale cursor (journal vacuumed past it) fails instantly.
const quickExit = 5 * time.Second

func main() {
	var (
		nrRegion   = flag.String("newrelic-region", "", "New Relic data centre: eu, or empty for US")
		units      = flag.String("units", "clobberd,clobbersim,soladad,cloudflared", "systemd units to forward, comma separated, .service implied")
		kernel     = flag.Bool("kernel", true, "forward kernel messages (the OOM killer lives there)")
		host       = flag.String("host", "", "hostname to file the logs under; defaults to the OS hostname")
		tags       = flag.String("tags", "", "extra attributes, comma separated k:v (cell:sandbox-1,env:sandbox)")
		cursorPath = flag.String("cursor", "/var/lib/clobberlogs/cursor", "cursor file for resuming; empty disables")
		journalctl = flag.String("journalctl", "journalctl", "journalctl executable")
		flush      = flag.Duration("flush", defaultFlush, "how long a partial batch waits before it ships")
		batch      = flag.Int("batch", defaultBatch, "lines per request")
		maxBuffer  = flag.Int("max-buffer", defaultMaxBuffer, "lines held while the intake is unreachable; the oldest are dropped past this")
		showVer    = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("clobberlogs", version)
		return
	}
	key := os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY")
	if key == "" {
		fmt.Fprintln(os.Stderr, "clobberlogs: CLOBBER_NEWRELIC_LICENSE_KEY is not set")
		os.Exit(2)
	}
	nrHost := "log-api.newrelic.com"
	if *nrRegion == "eu" {
		nrHost = "log-api.eu.newrelic.com"
	}

	if *host == "" {
		*host, _ = os.Hostname()
	}
	s := &shipper{
		endpoint:   "https://" + nrHost + "/log/v1",
		apiKey:     key,
		client:     &http.Client{Timeout: sendTimeout},
		host:       *host,
		units:      unitSet(*units),
		kernel:     *kernel,
		batch:      *batch,
		flush:      *flush,
		maxBuffer:  *maxBuffer,
		cursorPath: *cursorPath,
		logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "clobberlogs: "+format+"\n", args...)
		},
	}
	for _, t := range strings.Split(*tags, ",") {
		if t = strings.TrimSpace(t); t != "" {
			s.baseTags = append(s.baseTags, t)
		}
	}
	if err := ensureDir(s.cursorPath); err != nil {
		fmt.Fprintf(os.Stderr, "clobberlogs: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		s.log("🛑 stopping")
		cancel()
	}()

	fmt.Fprintf(os.Stderr, "clobberlogs: 📤 %s forwarding %s%s from %s to %s as host %s, tags %v\n",
		version, *units, map[bool]string{true: " and the kernel", false: ""}[*kernel],
		*journalctl, s.endpoint, s.host, s.baseTags)
	if err := follow(ctx, s, *journalctl); err != nil {
		fmt.Fprintf(os.Stderr, "clobberlogs: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "clobberlogs: ✅ exit, sent %d, dropped %d, failed sends %d\n", s.sent, s.dropped, s.failures)
}

func unitSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, u := range strings.Split(list, ",") {
		if u = strings.TrimSpace(u); u != "" {
			if !strings.Contains(u, ".") {
				u += ".service"
			}
			set[u] = true
		}
	}
	return set
}

// follow runs journalctl and ships its output until ctx ends. A journalctl that exits on its
// own (journald restart, a stale cursor) is restarted after a short pause; a stale cursor is
// recognised by a quick exit right after resuming from one, and is discarded so the next
// attempt starts from the present instead of failing forever.
func follow(ctx context.Context, s *shipper, journalctl string) error {
	for {
		cursor := loadCursor(s.cursorPath)
		cmd := exec.CommandContext(ctx, journalctl, journalArgs(cursor)...)
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		started := time.Now()
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("starting %s: %w", journalctl, err)
		}
		if cursor != "" {
			s.log("📖 resuming after the saved cursor")
		}
		s.run(ctx, out)
		waitErr := cmd.Wait()
		if ctx.Err() != nil {
			return nil
		}
		if waitErr != nil && cursor != "" && time.Since(started) < quickExit {
			s.log("⚠️ journalctl refused the saved cursor (%v); starting from the present", waitErr)
			_ = os.Remove(s.cursorPath)
		} else if waitErr != nil {
			var exit *exec.ExitError
			if errors.As(waitErr, &exit) {
				s.log("⚠️ journalctl exited (%v); restarting", waitErr)
			}
		} else {
			s.log("⚠️ journalctl ended; restarting")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

package main

import (
	"os"
	"strings"
	"syscall"

	"github.com/clobberhq/clobber/internal/clog"
)

// The cell's two long processes, as routines: coming up, and going down.
//
// Everything else in this binary that repeats declares itself where it lives (the snapshot
// cadence in gateway/cell.go, the shipper in journal/ship, retention in store). These two are
// different in kind: they run exactly once each, they are the two an operator is watching in a
// terminal while they happen, and until now neither had a shape. A boot was twenty unrelated
// "X on" lines in whatever order the code happened to reach them, with nothing saying how many
// were still to come or whether the box was nearly serving; a stop was four lines and a silence
// that could be either a slow snapshot or a process that was never going to exit (KNOWN-ISSUES
// 16, where three of four stops one night were killed at the systemd timeout).
//
// So each is a bracket: a line that says what is about to happen, a numbered step per subsystem,
// and a line that says it finished with the total. The steps are a FIXED list rather than a count
// of what this box happens to have configured, because two boots then read the same: an operator
// who knows the feed is step 13 can see at a glance that a box which reached 13/16 got past it.
// A subsystem that is off logs its step at debug and still advances the counter, exactly as a
// retention sweep that deleted nothing does (internal/clog/routine.go).

// bootSteps is the whole choreography of a cell coming up, in the order run() reaches them.
// Everything a client could wait on comes first and the followers come last, behind a door
// that is already open (CLO-157: a gateway deploy is the one window a client still notices,
// and the shipper's claim of its epoch and the projector's first pass used to sit inside it):
//
//	 1 recover     the journal replayed into the engine, and where this cell is coming from
//	 2 traces      spans on the request path and one per background pass
//	 3 runtime     the Go runtime family, on the export cadence
//	 4 snapshots   the snapshot cadence
//	 5 clock       the engine's clock, the only way time enters the state machine
//	 6 bootstrap   the first tenant, and the one key that is ever printed to stdout
//	 7 tokens      the feed token secret, which decides whether minting is served or 501
//	 8 admin       the operator surface
//	 9 feed        the WebSocket feed's own listener
//	10 router      the router-fed mTLS listener, the cell's second front door
//	11 export      the metrics push, no agent on the box
//	12 listeners   the public listener accepts, which is the moment the cell is a cell; the
//	               line carries boot_ms, the time a restart kept the door closed
//	13 ship        the bucket, and the epoch this cell claimed in it
//	14 projection  the projector following its own journal into Postgres
//	15 retention   what bounds the projection's history
//	16 serving     the webhook dispatcher draining the durable retry queue, and the boot is done
const bootSteps = 16

// drainSteps is the stop, and the reason it has four rather than the three the drain path itself
// writes: the shipper's final pass runs in a defer, so it happens AFTER the journal is closed,
// and the closing line is registered as the first defer in run() so that it is genuinely the last
// thing the process says.
//
//	1 listeners  no new connections, in-flight requests finished
//	2 journal    the shutdown snapshot and the final fsync
//	3 flush      the shipper's last pass, so the bucket's epoch ends on that snapshot
//	4 done       the process is stopping, with what the whole stop cost
const drainSteps = 4

func bootRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "boot",
		Steps: bootSteps,
		Mark:  "🚀",
		Glyphs: map[string]string{
			"recover":    "🧭",
			"traces":     "🔭",
			"runtime":    "📈",
			"snapshots":  "📸",
			"clock":      "⏱️",
			"ship":       "📤",
			"bootstrap":  "🔑",
			"listeners":  "🚪",
			"projection": "🗄️",
			"retention":  "🧹",
			"webhooks":   "🪝",
			"tokens":     "🎟️",
			"admin":      "🔧",
			"feed":       "📡",
			"router":     "🔐",
			"export":     "📮",
		},
		Log: lg,
	}
}

func drainRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "drain",
		Steps: drainSteps,
		Mark:  "🛑",
		Glyphs: map[string]string{
			"listeners": "🚪",
			"journal":   "💾",
			"flush":     "📤",
		},
		Log: lg,
	}
}

// signalTrigger is the word the stop's trigger field carries. Go's String() gives the English
// name ("terminated", "interrupt"), and the word an operator greps for, builds a facet on and
// reads in a runbook is the signal's own: sigterm.
func signalTrigger(sig os.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "sigterm"
	case syscall.SIGINT:
		return "sigint"
	}
	return strings.ToLower(sig.String())
}

// The same bracket around the process that holds three processes. -all-in-one is what a signup
// gets and what the quickstart runs against, so its boot is the one a person watches most often,
// and until now it wrote three lines out of seven things it does.
//
//	1 certs         the cell CA and the leaves the router and the cell present to each other
//	2 controlplane  in-process, memory store, tokens minted and printed
//	3 cell          the cell's own boot bracket nests inside this step
//	4 register      the cell given a row in the control plane, the way an operator would
//	5 loops         the scraper, the migration scheduler and the rebalancer
//	6 bootstrap     the first environment placed, and the key that is printed once
//	7 router        the public listener, which is the moment the address in the quickstart works
const allInOneBootSteps = 7

// The stop, in the reverse order, each step waiting for the one before it:
//
//	1 router        stop accepting proxied requests
//	2 cell          the cell's own drain bracket nests inside this step
//	3 controlplane  nothing needs it once the cell is closed
//	4 done          the process is stopping, with what the whole stop cost
const allInOneDrainSteps = 4

func allInOneBootRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "all-in-one",
		Steps: allInOneBootSteps,
		Mark:  "🧩",
		Glyphs: map[string]string{
			"certs":        "📜",
			"controlplane": "🎛️",
			"cell":         "🧱",
			"register":     "📇",
			"loops":        "🔁",
			"bootstrap":    "🔑",
		},
		Log: lg,
	}
}

func allInOneDrainRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "all-in-one-drain",
		Steps: allInOneDrainSteps,
		Mark:  "🛑",
		Glyphs: map[string]string{
			"router":       "🚪",
			"cell":         "🧱",
			"controlplane": "🎛️",
		},
		Log: lg,
	}
}

// The control plane alone (-mode controlplane), which is how it runs in production: the same
// bracket, three steps.
//
//	1 store    memory, or Postgres under the controlplane schema
//	2 loops    the scraper, the migration scheduler and the rebalancer, with the mode that
//	           decides whether the rebalancer only shadows or actually moves tenants
//	3 serving  the API the dashboard and every router read
const cpBootSteps = 3

// The stop: two steps, because a control plane holds no journal and nothing to flush.
const cpDrainSteps = 2

func cpBootRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:   "controlplane-boot",
		Steps:  cpBootSteps,
		Mark:   "🎛️",
		Glyphs: map[string]string{"store": "🗄️", "loops": "🔁"},
		Log:    lg,
	}
}

func cpDrainRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:   "controlplane-drain",
		Steps:  cpDrainSteps,
		Mark:   "🛑",
		Glyphs: map[string]string{"listeners": "🚪"},
		Log:    lg,
	}
}

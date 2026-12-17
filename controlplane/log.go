package controlplane

import (
	"sync/atomic"

	"github.com/clobberhq/clobber/internal/clog"
)

// The control plane had no log at all. It recorded migration steps into migration_steps rows,
// which is the right place to read them afterwards and the wrong place to watch them from: a
// maintenance window is watched in a terminal, and until now the ten steps of a migration went
// past in complete silence. The same pattern journal and journal/ship already use, for the same
// reason.

// logger is where this package's lines go. Nil until composition sets one, so tests and offline
// drills stay silent unless they ask not to.
var logger atomic.Pointer[clog.Logger]

// SetLogger points the control plane's lines at a logger. Composition only, before serving.
func SetLogger(l clog.Logger) {
	c := l.Component("controlplane")
	logger.Store(&c)
}

func log() clog.Logger {
	if p := logger.Load(); p != nil {
		return *p
	}
	return clog.Logger{}
}

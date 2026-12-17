package main

import (
	"fmt"
	"net"
	"os"
	"strconv"
)

// The gateway's listeners under systemd socket activation (CLO-157). On the box the four
// sockets a client can reach (the public REST, the loopback admin, the loopback feed and the
// router's mTLS back door) are systemd's, held by clobber-gateway.socket, and passed to this
// process on descriptors 3 to 6 in the order the unit lists them. The sockets never close
// across a restart of the service: a connection that arrives while no process holds them waits
// in the kernel backlog until the new process accepts it, so a deploy of the door costs the
// connections that arrive during it latency and not a refused connect. That is the same
// mechanism the router took in CLO-156, times four.
//
// Everywhere else (a laptop, a test, -all-in-one, a box whose socket unit is not enabled)
// nothing sets LISTEN_FDS and the gateway binds its -listen flags exactly as it always did.
// The flags stay meaningful under activation too: they still say which surfaces this process
// serves, and each one must be on for the socket that carries it to have an owner.

// gatewaySocketRoles are the four sockets, in the order clobber-gateway.socket lists them and
// therefore the order systemd passes them. The index is the descriptor's offset from
// listenFDStart.
var gatewaySocketRoles = [...]string{"public", "admin", "feed", "router"}

const (
	rolePublic = iota
	roleAdmin
	roleFeed
	roleRouter
)

// listenFDStart is the first descriptor systemd passes to an activated service, fixed at 3 by
// sd_listen_fds(3): 0, 1 and 2 are the standard streams.
const listenFDStart = 3

// inheritedListenFDs is sd_listen_fds(3) reduced to what the gateway needs: the sockets
// systemd passed to THIS process, as files, or nil when it passed none.
//
// LISTEN_PID guards against inheriting the variables rather than the sockets: a child of an
// activated service sees LISTEN_FDS in its environment and no descriptors at all, and would
// otherwise take fds 3 to 6 for listeners, whatever they happened to be. Any count other than
// the four the socket unit holds is an error and not a fallback to binding the flags: a unit
// that grew or lost a ListenStream is a unit whose operator should hear about it, and binding
// a flag underneath a socket systemd holds would be a second door on a different address.
// startFD is the first descriptor to wrap, listenFDStart in production. It is a parameter and
// not the constant because of what os.NewFile does: the *os.File it returns owns that
// descriptor and CLOSES IT from a finalizer once the File becomes unreachable. Wrapping a
// descriptor the caller does not own therefore closes it at some later, unpredictable
// collection, and simply declining to call Close does not prevent that; it only hides when it
// happens. In a test binary fd 3 is typically the runtime's kqueue, and the symptom is the
// runtime dying with "kevent on fd 3 failed with 9" in an unrelated test minutes later
// (CLO-193: the package could not be run twice in one process, and CI failed on a different
// test each time). With the start descriptor as an argument, a test hands in descriptors it
// opened and can close them.
func inheritedListenFDs(getenv func(string) string, pid, startFD int) ([]*os.File, error) {
	n, err := inheritedListenCount(getenv, pid)
	if err != nil || n == 0 {
		return nil, err
	}
	files := make([]*os.File, n)
	for i := range files {
		files[i] = os.NewFile(uintptr(startFD+i), "clobber-gateway.socket:"+gatewaySocketRoles[i])
	}
	return files, nil
}

// inheritedListenCount is every decision inheritedListenFDs makes: how many sockets systemd
// passed to THIS process, zero when it passed none or when the variables were inherited rather
// than the descriptors, and an error when the count is not the one the socket unit holds.
//
// Split out so it can be tested without wrapping a descriptor. That is not a style preference:
// os.NewFile takes ownership of the descriptor and its finalizer closes it at some later
// collection, so a test that called inheritedListenFDs closed fds 3 to 6 of the test binary
// whether or not it called Close, and fd 3 there is the runtime's kqueue. See CLO-193.
func inheritedListenCount(getenv func(string) string, pid int) (int, error) {
	raw := getenv("LISTEN_FDS")
	if raw == "" {
		return 0, nil
	}
	if owner := getenv("LISTEN_PID"); owner != "" && owner != strconv.Itoa(pid) {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("LISTEN_FDS=%q is not a number: %w", raw, err)
	}
	if n != len(gatewaySocketRoles) {
		return 0, fmt.Errorf("LISTEN_FDS=%d: the gateway takes exactly %d sockets from systemd, in the order clobber-gateway.socket lists them (%v)",
			n, len(gatewaySocketRoles), gatewaySocketRoles)
	}
	return n, nil
}

// gatewayListeners is how run gets its four listeners: from the files systemd (or a test)
// handed in, or by binding the flags. A nil files slice means bind.
type gatewayListeners struct {
	files []*os.File
}

// inherited reports whether the sockets came from outside this process.
func (l gatewayListeners) inherited() bool { return l.files != nil }

// listen answers with the listener for role: the inherited socket when there is one, the
// address bound otherwise; and how the boot line should describe it. Under activation a role
// whose flag is off is an error, because the socket systemd holds for it would have nobody
// accepting on it, and the flag's address is not what decides the address any more: the
// socket unit's is.
func (l gatewayListeners) listen(role int, addr string) (net.Listener, string, error) {
	if !l.inherited() {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, "", err
		}
		return ln, ln.Addr().String(), nil
	}
	if addr == "" {
		return nil, "", fmt.Errorf("clobber-gateway.socket passes a %s socket on fd %d but the %s listener is off; every socket the unit holds needs its flag",
			gatewaySocketRoles[role], listenFDStart+role, gatewaySocketRoles[role])
	}
	ln, err := listenerFromFile(l.files[role])
	if err != nil {
		return nil, "", fmt.Errorf("taking the %s socket systemd passed in (fd %d): %w", gatewaySocketRoles[role], listenFDStart+role, err)
	}
	return ln, ln.Addr().String() + " (inherited from systemd)", nil
}

// listenerFromFile turns a descriptor that is already a listening socket into a net.Listener.
// net.FileListener duplicates the descriptor, so the file handed in is this function's to
// close: the listener it returns owns a copy of its own, and closing that copy (which is what
// http.Server.Shutdown does) leaves the socket systemd holds alone.
func listenerFromFile(f *os.File) (net.Listener, error) {
	defer f.Close()
	return net.FileListener(f)
}

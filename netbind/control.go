package netbind

import "syscall"

// ControlFor returns the socket control for sockets created outside
// net.Dialer - a net.ListenConfig, a custom net.Net (pion's ICE and TURN
// sockets) or anything else that takes a syscall.RawConn control. It applies
// the process binding (install) and, when network is not empty, binds the
// socket to that network the same way DialerFor does.
//
// The returned function is safe for concurrent use and reads the binding at
// call time, as Wrap does.
func ControlFor(network string) func(network, address string, c syscall.RawConn) error {
	if network == "" {
		return control
	}
	return func(n, address string, c syscall.RawConn) error {
		if err := control(n, address, c); err != nil {
			return err
		}
		return bindNetwork(network, address, c)
	}
}

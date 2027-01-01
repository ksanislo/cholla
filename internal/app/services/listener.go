package services

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// openListener listens on addr. A socket that systemd has kept from the process before is taken
// over if it has that address, so that no connection is refused during a restart. The config
// alone decides about the address: sockets with another one are closed.
func (s *HTTPService) openListener(ctx context.Context, addr string) (net.Listener, error) {
	var held net.Listener
	for _, ln := range passedListeners() {
		if held == nil && hasAddress(ctx, ln, addr) {
			held = ln
			continue
		}
		s.logger.Info("Not using a socket that systemd passed on, its address is not that of the config", "socket", ln.Addr().String(), "config", addr)
		_ = ln.Close()
	}
	if held != nil {
		return held, nil // systemd still has it
	}
	ln, err := bindListener(ctx, addr)
	if err != nil {
		return nil, err
	}
	if err = keepListener(ln); err != nil {
		s.logger.Warn("Connections will be refused during the next restart", "error", err)
	}
	return ln, nil
}

// hasAddress reports whether ln listens where a new listener for addr would.
func hasAddress(ctx context.Context, ln net.Listener, addr string) bool {
	local, ok := ln.Addr().(*net.TCPAddr)
	host, port, err := net.SplitHostPort(addr)
	if !ok || err != nil || port != strconv.Itoa(local.Port) {
		return false
	}
	if host == "" {
		return local.IP.IsUnspecified()
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		// "Everywhere" is the same socket in both families.
		if a.IP.Equal(local.IP) && a.Zone == local.Zone || a.IP.IsUnspecified() && local.IP.IsUnspecified() {
			return true
		}
	}
	return false
}

// bindListener binds a TCP listener on addr synchronously so that any
// port-in-use error surfaces immediately to the caller. Using ListenConfig
// means the listener also respects context cancellation during startup.
func bindListener(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to bind %s: %w", addr, err)
	}
	return ln, nil
}

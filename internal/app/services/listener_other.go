//go:build !linux

package services

import "net"

func passedListeners() []net.Listener { return nil }

func keepListener(net.Listener) error { return nil }

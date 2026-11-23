package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

func configureDNS(value string) error {
	if value == "" {
		return nil
	}
	address, err := netip.ParseAddr(value)
	if err != nil {
		return fmt.Errorf("QUASAR_DNS_SERVER must be a DNS server IP address: %w", err)
	}
	endpoint := netip.AddrPortFrom(address, 53).String()
	dialer := &net.Dialer{}
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, endpoint)
		},
	}
	return nil
}

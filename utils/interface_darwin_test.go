package utils

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestInterfaceDialer(t *testing.T) {
	if _, err := InterfaceDialer("ew-missing-nic"); err == nil {
		t.Fatal("unexpected fallback")
	}
	dial, err := InterfaceDialer("lo0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, addr := range []string{"localhost:443", "[::1]:443", "example.invalid:443"} {
		if c, err := dial(ctx, "tcp", addr); err == nil {
			c.Close()
			t.Fatal("unexpected resolver fallback", addr)
		}
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := dial(ctx, "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

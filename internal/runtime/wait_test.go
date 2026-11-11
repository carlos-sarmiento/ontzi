package runtime

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// closedAddr returns a loopback address with nothing listening.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func TestWaitTCPStopsWhenVMDies(t *testing.T) {
	addr := closedAddr(t)
	var calls atomic.Int32
	dead := errors.New("runtime: VM x stopped before sshd accepted")
	start := time.Now()
	err := WaitTCP(context.Background(), addr, 2*time.Minute, func(context.Context) error {
		if calls.Add(1) >= 2 {
			return dead
		}
		return nil
	})
	if !errors.Is(err, dead) {
		t.Fatalf("err = %v, want the alive check's error", err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s; a dead VM must not cost the boot timeout", el)
	}
}

func TestWaitTCPTimesOutWhileAlive(t *testing.T) {
	addr := closedAddr(t)
	err := WaitTCP(context.Background(), addr, time.Second, func(context.Context) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "not accepting after") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

func TestWaitTCPAccepts(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if err := WaitTCP(context.Background(), l.Addr().String(), 5*time.Second, func(context.Context) error {
		t.Error("alive check ran although the port accepted")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

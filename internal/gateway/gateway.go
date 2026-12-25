// Package gateway gives programs on this machine a private way into one sandbox.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// loopback is never configurable, because other machines must not reach a sandbox.
const loopback = "127.0.0.1"

const (
	maxConnections = 64
	acceptPause    = 50 * time.Millisecond
)

// Serve passes each connection to connect, which must return when the connection is over.
// It ends when ctx is canceled, after closing every connection.
func Serve(ctx context.Context, listener net.Listener, connect func(ctx context.Context, conn net.Conn)) error {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	defer active.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()

	slots := make(chan struct{}, maxConnections)
	for {
		conn, err := listener.Accept()
		if ctx.Err() != nil {
			if err == nil {
				_ = conn.Close()
			}
			return nil
		}
		if errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("accept connection: %w", err)
		}
		if err != nil {
			// A client that gave up early must not end the gateway, and a lasting problem must not keep it busy.
			select {
			case <-ctx.Done():
			case <-time.After(acceptPause):
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		active.Go(func() {
			defer func() { <-slots }()
			defer func() { _ = conn.Close() }()
			release := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer release()
			connect(ctx, conn)
		})
	}
}

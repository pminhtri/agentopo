package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
)

var errServerNameRead = errors.New("server name read")

// handshakeRecorder records what the TLS parser reads and discards the alert it writes back.
type handshakeRecorder struct {
	net.Conn
	reader io.Reader
	seen   bytes.Buffer
}

func (c *handshakeRecorder) Read(b []byte) (int, error) {
	n, err := c.reader.Read(b)
	c.seen.Write(b[:n])
	return n, err
}

func (c *handshakeRecorder) Write(b []byte) (int, error) {
	return len(b), nil
}

// readServerName returns the requested server name and the raw bytes to replay upstream.
func readServerName(ctx context.Context, conn net.Conn, reader io.Reader) (string, []byte, error) {
	var (
		serverName string
		captured   bool
	)
	recorder := &handshakeRecorder{Conn: conn, reader: reader}
	err := tls.Server(recorder, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
			serverName, captured = info.ServerName, true
			return nil, errServerNameRead
		},
	}).HandshakeContext(ctx)
	if !captured {
		return "", nil, fmt.Errorf("read tls handshake: %w", err)
	}
	return serverName, recorder.seen.Bytes(), nil
}

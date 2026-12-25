package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	connectionsDir = "connections"
	clientKeyFile  = "id_ed25519"
	hostKeyFile    = "host_ed25519"
	portFile       = "port"

	// These ports lie below the ranges that Windows and Linux hand out to outgoing connections.
	firstPort    = 20000
	portCount    = 12000
	portAttempts = 30
)

// Identity stays the same for a project, so that an app needs to be connected only once.
type Identity struct {
	dir string
	// KeyFile is the private key for clients. It never enters a sandbox.
	KeyFile string
	// AuthorizedKey is the public half of KeyFile.
	AuthorizedKey string
	// HostKey is the private key that identifies the sandbox, in PEM format.
	HostKey string
	// Fingerprint identifies HostKey to the user.
	Fingerprint string
}

// OpenIdentity returns the identity of a project folder and creates it on first use.
func OpenIdentity(stateDir, project string) (Identity, error) {
	if strings.TrimSpace(stateDir) == "" {
		return Identity{}, errors.New("state directory is required")
	}
	sum := sha256.Sum256([]byte(project))
	dir := filepath.Join(stateDir, connectionsDir, hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Identity{}, fmt.Errorf("create connection directory: %w", err)
	}
	if err := Protect(dir); err != nil {
		return Identity{}, err
	}
	id := Identity{dir: dir, KeyFile: filepath.Join(dir, clientKeyFile)}
	_, client, err := ensureKey(id.KeyFile)
	if err != nil {
		return Identity{}, err
	}
	hostKey, host, err := ensureKey(filepath.Join(dir, hostKeyFile))
	if err != nil {
		return Identity{}, err
	}
	id.AuthorizedKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(client.PublicKey())))
	id.HostKey, id.Fingerprint = string(hostKey), ssh.FingerprintSHA256(host.PublicKey())
	return id, nil
}

func ensureKey(path string) ([]byte, ssh.Signer, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		data, err = createKey(path)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open SSH key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, nil, fmt.Errorf("read SSH key %s: %w", path, err)
	}
	return data, signer, nil
}

func createKey(path string) ([]byte, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(key, "agentopo")
	if err != nil {
		return nil, err
	}
	data := pem.EncodeToMemory(block)
	return data, os.WriteFile(path, data, 0o600)
}

// Listen opens the project's port, which only this machine can reach.
func (id Identity) Listen(ctx context.Context) (net.Listener, int, error) {
	path := filepath.Join(id.dir, portFile)
	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return id.choosePort(ctx, path)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read port: %w", err)
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || port < firstPort || port >= firstPort+portCount {
		return nil, 0, fmt.Errorf("%s does not contain a valid port", path)
	}
	listener, err := listen(ctx, port)
	if err != nil {
		return nil, 0, fmt.Errorf("port %d is not free; close the other `agentopo open` of this project, or delete %s to choose another port: %w", port, path, err)
	}
	return listener, port, nil
}

func (id Identity) choosePort(ctx context.Context, path string) (net.Listener, int, error) {
	var lastErr error
	for range portAttempts {
		offset, err := rand.Int(rand.Reader, big.NewInt(portCount))
		if err != nil {
			return nil, 0, fmt.Errorf("choose port: %w", err)
		}
		port := firstPort + int(offset.Int64())
		listener, err := listen(ctx, port)
		if err != nil {
			lastErr = err
			continue
		}
		if err := os.WriteFile(path, []byte(strconv.Itoa(port)+"\n"), 0o600); err != nil {
			return nil, 0, errors.Join(fmt.Errorf("save port: %w", err), listener.Close())
		}
		return listener, port, nil
	}
	return nil, 0, fmt.Errorf("find a free port: %w", lastErr)
}

func listen(ctx context.Context, port int) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, "tcp4", net.JoinHostPort(loopback, strconv.Itoa(port)))
}

// Address is where clients connect to.
func Address() string {
	return loopback
}

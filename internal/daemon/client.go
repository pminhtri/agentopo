package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"agentopo/internal/sandbox"
)

const (
	statusTimeout = 5 * time.Second
	startTimeout  = 15 * time.Second
	// startAgain is longer than a second background process waits for the lock of the first.
	startAgain = lockWait + time.Second
	startPoll  = 50 * time.Millisecond

	maxErrorBody = 64 << 10
	// attempts covers a background process that ends by itself while a client asks it.
	attempts = 4
)

// Observer receives what happens while a sandbox opens.
type Observer struct {
	Progress  io.Writer
	OnCreated func(Created)
}

// Client controls the background process of one state directory.
type Client struct {
	stateDir string
	version  string
	start    func(stateDir string) error
	http     *http.Client
}

// NewClient returns a Client that uses start, usually Start, when no background process is running.
func NewClient(stateDir, version string, start func(stateDir string) error) *Client {
	return &Client{stateDir: stateDir, version: version, start: start, http: &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath(stateDir))
		},
	}}}
}

// Status returns ErrNotRunning when there is no background process, and never starts one.
func (c *Client) Status(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		var status Status
		err := c.call(ctx, http.MethodGet, "/v1/status", nil, &status)
		if !errors.Is(err, errLost) || attempt == attempts {
			return status, err
		}
		time.Sleep(startPoll)
	}
}

// Open starts a sandbox and returns when SSH clients can connect. The sandbox then stays open.
// Without access, the sandbox is already gone, and Closed tells why.
func (c *Client) Open(ctx context.Context, req OpenRequest, observer Observer) (*sandbox.AccessInfo, Closed, error) {
	return c.enter(ctx, "/v1/sessions", req, observer)
}

// Resume is Open for an earlier session.
func (c *Client) Resume(ctx context.Context, sessionID string, req ResumeRequest, observer Observer) (*sandbox.AccessInfo, Closed, error) {
	return c.enter(ctx, "/v1/sessions/"+url.PathEscape(sessionID)+"/resume", req, observer)
}

// Close ends a sandbox and waits for its changes. It returns ErrNotOpen for a session of another process.
func (c *Client) Close(ctx context.Context, sessionID string) (Closed, error) {
	var out outcome
	if err := c.call(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(sessionID)+"/close", nil, &out); err != nil {
		return Closed{}, err
	}
	return out.closed(), nil
}

// Shutdown ends the background process. Unless closeAll is set, it returns ErrSessionsOpen when that would close sandboxes.
func (c *Client) Shutdown(ctx context.Context, closeAll bool) ([]Closed, error) {
	var answer shutdownReply
	if err := c.call(ctx, http.MethodPost, "/v1/shutdown", shutdownRequest{Close: closeAll}, &answer); err != nil {
		return nil, err
	}
	closed := make([]Closed, 0, len(answer.Closed))
	for _, out := range answer.Closed {
		closed = append(closed, out.closed())
	}
	return closed, nil
}

func (c *Client) enter(ctx context.Context, path string, body any, observer Observer) (*sandbox.AccessInfo, Closed, error) {
	res, err := c.request(ctx, path, body)
	if err != nil {
		return nil, Closed{}, err
	}
	defer func() { _ = res.Body.Close() }()

	for dec := json.NewDecoder(res.Body); ; {
		var next reply
		if err := dec.Decode(&next); err != nil {
			if ctx.Err() != nil {
				return nil, Closed{}, ctx.Err()
			}
			return nil, Closed{}, fmt.Errorf("the background process ended while the sandbox was opening; see %s: %w", LogFile(c.stateDir), err)
		}
		switch {
		case next.Ready != nil:
			return next.Ready, Closed{}, nil
		case next.Ended != nil:
			return nil, next.Ended.closed(), nil
		case next.Created != nil && observer.OnCreated != nil:
			observer.OnCreated(*next.Created)
		case next.Progress != nil && observer.Progress != nil:
			if _, err := observer.Progress.Write(next.Progress); err != nil {
				return nil, Closed{}, fmt.Errorf("show progress: %w", err)
			}
		default:
		}
	}
}

// request starts the background process if needed. It asks again only when nothing can have happened yet.
func (c *Client) request(ctx context.Context, path string, body any) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		if err := c.ensure(ctx); err != nil {
			return nil, err
		}
		res, err := c.send(ctx, http.MethodPost, path, body)
		ended := errors.Is(err, ErrNotRunning) || errors.Is(err, errClosing) || errors.Is(err, errLost)
		if !ended || attempt == attempts {
			return res, err
		}
	}
}

// ensure returns when a background process of this agentopo version accepts sessions.
func (c *Client) ensure(ctx context.Context) error {
	var started time.Time
	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); {
		status, err := c.Status(ctx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, ErrNotRunning):
			if time.Since(started) > startAgain {
				if err := c.start(c.stateDir); err != nil {
					return err
				}
				started = time.Now()
			}
		case err != nil:
			return err
		case status.Closing:
		case status.Version == c.version:
			return nil
		case len(status.Sessions) > 0:
			return fmt.Errorf("another version of agentopo (%s) has %d sandbox(es) open in the background; close them first with: agentopo daemon stop --close", status.Version, len(status.Sessions))
		default:
			// A session that starts right now makes this fail, and the next round reports it.
			if _, err := c.Shutdown(ctx, false); err != nil && !errors.Is(err, ErrSessionsOpen) && !errors.Is(err, ErrNotRunning) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(startPoll):
		}
	}
	return fmt.Errorf("the background process did not start; see %s, or use --foreground", LogFile(c.stateDir))
}

func (c *Client) call(ctx context.Context, method, path string, body, into any) error {
	res, err := c.send(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		return fmt.Errorf("read the answer of the background process: %w", err)
	}
	return nil
}

// send returns a successful response, whose body the caller closes.
func (c *Client) send(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var content bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&content).Encode(body); err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agentopo"+path, &content)
	if err != nil {
		return nil, fmt.Errorf("ask the background process: %w", err)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ask the background process: %w", err)
		}
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
			return nil, fmt.Errorf("%w: %w", ErrNotRunning, err)
		}
		return nil, fmt.Errorf("%w: %w", errLost, err)
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusServiceUnavailable:
		return nil, errClosing
	case http.StatusConflict:
		return nil, ErrSessionsOpen
	default:
	}
	var answer errorReply
	if err := json.NewDecoder(io.LimitReader(res.Body, maxErrorBody)).Decode(&answer); err != nil || answer.Error == "" {
		return nil, fmt.Errorf("the background process answered %s", res.Status)
	}
	if res.StatusCode == http.StatusNotFound {
		return nil, ErrNotOpen
	}
	return nil, errors.New(answer.Error)
}

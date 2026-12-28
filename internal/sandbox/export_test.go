package sandbox

import (
	"context"
	"errors"
)

// AwaitEndedStream waits for a recorder whose stream has begun and already ended with the given cause.
func AwaitEndedStream(ctx context.Context, cause error) error {
	r := &recorder{ready: make(chan struct{}), done: make(chan error, 1)}
	close(r.ready)
	r.done <- cause
	if err := r.awaitReady(ctx); err != nil {
		return err
	}
	if len(r.done) != 1 {
		return errors.New("nobody else will learn that the stream has ended")
	}
	return nil
}

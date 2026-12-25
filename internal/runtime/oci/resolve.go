package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"agentopo/internal/config"
)

// Resolver selects and verifies reachability of a container runtime backend.
type Resolver struct {
	dialects  []Dialect
	newRunner func(binary string) Runner
}

// NewResolver returns a Resolver for all supported engines.
func NewResolver() *Resolver {
	return NewCustomResolver(NewExecRunner, Dialects()...)
}

// NewCustomResolver returns a Resolver that tries the given dialects in order.
func NewCustomResolver(newRunner func(binary string) Runner, dialects ...Dialect) *Resolver {
	return &Resolver{dialects: dialects, newRunner: newRunner}
}

// Resolve returns the requested engine, or the first reachable one for config.RuntimeAuto.
func (r *Resolver) Resolve(ctx context.Context, backend config.RuntimeBackend, progress io.Writer) (*Engine, error) {
	var (
		tried []string
		errs  []error
	)
	for _, dialect := range r.dialects {
		if backend != config.RuntimeAuto && backend != dialect.Backend {
			continue
		}

		engine := NewEngine(dialect, WithRunner(r.newRunner(dialect.DefaultBinary)), WithProgressWriter(progress))
		err := engine.Ping(ctx)
		if err == nil {
			return engine, nil
		}
		if backend != config.RuntimeAuto {
			return nil, err
		}
		tried = append(tried, engine.Name())
		errs = append(errs, fmt.Errorf("  - %w", err))
	}

	if len(errs) == 0 {
		return nil, fmt.Errorf("unsupported runtime %q", backend)
	}
	return nil, fmt.Errorf("no reachable container runtime found (tried %s):\n%w", strings.Join(tried, " and "), errors.Join(errs...))
}

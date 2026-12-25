package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"

	"agentopo/internal/config"
	"agentopo/internal/runtime"
)

const (
	agentImage = "agentopo-agent-"
	agentBase  = "agentopo-agent-base"
)

//go:embed workbench.Containerfile
var workbenchRecipe []byte

// ensureWorkbench names the image after its recipe, so a new recipe gives a new image.
func (e *Engine) ensureWorkbench(ctx context.Context) (string, error) {
	name := config.WorkbenchImage + ":" + digest(workbenchRecipe)
	if _, err := e.runner.RunOutput(ctx, "image", "inspect", name); err == nil {
		return name, nil
	}
	return name, e.build(ctx, name, "the image "+config.WorkbenchImage, workbenchRecipe)
}

// PrepareAgent adds an agent to an image and returns the name of the result.
// The agent is installed in its own builder, so no code from the base image runs outside a sandbox.
func (e *Engine) PrepareAgent(ctx context.Context, agent runtime.AgentImage) (string, error) {
	base, err := e.ensureImage(ctx, agent.Base)
	if err != nil {
		return "", err
	}
	baseID, err := e.runner.RunOutput(ctx, "image", "inspect", "--format", "{{.Id}}", base)
	if err != nil {
		return "", fmt.Errorf("inspect image %q: %w", base, err)
	}
	plain := agentBase + ":" + digest(bytes.TrimSpace(baseID))
	recipe := []byte(strings.Join([]string{
		"FROM " + agent.Builder + " AS agent",
		"ENV PREFIX=" + runtime.AgentDir,
		`RUN set -eu; mkdir -p "$PREFIX/bin"; ` + agent.Install,
		"FROM " + plain,
		"COPY --from=agent " + runtime.AgentDir + " " + runtime.AgentDir,
		"ENV PATH=" + runtime.AgentDir + "/bin:${PATH:-/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin}",
		"",
	}, "\n"))
	// The recipe contains the ID of the base image, because a tag such as "latest" can move to another one.
	name := agentImage + agent.Name + ":" + digest(recipe)
	var args []string
	if agent.Fresh {
		args = []string{"--no-cache"}
	} else if _, err := e.runner.RunOutput(ctx, "image", "inspect", name); err == nil {
		return name, nil
	}
	if err := e.dropTriggers(ctx, base, plain); err != nil {
		return "", err
	}
	defer e.quietly(ctx, "image", "rm", plain)
	return name, e.build(ctx, name, "an image with "+agent.Name+" "+agent.Version, recipe, args...)
}

// dropTriggers copies an image without its ONBUILD instructions, which would run outside a sandbox in our build.
// Inspecting them first is not enough, because Podman does not show them.
func (e *Engine) dropTriggers(ctx context.Context, image, name string) error {
	out, err := e.runner.RunOutput(ctx, "container", "create", "--network", noNetwork, image, "true")
	if err != nil {
		return fmt.Errorf("prepare image %q: %w", image, err)
	}
	id := strings.TrimSpace(string(out))
	defer e.quietly(ctx, "container", "rm", id)
	args := append([]string{"container", "commit"}, e.dialect.CommitArgs...)
	if _, err := e.runner.RunOutput(ctx, append(args, id, name)...); err != nil {
		return fmt.Errorf("prepare image %q: %w", image, err)
	}
	return nil
}

// quietly removes something temporary. What is left behind only takes space.
func (e *Engine) quietly(ctx context.Context, args ...string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_, _ = e.runner.RunOutput(ctx, args...)
}

func (e *Engine) build(ctx context.Context, name, description string, recipe []byte, args ...string) error {
	if e.progress != nil {
		_, _ = fmt.Fprintf(e.progress, "[agentopo] (%s) building %s; this happens once and can take a few minutes...\n", e.dialect.Backend, description)
	}
	var output bytes.Buffer
	streams := runtime.IOStreams{Stdin: bytes.NewReader(recipe), Stdout: &output, Stderr: &output}
	full := append([]string{"image", "build", "--tag", name}, args...)
	if err := e.runner.RunAttached(ctx, streams, append(full, "-")...); err != nil {
		return fmt.Errorf("build %s: %w:\n%s", description, err, lastBytes(output.Bytes(), 2000))
	}
	return nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func lastBytes(b []byte, n int) []byte {
	return b[max(0, len(b)-n):]
}

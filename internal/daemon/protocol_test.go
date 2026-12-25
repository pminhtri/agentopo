package daemon_test

import (
	"encoding/json"
	"testing"

	"agentopo/internal/config"
	"agentopo/internal/daemon"
)

// No file can hold this permission, so only the request itself can bring it to the background process.
func TestOpenRequestCarriesThePermissionOfTheUser(t *testing.T) {
	t.Parallel()

	sent := daemon.OpenRequest{Config: config.Default()}
	sent.Config.Network.AllowAll, sent.Config.Network.AllowGroups = true, []string{"npm"}
	data, err := json.Marshal(sent)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var received daemon.OpenRequest
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if network := received.Config.Network; !network.AllowAll || len(network.AllowGroups) != 1 {
		t.Errorf("received = %+v", network)
	}
}

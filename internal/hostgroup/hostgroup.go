// Package hostgroup names the hosts of common tasks, such as installing packages, as data.
package hostgroup

import (
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"agentopo/internal/catalog"
	"agentopo/internal/egress"
)

// UserFolder holds the user's own groups in the state directory.
const UserFolder = "host-groups"

// builtIn holds one file for each group, in the same format as UserFolder.
//
//go:embed catalog/*.yaml
var builtIn embed.FS

// Group lists the exact hosts that a task needs.
type Group struct {
	Hosts []string `yaml:"hosts"`
}

// Check reports hosts that the egress proxy would refuse.
func (g Group) Check() error {
	if len(g.Hosts) == 0 {
		return errors.New("hosts must list at least one name")
	}
	_, err := egress.NewPolicy(g.Hosts)
	return err
}

// Catalog holds groups by name.
type Catalog map[string]Group

// Load returns the built-in groups together with those from UserFolder in stateDir, which win.
func Load(stateDir string) (Catalog, error) {
	groups, err := catalog.Load[Group](builtIn, "catalog")
	if err != nil {
		return nil, fmt.Errorf("built-in host groups: %w", err)
	}
	own, err := catalog.Load[Group](os.DirFS(stateDir), UserFolder)
	if err != nil {
		return nil, fmt.Errorf("host groups in %s: %w", filepath.Join(stateDir, UserFolder), err)
	}
	maps.Copy(groups, own)
	return groups, nil
}

// Hosts returns every host of the named groups once.
func (c Catalog) Hosts(names []string) ([]string, error) {
	var hosts []string
	for _, name := range names {
		group, ok := c[name]
		if !ok {
			return nil, fmt.Errorf("unknown host group %q (known: %s; add others to the folder %s in the agentopo state directory)",
				name, catalog.Names(c), UserFolder)
		}
		hosts = append(hosts, group.Hosts...)
	}
	slices.Sort(hosts)
	return slices.Compact(hosts), nil
}

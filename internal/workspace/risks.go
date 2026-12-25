package workspace

import (
	"bytes"
	_ "embed"
	"fmt"

	"go.yaml.in/yaml/v3"

	"agentopo/internal/pathrule"
)

//go:embed risks.yaml
var riskList []byte

type risk struct {
	reason string
	rules  pathrule.Rules
}

type risks []risk

func loadRisks(instructions []string) (risks, error) {
	var list []struct {
		Reason string   `yaml:"reason"`
		Paths  []string `yaml:"paths"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(riskList))
	dec.KnownFields(true)
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("read list of risky files: %w", err)
	}
	obeyed, err := pathrule.Compile(instructions)
	if err != nil {
		return nil, fmt.Errorf("instruction files: %w", err)
	}
	out := risks{{"agents on this computer follow it", obeyed}}
	for _, entry := range list {
		rules, err := pathrule.Compile(entry.Paths)
		if err != nil {
			return nil, fmt.Errorf("read list of risky files: %w", err)
		}
		out = append(out, risk{entry.Reason, rules})
	}
	return out, nil
}

// find returns the first reason to look at a file closely, or "".
func (r risks) find(c Change) string {
	if c.Kind == Deleted {
		return ""
	}
	for _, candidate := range r {
		if _, ok := candidate.rules.Match(c.Path); ok {
			return candidate.reason
		}
	}
	if c.Executable {
		return "it is marked as a program"
	}
	return ""
}

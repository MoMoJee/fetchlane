package downloaders

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type Parameter struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Label string `json:"label"`
	Unit  string `json:"unit,omitempty"`
	Min   *int64 `json:"minimum,omitempty"`
	Max   *int64 `json:"maximum,omitempty"`
	RPC   string `json:"-"`
}

type Capability struct {
	Protocols     []string    `json:"protocols"`
	Parameters    []Parameter `json:"parameters"`
	ParameterMode string      `json:"parameter_mode"`
}

func URLCapability() Capability {
	return Capability{Protocols: []string{"http", "https"}, Parameters: []Parameter{}, ParameterMode: "engine_managed"}
}

func (c Capability) Accepts(source Source) bool {
	protocol := source.Kind
	if source.Kind == "url" {
		scheme, _, _ := strings.Cut(source.URL, ":")
		protocol = strings.ToLower(scheme)
	}
	return slices.Contains(c.Protocols, protocol)
}

func (c Capability) RPCOptions(options map[string]json.RawMessage) (map[string]string, error) {
	result := make(map[string]string, len(options))
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		index := slices.IndexFunc(c.Parameters, func(p Parameter) bool { return p.Name == key })
		if index < 0 {
			return nil, fmt.Errorf("parameter %q is not supported", key)
		}
		p := c.Parameters[index]
		raw := strings.TrimSpace(string(options[key]))
		switch p.Type {
		case "integer":
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || (p.Min != nil && n < *p.Min) || (p.Max != nil && n > *p.Max) {
				return nil, fmt.Errorf("parameter %q must be an integer within the advertised range", key)
			}
			raw = strconv.FormatInt(n, 10)
		case "sha256":
			var digest string
			if err := json.Unmarshal(options[key], &digest); err != nil {
				return nil, fmt.Errorf("parameter %q must be a SHA-256 hex string", key)
			}
			decoded, err := hex.DecodeString(digest)
			if err != nil || len(decoded) != 32 {
				return nil, fmt.Errorf("parameter %q must be a SHA-256 hex string", key)
			}
			raw = strings.ToLower(digest)
		case "boolean":
			if raw != "true" && raw != "false" {
				return nil, fmt.Errorf("parameter %q must be a boolean", key)
			}
		default:
			return nil, fmt.Errorf("parameter %q has an unsupported type", key)
		}
		result[p.RPC] = raw
	}
	return result, nil
}

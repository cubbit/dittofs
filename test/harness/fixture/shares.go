package fixture

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// shareFlags are the dfsctl share create flags a shares file may name, each
// with the one of a share's SMB flags it sets: those the suites' shares use.
var shareFlags = map[string]func(*apiv1.SMBShare) *bool{
	"smb-encrypt":                  func(s *apiv1.SMBShare) *bool { return &s.Encrypt },
	"smb-access-based-enumeration": func(s *apiv1.SMBShare) *bool { return &s.AccessBasedEnumeration },
	"smb-continuously-available":   func(s *apiv1.SMBShare) *bool { return &s.ContinuouslyAvailable },
}

// loadShares reads the shares file at path, a list of shares, each with its
// name and the flags dfsctl share create would take for it, true or false by
// the flag's name. It returns the shares' names in the file's order and each
// one's flags by its name. With no path the fixture has the one default share.
func loadShares(path string) ([]string, map[string]apiv1.SMBShare, error) {
	if path == "" {
		return []string{strings.TrimPrefix(Share, "/")}, nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var list []map[string]any
	if err := yaml.Unmarshal(data, &list); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(list) == 0 {
		return nil, nil, fmt.Errorf("%s holds no share", path)
	}
	names, flags := make([]string, len(list)), make(map[string]apiv1.SMBShare, len(list))
	for i, entry := range list {
		name, _ := entry["name"].(string)
		if name == "" {
			return nil, nil, fmt.Errorf("%s: share %d has no name", path, i+1)
		}
		delete(entry, "name")
		var smb apiv1.SMBShare
		for flag, v := range entry {
			field, known := shareFlags[flag]
			if !known {
				return nil, nil, fmt.Errorf("%s: share %s: %s is no flag dt sets", path, name, flag)
			}
			on, ok := v.(bool)
			if !ok {
				return nil, nil, fmt.Errorf("%s: share %s: %s is %v, want true or false", path, name, flag, v)
			}
			*field(&smb) = on
		}
		names[i], flags[name] = name, smb
	}
	return names, flags, nil
}

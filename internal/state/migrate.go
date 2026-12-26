package state

import (
	"fmt"
	"strconv"

	"msw/internal/ytree"
)

// migrations[v] upgrades a state tree from version v to v+1.
var migrations = map[int]func(*ytree.Node) error{}

// migrate upgrades an older state tree in place and rejects one newer than SupportedVersion.
func migrate(t *ytree.Node) error {
	v := 1
	if n := t.Get("version"); n != nil {
		var err error
		if v, err = strconv.Atoi(n.Value); err != nil {
			return fmt.Errorf("invalid state version %q", n.Value)
		}
	}
	if v > SupportedVersion {
		return fmt.Errorf("state version %d is newer than this msw supports (%d); upgrade msw", v, SupportedVersion)
	}
	for ; v < SupportedVersion; v++ {
		m, ok := migrations[v]
		if !ok {
			return fmt.Errorf("no migration from state version %d", v)
		}
		if err := m(t); err != nil {
			return fmt.Errorf("migrate state v%d: %w", v, err)
		}
	}
	return nil
}

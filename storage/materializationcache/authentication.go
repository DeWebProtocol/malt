package materializationcache

import (
	"context"
	"fmt"

	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
)

func (c *Cache) validateAuthenticationRecord(ctx context.Context, record *nodeRecord, ref maltcid.NodeRef) error {
	profile, err := maltcid.Profile(ref.Profile)
	if err != nil {
		return err
	}
	scheme, ok := c.backends[profile.Algorithm].(engine.Profile)
	if !ok {
		return fmt.Errorf("cache VC profile implementation is unavailable")
	}
	if scheme.ProfileID() != ref.Profile {
		return fmt.Errorf("cache VC profile mismatch")
	}
	profiles := engine.NewRegistry()
	if err := profiles.Register(scheme); err != nil {
		return err
	}
	if record.width != profile.Slots {
		return fmt.Errorf("cache typed vector width mismatch")
	}
	return engine.New(profiles).ValidateNode(ctx, ref, record.result())
}

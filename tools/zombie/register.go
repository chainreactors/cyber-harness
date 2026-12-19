package zombie

import (
	"fmt"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/scan/engine"
)

func NewCommand(engines *engine.Set, logger telemetry.Logger, proxy string, events aop.EventPublisher) (coretool.Command, error) {
	if engines == nil || engines.Zombie == nil {
		return coretool.Command{}, fmt.Errorf("zombie engine is unavailable")
	}
	impl := New(engines.Zombie).WithLogger(logger).WithProxy(proxy).WithEvents(events)
	if engines.Resources != nil {
		impl.WithResourceProvider(engines.Resources.ZombieConfig)
	}
	return coretool.Command{
		Name: impl.Name(), Usage: impl.Usage(), QuickReference: impl.QuickReference(),
		DescriptionPath: "cyber://skills/cyber/okf/easm/zombie.md",
		Run:             impl.Run,
	}, nil
}

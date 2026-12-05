package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"

	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

// errExecTransportAbsent is why an execution the exec step runtime started
// stays open on a web that holds no exec transport: its outcome is in the
// pause pod's journal and its stop is a command run in that pod, and both are
// an exec. It is unresolved, never closed: nothing here knows how the command
// ended.
var errExecTransportAbsent = errors.New(
	"the execution was started by the exec step runtime, and this web holds no exec transport to read its journal or stop its command")

// execStartNoticeInterval is how often one such execution is logged. A Run's
// cancellation retries it for as long as it stays open.
const execStartNoticeInterval = 10 * time.Minute

// execStartNotices remembers when each open execution was last logged.
type execStartNotices struct {
	mu   sync.Mutex
	last map[executioncontrol.Identity]time.Time
}

// due reports whether id is to be logged now, and forgets executions not met
// for an interval: they closed, or their Run did.
func (n *execStartNotices) due(id executioncontrol.Identity, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if last, seen := n.last[id]; seen && now.Sub(last) < execStartNoticeInterval {
		return false
	}
	for other, last := range n.last {
		if now.Sub(last) >= execStartNoticeInterval {
			delete(n.last, other)
		}
	}
	if n.last == nil {
		n.last = map[executioncontrol.Identity]time.Time{}
	}
	n.last[id] = now
	return true
}

// SetLogger sets where the output source logs what an operator must act on.
// Without one it logs to the caller's context.
func (s *OutputSource) SetLogger(logger lager.Logger) { s.logger = logger }

// requireExecTransport refuses, as unresolved, to recover or interrupt an
// executing start the exec step runtime made when this web holds no exec
// transport, and says so in the log: the Run's cancellation will retry it for
// ever, and only an operator can change which web meets it.
func (s *OutputSource) requireExecTransport(ctx context.Context, node string, start executioncontrol.Acknowledgement) error {
	if s.executor != nil {
		return nil
	}
	if s.execStarts.due(start.Identity, time.Now()) {
		logger := s.logger
		if logger == nil {
			logger = lagerctx.FromContext(ctx)
		}
		logger.Error("execution-needs-the-exec-step-runtime", errExecTransportAbsent, lager.Data{
			"execution": start.Identity.ExecutionID,
			"fence":     start.Identity.Fence,
			"node":      node,
			"pod-uid":   start.PodUID,
			"remedy": "run the web on the exec step runtime until this Run has closed: only that web can read the " +
				"pause pod's journal or stop its command, and only while the pause pod lives, " +
				pausePodLifetime.String() + " from its start",
		})
	}
	return fmt.Errorf("%w: %w", output.ErrUnresolved, errExecTransportAbsent)
}

package core

// Pass states.
const (
	PassRunning     = "running"
	PassOK          = "ok"
	PassError       = "error"
	PassInterrupted = "interrupted" // CNAF restarted before the pass ended
)

// Pass is one pass of the engine for one master: the steps it went
// through, in order.
type Pass struct {
	ID      string  `json:"id"`
	Master  string  `json:"master"`
	Kind    string  `json:"kind"` // startup or restart
	Started string  `json:"started"`
	Ended   string  `json:"ended,omitempty"`
	State   string  `json:"state"`
	Steps   []Event `json:"steps"`
}

// GroupPasses groups events into passes, newest last, and returns at most
// limit of them. Events outside a pass (engine start, reload) are left out.
// A pass that never ended is running, unless CNAF started again after it,
// in which case it was interrupted.
func GroupPasses(events []Event, limit int) []Pass {
	var passes []*Pass
	byID := map[string]*Pass{}
	for _, e := range events {
		if e.Step == "engine" && e.State == "start" {
			for _, p := range passes {
				if p.State == PassRunning {
					p.State = PassInterrupted
				}
			}
			continue
		}
		if e.Pass == "" {
			continue
		}
		p, ok := byID[e.Pass]
		if !ok {
			p = &Pass{ID: e.Pass, Master: e.Master, Started: e.TS, State: PassRunning, Steps: []Event{}}
			if k := e.Detail["kind"]; k != "" {
				p.Kind = k
			}
			byID[e.Pass] = p
			passes = append(passes, p)
		}
		p.Steps = append(p.Steps, e)
		if e.Step == "pass" && (e.State == "ok" || e.State == "error") {
			p.Ended = e.TS
			p.State = e.State
			if p.State == "ok" {
				// A pass that finished but had a failed container is shown
				// as an error, so it stands out in the list.
				for _, s := range p.Steps {
					if s.Step == "recreate" && s.State == "error" {
						p.State = PassError
						break
					}
				}
			}
		}
	}
	if len(passes) > limit {
		passes = passes[len(passes)-limit:]
	}
	out := make([]Pass, len(passes))
	for i, p := range passes {
		out[i] = *p
	}
	return out
}

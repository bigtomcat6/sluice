package app

import (
	"time"

	"sluice/internal/control"
)

// runtimeImageRefusalsForControl projects the session memory registry into the
// bounded read-only control shape. It never resolves credentials or touches
// durable state.
func runtimeImageRefusalsForControl(d *Dispatcher) func() []control.RuntimeImageRefusal {
	return func() []control.RuntimeImageRefusal {
		observed := d.RuntimeImageRefusals()
		if len(observed) == 0 {
			return []control.RuntimeImageRefusal{}
		}
		out := make([]control.RuntimeImageRefusal, 0, len(observed))
		for _, refusal := range observed {
			out = append(out, control.RuntimeImageRefusal{
				Provider:       refusal.Provider,
				Model:          refusal.Model,
				UpstreamModel:  refusal.UpstreamModel,
				FirstRefusedAt: refusal.FirstRefusedAt.UTC().Format(time.RFC3339Nano),
			})
		}
		return out
	}
}

package credentials

import (
	"reflect"
	"testing"

	"sluice/internal/routepolicy"
)

func TestCandidateCyclicGroupModeInferenceRejectsWithoutMutation(t *testing.T) {
	for _, mutual := range []bool{false, true} {
		t.Run(map[bool]string{false: "self", true: "mutual"}[mutual], func(t *testing.T) {
			current := instanceCandidateBase(t)
			groups := []routepolicy.Group{{ID: "loop", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}}}
			if mutual {
				groups[0].Members[0].Group = "other"
				groups = append(groups, routepolicy.Group{ID: "other", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Group: "loop"}}})
			}
			before := instanceCandidateBase(t)
			_, err := BuildRouterCandidate(current, current.Models, current.Providers, current.Links, nil, &groups, nil)
			if err == nil {
				t.Fatal("cyclic candidate accepted")
			}
			if !reflect.DeepEqual(current, before) {
				t.Fatal("rejected candidate mutated the current document")
			}
		})
	}
}

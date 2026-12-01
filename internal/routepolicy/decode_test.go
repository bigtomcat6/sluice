package routepolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/targetgroup"
)

func TestDecodeCardStrictUnion(t *testing.T) {
	for raw, wantPath := range map[string]string{
		`[{"provider":"a","group":"g"}]`: "route[0]",
		`[{}]`:                           "route[0]",
		`[{"provider":"a","x":1}]`:       "route[0].x",
		`[null]`:                         "route[0]",
	} {
		_, err := DecodeCards(json.RawMessage(raw), "route")
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Path != wantPath {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func TestDecodeGroupKinds(t *testing.T) {
	failoverWithElse := `[{"id":"g1","kind":"failover","members":[{"provider":"a"}],"else":{"provider":"b"}}]`
	if _, err := DecodeGroups(json.RawMessage(failoverWithElse), "groups"); err == nil {
		t.Fatal("failover group with else must be rejected")
	}
	rulesWithoutElse := `[{"id":"g1","kind":"rules","rules":[{"id":"r1","if":"s1","then":{"provider":"a"}}]}]`
	_, err := DecodeGroups(json.RawMessage(rulesWithoutElse), "groups")
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Path != "groups[0].else" {
		t.Fatalf("rules group without else: %v", err)
	}
	rulesWithMembers := `[{"id":"g1","kind":"rules","members":[{"provider":"a"}],"rules":[{"id":"r1","if":"s1","then":{"provider":"a"}}],"else":{"provider":"b"}}]`
	if _, err := DecodeGroups(json.RawMessage(rulesWithMembers), "groups"); err == nil {
		t.Fatal("rules group with members must be rejected")
	}
	unknownKind := `[{"id":"g1","kind":"weighted","members":[{"provider":"a"}]}]`
	_, err = DecodeGroups(json.RawMessage(unknownKind), "groups")
	if !errors.As(err, &ve) || ve.Path != "groups[0].kind" {
		t.Fatalf("unknown kind: %v", err)
	}
}

func TestDecodeScheduleCondition(t *testing.T) {
	raw := `[{"id":"s1","name":"S","timezone":"Asia/Shanghai",
		"when":{"all":[{"weekday":[1]},{"time":{"start":"09:00","end":"10:00","x":1}}]}}]`
	_, err := DecodeSchedules(json.RawMessage(raw), "schedules")
	var ve *targetgroup.ValidationError
	if !errors.As(err, &ve) || ve.Path != "schedules[0].when.all[1].time" {
		t.Fatalf("condition error path: %v", err)
	}
}

func TestDecodeRoundTrip(t *testing.T) {
	raw := json.RawMessage(`{"schedules":[{"id":"dp-peak","name":"DeepSeek 高峰","timezone":"Asia/Shanghai",
		"when":{"all":[{"weekday":[1,2,3,4,5]},{"any":[{"time":{"start":"09:00","end":"12:00"}},{"time":{"start":"14:00","end":"18:00"}}]}]}}],
		"groups":[{"id":"group-1","name":"dp高峰 - Cmd","kind":"rules",
			"rules":[{"id":"r1","if":"dp-peak","then":{"provider":"opendesign2"}}],
			"else":{"provider":"commandcode"}},
			{"id":"od-pair","name":"两个 Open Design","kind":"failover",
			"members":[{"provider":"opendesign"},{"provider":"opendesign2"}]}],
		"route":[{"group":"group-1"},{"provider":"commandcode"},{"provider":"opencode-go"},{"provider":"opendesign"}]}`)

	var doc docWire
	if err := decodeDocWire(raw, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	first, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var again docWire
	if err := decodeDocWire(first, &again); err != nil {
		t.Fatalf("redecode: %v", err)
	}
	second, err := json.Marshal(again)
	if err != nil {
		t.Fatalf("remarshal: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("round trip not byte stable:\nfirst:  %s\nsecond: %s", first, second)
	}
}

type docWire struct {
	Schedules []Schedule `json:"schedules"`
	Groups    []Group    `json:"groups"`
	Route     []Card     `json:"route"`
}

func decodeDocWire(raw json.RawMessage, doc *docWire) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	schedules, err := DecodeSchedules(envelope["schedules"], "schedules")
	if err != nil {
		return err
	}
	groups, err := DecodeGroups(envelope["groups"], "groups")
	if err != nil {
		return err
	}
	cards, err := DecodeCards(envelope["route"], "route")
	if err != nil {
		return err
	}
	doc.Schedules = schedules
	doc.Groups = groups
	doc.Route = cards
	return nil
}

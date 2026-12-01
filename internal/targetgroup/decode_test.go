package targetgroup

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func rawGroup(when string) string {
	return fmt.Sprintf(`{"id":"g","name":"Group","timezone":"UTC","members":["target-a","target-b"],"rules":[{"id":"r","when":%s,"target":"target-a"}],"default_target":"target-b"}`, when)
}

func TestConditionStrictUnion(t *testing.T) {
	valid := []string{
		`{"weekday":[1,7]}`,
		`{"time":{"start":"00:00","end":"24:00"}}`,
		`{"date":{"op":"in","values":[]}}`,
		`{"date":{"op":"not_in","values":["2026-10-26"]}}`,
		`{"all":[{"weekday":[1]},{"any":[{"time":{"start":"09:00","end":"12:00"}}]}]}`,
	}
	for _, when := range valid {
		group, err := ParseGroup([]byte(rawGroup(when)))
		if err != nil {
			t.Fatalf("valid %s: %v", when, err)
		}
		if group.ID != "g" || len(group.Rules) != 1 {
			t.Fatalf("valid %s: %#v", when, group)
		}
	}

	group, err := ParseGroup([]byte(rawGroup(`{"date":{"op":"in","values":[]}}`)))
	if err != nil {
		t.Fatal(err)
	}
	values := group.Rules[0].When.Date.Values
	if values == nil || len(values) != 0 {
		t.Fatalf("empty values must remain a present empty array: %#v", values)
	}

	invalid := []struct {
		name string
		when string
	}{
		{"null", `null`},
		{"empty-object", `{}`},
		{"mixed", `{"all":[{"weekday":[1]}],"weekday":[1]}`},
		{"all-null", `{"all":null}`},
		{"any-null", `{"any":null}`},
		{"weekday-null", `{"weekday":null}`},
		{"time-null", `{"time":null}`},
		{"date-null", `{"date":null}`},
		{"all-empty", `{"all":[]}`},
		{"any-empty", `{"any":[]}`},
		{"weekday-empty", `{"weekday":[]}`},
		{"case-variant", `{"Weekday":[1]}`},
		{"unknown-field", `{"weekday":[1],"unknown":true}`},
		{"time-missing-end", `{"time":{"start":"09:00"}}`},
		{"time-unknown", `{"time":{"start":"09:00","end":"12:00","x":1}}`},
		{"time-null-field", `{"time":{"start":null,"end":"12:00"}}`},
		{"date-missing-values", `{"date":{"op":"in"}}`},
		{"date-null-values", `{"date":{"op":"in","values":null}}`},
		{"date-case-op", `{"date":{"Op":"in","values":[]}}`},
	}
	for _, tc := range invalid {
		_, err := ParseGroup([]byte(rawGroup(tc.when)))
		if err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
		var validation *ValidationError
		if !errors.As(err, &validation) || validation.Path == "" || validation.Reason == "" {
			t.Fatalf("%s: not a validation error: %v", tc.name, err)
		}
	}

	duplicateBodies := []string{
		`{"id":"g","id":"h","timezone":"UTC","members":["target-a"],"rules":[],"default_target":"target-a"}`,
		rawGroup(`{"weekday":[1],"weekday":[2]}`),
	}
	for _, body := range duplicateBodies {
		if _, err := ParseGroup([]byte(body)); err == nil {
			t.Fatalf("duplicate key accepted: %s", body)
		}
	}

	secret := "TEST_ONLY_TARGET_VALUE"
	bad := fmt.Sprintf(`{"id":"g","timezone":"UTC","members":["%s"],"rules":[],"default_target":"%s"}`, secret, secret)
	_, err = ParseGroup([]byte(bad))
	if err == nil {
		t.Fatal("invalid member accepted")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("validation error leaked a value: %v", err)
	}
}

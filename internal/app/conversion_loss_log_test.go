package app

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/session"
)

// The request log keeps the protocol package's fixed loss vocabulary and never
// invents a value from the converted body.
func TestRequestLogRecordsFixedConversionLosses(t *testing.T) {
	var logs bytes.Buffer
	_, facts, finish := beginRequestLog(context.Background(), newRequestLogger(&logs), "")
	facts.selectRequest(&session.RequestSelection{ConversionLossy: []string{protocol.LossHintField}})
	finish()

	var event struct {
		ConversionLosses []string `json:"conversion_losses"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &event); err != nil {
		t.Fatalf("request log is not JSON: %v\n%s", err, logs.String())
	}
	if want := []string{protocol.LossHintField}; !reflect.DeepEqual(event.ConversionLosses, want) {
		t.Fatalf("conversion_losses = %v, want %v", event.ConversionLosses, want)
	}
}

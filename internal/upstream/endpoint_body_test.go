package upstream

import (
	"bytes"
	"encoding/json"
	"testing"

	"sluice/internal/configured"
)

func TestEndpointBodyOverlayPrecedence(t *testing.T) {
	route := configured.Route{UpstreamModel: "deepseek-flash", ProviderBody: map[string]json.RawMessage{"free": json.RawMessage(`{"provider":true}`), "temperature": json.RawMessage(`0.1`)}, ModelBody: map[string]json.RawMessage{"free": json.RawMessage(`{"model":true}`), "temperature": json.RawMessage(`0.2`)}, EndpointBody: map[string]json.RawMessage{"free": json.RawMessage(`{"endpoint":true}`), "temperature": json.RawMessage(`0.3`), "big": json.RawMessage(`9223372036854775807`)}}
	raw := json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"synthetic"}],"free":{"inbound":true},"temperature":0.9,"stream":false}`)
	body, err := AssembleBody(route, raw)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["free"]) != `{"endpoint":true}` || string(got["temperature"]) != "0.3" || string(got["big"]) != "9223372036854775807" || string(got["model"]) != `"deepseek-flash"` || string(got["stream"]) != "false" || !bytes.Contains(got["messages"], []byte("synthetic")) {
		t.Fatal(string(body))
	}
	for _, value := range []json.RawMessage{json.RawMessage(`{"x":1,"x":2}`), json.RawMessage(`1 2`), json.RawMessage(`NaN`), json.RawMessage([]byte{'"', 0xff, '"'})} {
		route.EndpointBody["free"] = value
		if _, err := AssembleBody(route, raw); err == nil {
			t.Fatal("unsafe endpoint body accepted")
		}
	}
}

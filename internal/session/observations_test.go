package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
)

func TestObservationsTrackRuntimeState(t *testing.T) {
	r, _ := hotRouter(t)
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	obs := r.Observations()
	if len(obs) != 1 || obs[0].Inflight != 1 || obs[0].ProviderID != "a" {
		t.Fatal("runtime activity not observed")
	}
	obs[0].ProviderID = "mutant"
	if r.Observations()[0].ProviderID != "a" {
		t.Fatal("observation aliases runtime")
	}
	r.End(sel, time.Now(), nil, false)
	if r.Observations()[0].Inflight != 0 {
		t.Fatal("End leaked inflight")
	}
}
func TestObservationsCredentialSuccessAndFailure(t *testing.T) {
	for _, success := range []bool{true, false} {
		r, _ := hotRouter(t)
		r.resolve = func(context.Context, credentials.Ref) (string, error) {
			if success {
				return "SYNTHETIC_SECRET_OBSERVATION", nil
			}
			return "", errors.New("PRIVATE_ERROR_OBSERVATION")
		}
		_, _, _ = r.Begin(context.Background(), "deepseek", strings.Repeat("b", 64), hotRequest(t, "user"), time.Now())
		obs := r.CredentialObservations()
		want := CredentialUnavailable
		if success {
			want = CredentialLocallyAvailable
		}
		if len(obs) != 2 || obs[0].ProviderID != "a" || obs[0].State != want || obs[0].CheckedAt.IsZero() || obs[1].State != CredentialNotChecked {
			t.Fatal("credential observation wrong", obs)
		}
		raw, err := json.Marshal(obs)
		if err != nil || strings.Contains(string(raw), "SYNTHETIC_SECRET_OBSERVATION") || strings.Contains(string(raw), "PRIVATE_ERROR_OBSERVATION") {
			t.Fatal("credential observation retained private material")
		}
	}
}

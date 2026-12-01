package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/responsemodel"
)

func TestResponseModelPersistenceAndLegacyUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		in := hotInput(i)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		c := Completion{RequestID: hotInput(i).RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
		if i == 1 {
			c.ResponseModel = &responsemodel.Observation{ReturnedModel: "vendor/v2", ConflictingModel: "vendor/v3"}
		}
		if err := s.Complete(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 1; i <= 2; i++ {
		d, err := s.ReadHistoryDetail(ctx, hotInput(i).RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && (d.Request.ResponseModel == nil || d.Request.ResponseModel.ReturnedModel != "vendor/v2" || d.Request.ResponseModel.ConflictingModel != "vendor/v3") {
			t.Fatalf("model=%+v", d.Request.ResponseModel)
		}
		if i == 2 && d.Request.ResponseModel != nil {
			t.Fatal("unobserved model inferred")
		}
	}
	bad := Completion{RequestID: hotInput(3).RequestID, FinishedAtMS: ptrI(2000), Status: "completed", CommitState: "yes"}
	bad.ResponseModel = &responsemodel.Observation{ReturnedModel: strings.Repeat("x", 257)}
	if err := s.Complete(ctx, bad); err == nil {
		t.Fatal("oversized model accepted")
	}
}

func TestResponseModelAttemptsRemainSeparateAndIdempotent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	in := hotInput(1)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	for n := int64(1); n <= 2; n++ {
		if err := s.StartAttempt(ctx, AttemptStart{RequestID: in.RequestID, Number: n, ProviderID: "a", ModelID: in.Binding.ModelID, UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: in.StartedAtMS, Reason: "initial"}); err != nil {
			t.Fatal(err)
		}
		model := []string{"first-model", "second-model"}[n-1]
		a := AttemptOutcome{RequestID: in.RequestID, Number: n, FinishedAtMS: 2000, Status: "failed", CommitState: "no", ResponseModel: &responsemodel.Observation{ReturnedModel: model}}
		if err := s.FinishAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
		a.ResponseModel = &responsemodel.Observation{ReturnedModel: "changed"}
		if err := s.FinishAttempt(ctx, a); err == nil {
			t.Fatal("conflicting retry overwrote returned model")
		}
	}
	d, err := s.ReadHistoryDetail(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Attempts) != 2 || d.Attempts[0].ResponseModel.ReturnedModel != "first-model" || d.Attempts[1].ResponseModel.ReturnedModel != "second-model" {
		t.Fatalf("attempts=%+v", d.Attempts)
	}
}

func TestResponseModelMigrationPreservesV7AndRollsBack(t *testing.T) {
	for _, failAt := range []string{"request_response_model", "attempt_response_model", "ledger", "final_validation", "before_commit", ""} {
		t.Run("stage/"+failAt, func(t *testing.T) {
			s := dispatchObservationV5Store(t)
			defer s.Close()
			ctx := context.Background()
			for _, m := range []migration{migrations[5], migrations[6]} {
				if err := s.applyMigration(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			before := migrationState(t, s, 7)
			err := s.applyMigrationWithHook(ctx, migrations[7], func(stage string) error {
				if stage == failAt {
					return errors.New("injected")
				}
				return nil
			})
			if failAt != "" {
				if err == nil || !reflect.DeepEqual(before, migrationState(t, s, 7)) {
					t.Fatalf("partial migration: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, table := range []string{"request_records", "request_attempts"} {
				if got := countRows(t, s, "SELECT COUNT(*) FROM "+table+" WHERE response_model IS NOT NULL"); got != 0 {
					t.Fatal("legacy model fabricated")
				}
			}
			if err := validateSchemaSurface(ctx, s.db, 8); err != nil {
				t.Fatal(err)
			}
		})
	}
}

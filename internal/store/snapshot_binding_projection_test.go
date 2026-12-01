package store

import (
	"context"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Catch coercing non-TEXT metadata into valid IDs, or handing an unbounded
// corrupt value to the driver when removing redundant SQL type checks.
func TestSnapshotBindingProjectionPreservesNativeTypesAndBounds(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	query := "SELECT " + snapshotBindingProjection() + " FROM (SELECT ? AS session_hash, ? AS endpoint_id, ? AS provider_id, ? AS created_at_ms, ? AS last_activity_at_ms, ? AS model_id)"
	valid := []any{strings.Repeat("a", 64), "deepseek", "a", int64(1000), int64(1001), "deepseek-v4.1-flash"}
	for _, index := range []int{0, 1, 2, 5} {
		for _, tc := range []struct {
			name  string
			value any
		}{
			{"blob", []byte("a")},
			{"large_blob", []byte(strings.Repeat("PRIVATE_SENTINEL", 100_000))},
			{"oversize_text", strings.Repeat("a", 65)},
			{"large_text", strings.Repeat("PRIVATE_SENTINEL", 100_000)},
			{"integer", int64(42)},
			{"real", float64(1.5)},
			{"null", nil},
			{"nul_text", "a\x00b"},
			{"unicode_within_byte_bound", strings.Repeat("界", 20)},
		} {
			t.Run(expectedColumnsV4["session_bindings"][index].name+"/"+tc.name, func(t *testing.T) {
				args := append([]any(nil), valid...)
				args[index] = tc.value
				raw := make([]any, 6)
				dest := make([]any, 6)
				for i := range raw {
					dest[i] = &raw[i]
				}
				if err := s.readDB.QueryRowContext(context.Background(), query, args...).Scan(dest...); err != nil {
					t.Fatal(err)
				}
				switch value := raw[index].(type) {
				case string:
					if len(value) > 64 {
						t.Fatal("unbounded TEXT reached driver")
					}
				case []byte:
					if len(value) > 64 {
						t.Fatal("unbounded BLOB reached driver")
					}
				}
				_, err := scanHotRowFor(4, s.readDB.QueryRowContext(context.Background(), query, args...), "session_bindings")
				requireCode(t, err, CodeSchemaMalformed)
			})
		}
	}
	for _, index := range []int{3, 4} {
		for _, value := range []any{nil, int64(-1), float64(1.5), "1000", []byte("1000")} {
			args := append([]any(nil), valid...)
			args[index] = value
			_, err := scanHotRowFor(4, s.readDB.QueryRowContext(context.Background(), query, args...), "session_bindings")
			requireCode(t, err, CodeSchemaMalformed)
		}
	}
	for _, args := range [][]any{
		valid,
		{strings.Repeat("f", 64), strings.Repeat("e", 64), strings.Repeat("p", 64), int64(0), int64(math.MaxInt64), strings.Repeat("m", 64)},
	} {
		got, err := scanHotRowFor(4, s.readDB.QueryRowContext(context.Background(), query, args...), "session_bindings")
		if err != nil || !reflect.DeepEqual(got, args) {
			t.Fatal("valid native metadata changed", err)
		}
	}
}

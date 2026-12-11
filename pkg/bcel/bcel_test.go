package bcel

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conductorone/baton-sql/pkg/bcel/functions"
)

func TestTemplateEnv_Evaluate(tt *testing.T) {
	ctx := tt.Context()

	for _, fn := range functions.GetAllFunctions() {
		for _, op := range fn.Overloads {
			for _, tc := range op.TestCases {
				tt.Run(fmt.Sprintf("%s/%s", fn.Name, op.Operator), func(t *testing.T) {
					if tc.Inputs == nil {
						tc.Inputs = map[string]interface{}{}
					}
					env, err := NewEnv(ctx)
					require.NoError(t, err)
					out, err := env.Evaluate(ctx, tc.Expr, tc.Inputs)
					require.NoError(t, err)
					require.Equal(t, tc.Expected, out)
				})
			}
		}
	}
}

// TestSyncInputsNullColumnSemantics pins NULL handling: a nil column value stays
// Go nil under SyncInputs, so `== null` matches while "" and "NULL" do not.
func TestSyncInputsNullColumnSemantics(t *testing.T) {
	ctx := t.Context()
	env, err := NewEnv(ctx)
	require.NoError(t, err)

	inputs := env.SyncInputs(map[string]any{"col": nil})

	tests := []struct {
		name string
		expr string
		want bool
	}{
		{"null guard matches", ".col == null", true},
		{"empty string does not match", `.col == ""`, false},
		{"NULL literal does not match", `.col == "NULL"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := env.EvaluateBool(ctx, tt.expr, inputs)
			require.NoError(t, err)
			require.Equal(t, tt.want, out)
		})
	}
}

// TestNormalizedColumnBytesLiteralSemantics pins the deliberate consequence of
// row-value normalization: normalized columns compare as CEL strings, so a
// bytes literal (`b'...'`) no longer matches a row column (pre-normalization a
// driver []byte matched a bytes literal). Specs must compare against string
// literals; bytes() conversions remain the explicit escape hatch.
func TestNormalizedColumnBytesLiteralSemantics(t *testing.T) {
	ctx := t.Context()
	env, err := NewEnv(ctx)
	require.NoError(t, err)

	inputs := env.SyncInputs(map[string]any{"col": "viewer"})

	tests := []struct {
		name string
		expr string
		want bool
	}{
		{"string literal matches", `.col == 'viewer'`, true},
		{"bytes literal does not match", `.col == b'viewer'`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := env.EvaluateBool(ctx, tt.expr, inputs)
			require.NoError(t, err)
			require.Equal(t, tt.want, out)
		})
	}
}

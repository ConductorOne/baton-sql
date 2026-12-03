package bsql

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestNormalizeRowValueIdentity pins that normalization is a no-op for every
// non-byte type: the value passes through unchanged (the identity PostgreSQL,
// SQL Server and Vertica drivers already rely on — their drivers return strings).
func TestNormalizeRowValueIdentity(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name string
		in   any
	}{
		{"string", "s"},
		{"int64", int64(1)},
		{"float64", float64(1.5)},
		{"bool", true},
		{"time.Time", ts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.in, normalizeRowValue(tt.in))
		})
	}
}

// TestRowValuesReachCELAsString pins the end-to-end identity for string-typed
// columns through the real scan path: a TEXT/VARCHAR column value reaches CEL as
// a Go string and an existing string comparison behaves identically (what
// PostgreSQL/SQL Server/Vertica drivers already deliver).
func TestRowValuesReachCELAsString(t *testing.T) {
	db := newEventTestDB(t)
	_, err := db.ExecContext(t.Context(), `CREATE TABLE users (id TEXT NOT NULL, name TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO users VALUES ('u1', 'User One')`)
	require.NoError(t, err)

	s := newEventTestSyncer(t, db, ".id")

	var visited bool
	_, err = s.runQuery(t.Context(), s.db, nil, "SELECT id, name FROM users", nil, nil, func(ctx context.Context, rowMap map[string]interface{}) (bool, error) {
		visited = true
		name, ok := rowMap["name"].(string)
		require.True(t, ok, "name must reach the row map as a Go string")
		require.Equal(t, "User One", name)

		out, err := s.env.EvaluateBool(ctx, ".name == 'User One'", s.env.SyncInputs(rowMap))
		require.NoError(t, err)
		require.True(t, out, "string column comparison against a string literal must match")
		return true, nil
	})
	require.NoError(t, err)
	require.True(t, visited)
}

// TestMySQLExampleSkipIfPlainForm pins the example's grant skip_if in its plain
// form: the string() workaround must stay gone (normalization makes the plain
// form work on MySQL like on every other engine).
func TestMySQLExampleSkipIfPlainForm(t *testing.T) {
	b, err := os.ReadFile("../../examples/mysql-test.yml")
	require.NoError(t, err)

	require.NotContains(t, string(b), "string(.role_name)")
	require.Contains(t, string(b), `skip_if: ".role_name != resource.ID"`)
}

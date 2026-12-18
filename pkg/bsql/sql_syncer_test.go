package bsql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
)

func TestSQLSyncerGet(t *testing.T) {
	newSyncer := func(t *testing.T, get *GetQuery) *SQLSyncer {
		t.Helper()
		db := newEventTestDB(t)
		_, err := db.ExecContext(t.Context(), `CREATE TABLE users (id TEXT NOT NULL, name TEXT NOT NULL)`)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO users VALUES ('u1', 'User One')`)
		require.NoError(t, err)

		s := newEventTestSyncer(t, db, ".id")
		s.resourceType = &v2.ResourceType{Id: "user"}
		s.config.List.Map.DisplayName = ".name"
		s.config.Get = get
		return s
	}

	t.Run("returns Unimplemented when no get query is configured", func(t *testing.T) {
		s := newSyncer(t, nil)
		_, _, err := s.Get(t.Context(), &v2.ResourceId{ResourceType: "user", Resource: "u1"}, nil)
		require.Error(t, err)
		require.Equal(t, codes.Unimplemented, status.Code(err))
	})

	getQuery := &GetQuery{Query: "SELECT id, name FROM users WHERE id = ?<resource_id>"}

	t.Run("returns the resource matching ?<resource_id>", func(t *testing.T) {
		s := newSyncer(t, getQuery)
		r, _, err := s.Get(t.Context(), &v2.ResourceId{ResourceType: "user", Resource: "u1"}, nil)
		require.NoError(t, err)
		require.Equal(t, "u1", r.GetId().GetResource())
		require.Equal(t, "User One", r.GetDisplayName())
	})

	t.Run("returns NotFound when no row matches", func(t *testing.T) {
		s := newSyncer(t, getQuery)
		_, _, err := s.Get(t.Context(), &v2.ResourceId{ResourceType: "user", Resource: "missing"}, nil)
		require.Equal(t, codes.NotFound, status.Code(err))
	})
}

// TestRunQueryBlobChokepoint exercises the row-map construction site through the
// real rows.Scan path. The fixture declares role_name as a BLOB column: the
// modernc.org/sqlite driver scans BLOBs into interface{} as []byte, which is the
// shape go-sql-driver/mysql returns for every non-numeric column. After
// normalization the value must reach CEL as a Go string (so the string literal
// comparison matches) and a NULL BLOB column must stay Go nil.
func TestRunQueryBlobChokepoint(t *testing.T) {
	db := newEventTestDB(t)
	_, err := db.ExecContext(t.Context(), `CREATE TABLE user_roles (username TEXT NOT NULL, role_name BLOB)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO user_roles VALUES (?, ?)`, "u1", []byte("viewer"))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO user_roles VALUES (?, ?)`, "u2", nil)
	require.NoError(t, err)

	s := newEventTestSyncer(t, db, ".id")

	var seen []string
	var nullMatches []string
	_, err = s.runQuery(t.Context(), s.db, nil, "SELECT username, role_name FROM user_roles", nil, nil, func(ctx context.Context, rowMap map[string]interface{}) (bool, error) {
		username, ok := rowMap["username"].(string)
		require.True(t, ok)
		seen = append(seen, username)

		inputs := s.env.SyncInputsWithResource(rowMap, &v2.Resource{
			Id: &v2.ResourceId{
				ResourceType: "user",
				Resource:     "viewer",
			},
		})

		skip, err := s.env.EvaluateBool(ctx, ".role_name != resource.ID", inputs)
		require.NoError(t, err)
		if username == "u1" {
			// []byte("viewer") compared EQUAL to the string literal "viewer":
			// the skip did NOT fire for the u1 row.
			require.False(t, skip, "u1: normalized []byte must compare equal to the string literal")
			roleName, ok := rowMap["role_name"].(string)
			require.True(t, ok, "u1: role_name must be a Go string after normalization")
			require.Equal(t, "viewer", roleName)
		}

		// NULL row part: the NULL BLOB column stays Go nil in the row map, so
		// `.role_name == null` matches exactly the u2 row.
		isNull, err := s.env.EvaluateBool(ctx, ".role_name == null", inputs)
		require.NoError(t, err)
		if isNull {
			nullMatches = append(nullMatches, username)
		}
		return true, nil
	})
	require.NoError(t, err)
	// Both rows were visited through the real scan path, so the u1 asserts
	// above cannot be silently skipped by a harness drift.
	require.Equal(t, []string{"u1", "u2"}, seen)
	require.Equal(t, []string{"u2"}, nullMatches)
}

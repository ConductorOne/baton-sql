package bsql

import (
	"database/sql"
	"testing"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sql/pkg/bcel"
	"github.com/conductorone/baton-sql/pkg/database"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// withGrantReplaceConfig wires a "member" entitlement whose grant replaces the
// principal's existing role: the grant_replace query finds the old membership and
// revokes it, then the main grant runs. The main grant uses INSERT OR IGNORE so a
// pre-existing target row makes it affect zero rows (the already-granted path).
func withGrantReplaceConfig(s *SQLSyncer, noTransaction bool) {
	s.resourceType = &v2.ResourceType{Id: "role"}
	s.config = ResourceType{
		StaticEntitlements: []*EntitlementMapping{
			{
				Id: "member",
				Provisioning: &EntitlementProvisioning{
					Vars: map[string]string{
						"user_id": "principal.ID",
						"role":    "resource.ID",
					},
					Grant: &GrantEntitlementProvisioningQueries{
						EntitlementProvisioningQueries: EntitlementProvisioningQueries{
							NoTransaction: noTransaction,
							Queries:       []string{`INSERT OR IGNORE INTO user_roles (user_id, role) VALUES (?<user_id>, ?<role>)`},
						},
						GrantReplace: &GrantReplaceProvisioningQueries{
							Query: `SELECT user_id, role FROM user_roles WHERE user_id = ?<user_id> AND role = 'viewer'`,
							Map: []*GrantMapping{
								{
									EntitlementResourceId: ".role",
									PrincipalId:           ".user_id",
									PrincipalType:         "user",
									Entitlement:           "member",
								},
							},
						},
					},
					Revoke: &RevokeEntitlementProvisioningQueries{
						EntitlementProvisioningQueries: EntitlementProvisioningQueries{
							Queries: []string{`DELETE FROM user_roles WHERE user_id = ?<user_id> AND role = ?<role>`},
						},
					},
				},
			},
		},
	}
}

func newGrantReplaceTestSyncer(t *testing.T) (*SQLSyncer, *sql.DB) {
	t.Helper()

	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	_, err = db.ExecContext(t.Context(), `CREATE TABLE user_roles (user_id TEXT, role TEXT, UNIQUE(user_id, role))`)
	require.NoError(t, err)

	env, err := bcel.NewEnv(t.Context())
	require.NoError(t, err)

	return &SQLSyncer{
		db:            db,
		dbs:           map[string]*sql.DB{"primary": db},
		dbNames:       []string{"primary"},
		primaryDBName: "primary",
		currentDBName: "primary",
		dbEngine:      database.SQLite,
		env:           env,
	}, db
}

// Transactional path: the target grant already exists, so the main grant hits the
// zero-rows sentinel and the tx rolls back, undoing the grant_replace revoke. The
// response must NOT claim GrantReplaced, and the old row must survive.
func TestGrant_ReplaceRolledBackDoesNotReportGrantReplaced(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	withGrantReplaceConfig(s, false) // transactional
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer'), ('user-1','admin')`)
	require.NoError(t, err)

	annos, err := s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.NoError(t, err)

	exists, err := annos.Pick(&v2.GrantAlreadyExists{})
	require.NoError(t, err)
	require.True(t, exists)

	replaced, err := annos.Pick(&v2.GrantReplaced{})
	require.NoError(t, err)
	require.False(t, replaced, "GrantReplaced must not be reported when the tx rolled back")

	// the replace revoke was rolled back, so the old membership survives
	require.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "viewer"))
}

// no_transaction path: the grant_replace revoke commits immediately, so even when the
// main grant hits the zero-rows sentinel the removal really happened and GrantReplaced
// must be reported.
func TestGrant_ReplaceCommittedReportsGrantReplaced(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	withGrantReplaceConfig(s, true) // no_transaction
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer'), ('user-1','admin')`)
	require.NoError(t, err)

	annos, err := s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.NoError(t, err)

	exists, err := annos.Pick(&v2.GrantAlreadyExists{})
	require.NoError(t, err)
	require.True(t, exists)

	replaced, err := annos.Pick(&v2.GrantReplaced{})
	require.NoError(t, err)
	require.True(t, replaced, "GrantReplaced must be reported when the replace committed")

	// the replace revoke committed, so the old membership is gone
	require.Equal(t, 0, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "viewer"))
}

// withGrantReplaceDB2Config is the grant_replace config with a revoke validation
// query that never matches. On Db2 a no-rows validation means "nothing to revoke",
// so the revoke aborts before its DELETE runs but the flow still reports GrantReplaced.
func withGrantReplaceDB2Config(s *SQLSyncer) {
	withGrantReplaceConfig(s, true) // no_transaction: the replace stands on its own
	revoke := s.config.StaticEntitlements[0].Provisioning.Revoke
	revoke.ValidationQueries = []string{
		`SELECT 1 FROM user_roles WHERE user_id = ?<user_id> AND role = 'does-not-exist'`,
	}
	revoke.ValidationQueriesSignalIdempotency = true
}

// Db2 path: the revoke validation query returns no rows, so the revoke DELETE never
// runs, yet GrantReplaced is still reported because on Db2 a no-rows validation means
// the old grant is already gone. The old viewer row must survive (revoke never ran).
func TestGrant_ReplaceDB2RevokeValidationNoRowsStillReportsGrantReplaced(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	s.dbEngine = database.DB2
	withGrantReplaceDB2Config(s)
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer')`)
	require.NoError(t, err)

	annos, err := s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.NoError(t, err)

	replaced, err := annos.Pick(&v2.GrantReplaced{})
	require.NoError(t, err)
	require.True(t, replaced, "GrantReplaced must be reported: on Db2 a no-rows revoke validation means the old grant is already gone")

	// the revoke validation aborted the revoke before its DELETE ran, so viewer survives
	require.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "viewer"))
	// the main grant still ran
	require.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "admin"))
}

// withGrantReplaceOracleOptInOffConfig is the grant_replace config on Oracle with the revoke
// opt-in OFF. Bind-free queries keep the SQLite harness happy under Oracle's ":N" placeholders;
// the revoke validation returns no rows, and with the opt-in off that is a hard failure rather
// than an idempotent success.
func withGrantReplaceOracleOptInOffConfig(s *SQLSyncer) {
	withGrantReplaceConfig(s, true) // no_transaction
	prov := s.config.StaticEntitlements[0].Provisioning
	// bind-free replace query so Oracle's ":N" binds never reach SQLite
	prov.Grant.GrantReplace.Query = `SELECT user_id, role FROM user_roles WHERE role = 'viewer'`
	revoke := prov.Revoke
	revoke.ValidationQueries = []string{`SELECT 1 WHERE 1 = 0`}
	revoke.ValidationQueriesSignalIdempotency = false
}

// Oracle path with the grant_replace revoke opt-in OFF: a no-rows revoke validation is a hard
// failure, not idempotency, so the whole grant errors and GrantReplaced is never reported. The
// viewer row survives because the revoke DELETE never ran.
func TestGrant_ReplaceOracleRevokeValidationNoRowsOptInOffFailsGrant(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	s.dbEngine = database.Oracle
	withGrantReplaceOracleOptInOffConfig(s)
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer')`)
	require.NoError(t, err)

	annos, err := s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.Error(t, err)
	require.Nil(t, annos, "the whole grant must fail; no GrantReplaced annotation")

	// the revoke never ran, so viewer survives
	require.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "viewer"))
	// the main grant never ran either
	require.Equal(t, 0, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "admin"))
}

// no_transaction replace path with a BLOB-typed SELECT: the CAST makes the scan
// return []byte (the MySQL driver shape), and the normalized value reaches the
// SkipIf expression through SyncInputs. The viewer row's mapping (SkipIf false)
// is revoked normally; the admin row's mapping (SkipIf true) is skipped.
func TestGrant_ReplaceSkipIfEvaluatesNormalizedColumns(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	withGrantReplaceConfig(s, true) // no_transaction
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer'), ('user-1','admin')`)
	require.NoError(t, err)

	replace := s.config.StaticEntitlements[0].Provisioning.Grant.GrantReplace
	replace.Query = `SELECT user_id, CAST(role AS BLOB) AS role FROM user_roles WHERE user_id = ?<user_id>`
	replace.Map[0].SkipIf = `.role != 'viewer'`

	annos, err := s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.NoError(t, err)

	replaced, err := annos.Pick(&v2.GrantReplaced{})
	require.NoError(t, err)
	require.True(t, replaced, "the viewer row must have been replaced")

	// the viewer row was revoked; the admin row was skipped by SkipIf
	require.Equal(t, 0, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "viewer"))
	require.Equal(t, 1, countRows(t, db, `SELECT COUNT(*) FROM user_roles WHERE user_id = ? AND role = ?`, "user-1", "admin"))
}

// A replace-path SkipIf referencing resource must fail loudly: resource is not
// part of the replace-path inputs by design, so the CEL evaluation errors and the
// existing %w wrap surfaces it (never a silent skip).
func TestGrant_ReplaceSkipIfResourceReferenceErrorsLoudly(t *testing.T) {
	s, db := newGrantReplaceTestSyncer(t)
	withGrantReplaceConfig(s, true) // no_transaction
	_, err := db.ExecContext(t.Context(), `INSERT INTO user_roles (user_id, role) VALUES ('user-1','viewer'), ('user-1','admin')`)
	require.NoError(t, err)

	s.config.StaticEntitlements[0].Provisioning.Grant.GrantReplace.Map[0].SkipIf = ".user_id != resource.ID"

	_, err = s.Grant(t.Context(), userPrincipal("user-1"), memberEntitlementFor("admin"))
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to evaluate skip_if")
}

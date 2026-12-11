package connector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"

	"github.com/conductorone/baton-sql/pkg/bcel"
	"github.com/conductorone/baton-sql/pkg/bsql"
	"github.com/conductorone/baton-sql/pkg/database"
)

type Connector struct {
	config   *bsql.Config
	dbs      map[string]*sql.DB
	dbEngine database.DbEngine
	celEnv   *bcel.Env

	syncers []connectorbuilder.ResourceSyncer
	// eventFeedSyncers is a separate set because syncers keep the active database as mutable state,
	// so sharing them with full sync could race.
	eventFeedSyncers []connectorbuilder.ResourceSyncer
	eventFeed        *bsql.SQLEventFeed
}

func (c *Connector) Close() error {
	var errs error
	for _, db := range c.dbs {
		if db == nil {
			continue
		}
		if err := db.Close(); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

// ResourceSyncers returns a ResourceSyncer for each resource type that should be synced from the upstream service.
func (c *Connector) ResourceSyncers(ctx context.Context) []connectorbuilder.ResourceSyncer {
	return c.syncers
}

// EventFeeds implements EventProviderV2. Returns the SQL event feed when an event feed is configured.
func (c *Connector) EventFeeds(ctx context.Context) []connectorbuilder.EventFeed {
	if c.eventFeed == nil {
		return nil
	}
	return []connectorbuilder.EventFeed{c.eventFeed}
}

// Asset takes an input AssetRef and attempts to fetch it using the connector's authenticated http client
// It streams a response, always starting with a metadata object, following by chunked payloads for the asset.
func (c *Connector) Asset(ctx context.Context, asset *v2.AssetRef) (string, io.ReadCloser, error) {
	return "", nil, nil
}

// Metadata returns metadata about the connector.
func (c *Connector) Metadata(ctx context.Context) (*v2.ConnectorMetadata, error) {
	md := &v2.ConnectorMetadata{
		DisplayName: "Generic SQL Connector",
		Description: "A baton connector that allows you to sync from an arbitrary SQL database",
	}

	if c.config.AppName != "" {
		md.DisplayName = c.config.AppName
	}

	if c.config.AppDescription != "" {
		md.Description = c.config.AppDescription
	}

	accountCreationSchema, err := c.config.GetAccountCreationSchema(ctx)
	if err != nil {
		return nil, err
	}

	md.AccountCreationSchema = accountCreationSchema
	return md, nil
}

// Validate is called to ensure that the connector is properly configured. It should exercise any API credentials
// to be sure that they are valid.
func (c *Connector) Validate(ctx context.Context) (annotations.Annotations, error) {
	for _, syncer := range c.syncers {
		if v, ok := syncer.(interface {
			Validate(ctx context.Context) error
		}); ok {
			err := v.Validate(ctx)
			if err != nil {
				return nil, err
			}
		}
	}

	for name, db := range c.dbs {
		if err := db.PingContext(ctx); err != nil {
			if authErr := database.AuthError(err, name); authErr != nil {
				return nil, authErr
			}
			return nil, fmt.Errorf("database %q ping failed: %w", name, err)
		}
	}
	return nil, nil
}

// LookupFunc resolves ${KEY} placeholders for library embeds (same shape as baton-http).
// Prefer database.LookupFunc; this alias keeps the connector package self-documenting.
type LookupFunc = database.LookupFunc

// New returns a new instance of the connector.
func New(ctx context.Context, configFilePath string) (*Connector, error) {
	c, err := bsql.LoadConfigFromFile(ctx, configFilePath)
	if err != nil {
		return nil, err
	}

	return newConnector(ctx, c, nil)
}

// NewWithConfig constructs a connector from an already-parsed config.
// Placeholder expansion uses process environment (nil LookupFunc).
func NewWithConfig(ctx context.Context, cfg *bsql.Config) (*Connector, error) {
	if cfg == nil {
		return nil, errors.New("connector: config is nil")
	}
	return newConnector(ctx, cfg, nil)
}

// NewFromYAML parses YAML config bytes, expands ${KEY} via lookup (or env when nil),
// and opens the connector. Library embeds must pass a non-nil lookup over map values
// and must not mutate process environment.
func NewFromYAML(ctx context.Context, data []byte, lookup LookupFunc) (*Connector, error) {
	cfg, err := bsql.Parse(data)
	if err != nil {
		return nil, err
	}
	return newConnector(ctx, cfg, lookup)
}

// Config returns the parsed connector configuration.
func (c *Connector) Config() *bsql.Config {
	return c.config
}

func newConnector(ctx context.Context, c *bsql.Config, lookup LookupFunc) (*Connector, error) {
	opts := database.ConnectOptions{
		DSN:      c.Connect.DSN,
		Scheme:   c.Connect.Scheme,
		Host:     c.Connect.Host,
		Port:     c.Connect.Port,
		Database: c.Connect.Database,
		User:     c.Connect.User,
		Password: c.Connect.Password,
		Params:   c.Connect.Params,
		Lookup:   lookup,
	}

	dbs, dbEngine, err := openDatabases(ctx, opts, c.Connect.Databases)
	if err != nil {
		return nil, err
	}

	closeDBs := func() {
		for _, db := range dbs {
			_ = db.Close()
		}
	}

	celEnv, err := bcel.NewEnv(ctx)
	if err != nil {
		closeDBs()
		return nil, err
	}

	syncers, err := c.GetSQLSyncers(ctx, dbs, dbEngine, celEnv)
	if err != nil {
		closeDBs()
		return nil, fmt.Errorf("baton-sql: failed to create resource syncers: %w", err)
	}

	var feedSyncers []connectorbuilder.ResourceSyncer
	var eventFeed *bsql.SQLEventFeed
	if c.HasEventFeed() {
		feedSyncers, err = c.GetSQLSyncers(ctx, dbs, dbEngine, celEnv)
		if err != nil {
			closeDBs()
			return nil, fmt.Errorf("baton-sql: failed to create event feed syncers: %w", err)
		}
		eventFeed = bsql.NewSQLEventFeed(*c, feedSyncers)
	}

	return &Connector{
		config:           c,
		dbs:              dbs,
		dbEngine:         dbEngine,
		celEnv:           celEnv,
		syncers:          syncers,
		eventFeedSyncers: feedSyncers,
		eventFeed:        eventFeed,
	}, nil
}

// openDatabases returns one *sql.DB per database to sync. Consumers derive their own
// sorted view via sortedDBNames; this function does not pre-sort.
func openDatabases(
	ctx context.Context,
	opts database.ConnectOptions,
	dbsCfg *bsql.DatabasesConfig,
) (map[string]*sql.DB, database.DbEngine, error) {
	if dbsCfg == nil {
		db, dbEngine, err := database.Connect(ctx, opts)
		if err != nil {
			return nil, database.Unknown, err
		}
		key := database.ResolveDatabaseName(opts)
		return map[string]*sql.DB{key: db}, dbEngine, nil
	}

	if err := dbsCfg.Validate(); err != nil {
		return nil, database.Unknown, err
	}

	dbNames := dbsCfg.Static
	if dbsCfg.DiscoveryQuery != "" {
		adminDB, _, err := database.Connect(ctx, opts)
		if err != nil {
			return nil, database.Unknown, fmt.Errorf("databases.discovery_query: admin connect failed: %w", err)
		}
		discovered, discoverErr := runDiscoveryQuery(ctx, adminDB, dbsCfg.DiscoveryQuery)
		if cerr := adminDB.Close(); cerr != nil && discoverErr == nil {
			discoverErr = fmt.Errorf("admin handle close: %w", cerr)
		}
		if discoverErr != nil {
			return nil, database.Unknown, discoverErr
		}
		if len(discovered) == 0 {
			return nil, database.Unknown, errors.New("databases.discovery_query: returned zero rows")
		}
		dbNames = discovered
	}

	return database.ConnectMany(ctx, opts, dbNames)
}

func runDiscoveryQuery(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("databases.discovery_query: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("databases.discovery_query: scan: %w", err)
		}
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("databases.discovery_query: rows: %w", err)
	}
	return names, nil
}

// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package sqlschema

import (
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/server/common/config"
	"go.temporal.io/server/common/log"
	_ "go.temporal.io/server/common/persistence/sql/sqlplugin/mysql"
	_ "go.temporal.io/server/common/persistence/sql/sqlplugin/postgresql"
	mysqlschema "go.temporal.io/server/schema/mysql/v8"
	pgschema "go.temporal.io/server/schema/postgresql/v12"
	"go.temporal.io/server/tools/common/schema"
	sqltool "go.temporal.io/server/tools/sql"
)

// testDatabasesEnv names the running test databases these tests use ("postgresql mysql", or one of them); the
// password alone is not enough, since the Docker runner always sets it, even when no database runs.
const testDatabasesEnv = "WORKFLOW_TEST_DATABASES"

// testDBPasswordEnv is the password of the databases the Ballerina suites use (tests/engine/*.toml).
const testDBPasswordEnv = "WORKFLOW_TEST_DB_PASSWORD" //nolint:gosec // the variable name, not a credential

// server is a test database server; admin can create databases and roles.
type server struct {
	plugin, driver, addr, admin string
	password                    string
}

func realServers(t *testing.T) []server {
	t.Helper()
	servers, err := selectServers(os.Getenv(testDatabasesEnv), os.Getenv(testDBPasswordEnv))
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) == 0 {
		t.Skipf("%s is not set; start the test databases and name them in it to run this", testDatabasesEnv)
	}
	return servers
}

// selectServers returns the test servers named in databases, a space-separated list of postgresql and mysql.
func selectServers(databases, password string) ([]server, error) {
	known := map[string]server{
		"postgresql": {"postgres12", "postgres", "127.0.0.1:15432", "workflow", password},
		"mysql":      {"mysql8", "mysql", "127.0.0.1:13306", "root", password},
	}
	var servers []server
	for _, name := range strings.Fields(databases) {
		s, ok := known[name]
		if !ok {
			return nil, fmt.Errorf("%s: unknown database %q (postgresql, mysql)", testDatabasesEnv, name)
		}
		if password == "" {
			return nil, fmt.Errorf("%s names %s, but %s is not set", testDatabasesEnv, name, testDBPasswordEnv)
		}
		servers = append(servers, s)
	}
	return servers, nil
}

// stores returns a persistence configuration for this server with databases unique to the test.
func (s server) stores(t *testing.T, user, password string) config.Persistence {
	t.Helper()
	suffix := fmt.Sprintf("%s_%d", time.Now().Format("150405"), time.Now().Nanosecond()%1000)
	p := persistence(s.plugin)
	for _, ds := range p.DataStores {
		ds.SQL.ConnectAddr, ds.SQL.User, ds.SQL.Password = s.addr, user, password
		ds.SQL.DatabaseName = "schema_test_" + ds.SQL.DatabaseName + "_" + suffix
		t.Cleanup(func() {
			admin := *ds.SQL
			admin.User, admin.Password = s.admin, s.password
			dropDatabase(t, admin)
		})
	}
	return p
}

// open connects as the admin to database name ("" for the server's default database).
func (s server) open(t *testing.T, name string) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("%s:%s@tcp(%s)/%s?multiStatements=true", s.admin, s.password, s.addr, name)
	if s.driver == "postgres" {
		if name == "" {
			name = "postgres"
		}
		dsn = fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", s.admin, s.password, s.addr, name)
	}
	db, err := sql.Open(s.driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (s server) exec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// bind turns ? placeholders into PostgreSQL's $1, $2, ...
func (s server) bind(query string) string {
	if s.driver != "postgres" {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestPrepareOnRealDatabases(t *testing.T) {
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			p := server.stores(t, server.admin, server.password)
			// Nodes that start together all succeed, one at a time.
			var wg sync.WaitGroup
			errs := make([]error, 3)
			for i := range errs {
				wg.Go(func() { errs[i] = Prepare(p, log.NewNoopLogger()) })
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("node %d: Prepare = %v", i, err)
				}
			}
			if err := Prepare(p, log.NewNoopLogger()); err != nil {
				t.Fatalf("second start: Prepare = %v", err)
			}
			checkCurrent(t, p)
		})
	}
}

func TestPrepareResumesAnInterruptedSetupOnRealDatabases(t *testing.T) {
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			p := server.stores(t, server.admin, server.password)
			main := *p.DataStores[p.DefaultStore].SQL
			admin := server.open(t, "")
			server.exec(t, admin, "CREATE DATABASE "+main.DatabaseName)
			// The version table exists without its row, and the update history table is missing.
			server.exec(t, server.open(t, main.DatabaseName), "CREATE TABLE schema_version(version_partition INT not null, "+
				"db_name VARCHAR(255) not null, creation_time TIMESTAMP, curr_version VARCHAR(64), "+
				"min_compatible_version VARCHAR(64), PRIMARY KEY (version_partition, db_name))")
			if err := Prepare(p, log.NewNoopLogger()); err != nil {
				t.Fatalf("Prepare = %v", err)
			}
			checkCurrent(t, p)
		})
	}
}

func TestPrepareSetsUpADatabaseWithViewsAndExtensionTablesOnRealDatabases(t *testing.T) {
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			p := server.stores(t, server.admin, server.password)
			main := *p.DataStores[p.DefaultStore].SQL
			server.exec(t, server.open(t, ""), "CREATE DATABASE "+main.DatabaseName)
			db := server.open(t, main.DatabaseName)
			server.exec(t, db, "CREATE VIEW report AS SELECT 1 AS one")
			if server.driver == "postgres" {
				// pg_stat_statements installs views; a table added to it stands for PostGIS's spatial_ref_sys.
				server.exec(t, db, "CREATE EXTENSION pg_stat_statements", "CREATE TABLE extension_owned (id INT)",
					"ALTER EXTENSION pg_stat_statements ADD TABLE extension_owned")
			}
			if err := Prepare(p, log.NewNoopLogger()); err != nil {
				t.Fatalf("Prepare = %v", err)
			}
			checkCurrent(t, p)
		})
	}
}

func TestPrepareUpgradesExistingDataOnRealDatabases(t *testing.T) {
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			p := server.stores(t, server.admin, server.password)
			main, vis := *p.DataStores[p.DefaultStore].SQL, *p.DataStores[p.VisibilityStore].SQL
			// Both databases at Temporal's first schema version, holding a namespace, a workflow and its visibility row.
			for _, store := range []struct {
				cfg    config.SQL
				schema string
			}{{main, "temporal"}, {vis, "visibility"}} {
				installVersion(t, server, store.cfg, schemaDirs[server.plugin]+"/"+store.schema, "1.0")
			}
			// IDs are 16 bytes: MySQL stores them as BINARY(16).
			id, run := []byte("namespace-id-001"), []byte("run-id-000000001")
			mainDB, visDB := server.open(t, main.DatabaseName), server.open(t, vis.DatabaseName)
			seed := []struct {
				db    *sql.DB
				query string
				args  []any
			}{
				{mainDB, "INSERT INTO namespaces (partition_id, id, name, notification_version, data, data_encoding, is_global) " +
					"VALUES (?, ?, ?, ?, ?, ?, ?)", []any{54321, id, "orders", 1, []byte{1}, "Proto3", false}},
				{mainDB, "INSERT INTO executions (shard_id, namespace_id, workflow_id, run_id, next_event_id, last_write_version, " +
					"data, data_encoding, state, state_encoding) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
					[]any{1, id, "order-1", run, 7, 0, []byte{2}, "Proto3", []byte{3}, "Proto3"}},
				{visDB, "INSERT INTO executions_visibility (namespace_id, run_id, start_time, execution_time, workflow_id, " +
					"workflow_type_name, status, encoding) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
					[]any{"namespace-id-0001", "run-id-0000000001", time.Now().UTC(), time.Now().UTC(), "order-1", "OrderFlow", 1, "Proto3"}},
			}
			for _, row := range seed {
				if _, err := row.db.Exec(server.bind(row.query), row.args...); err != nil {
					t.Fatalf("%s: %v", row.query, err)
				}
			}
			if err := Prepare(p, log.NewNoopLogger()); err != nil {
				t.Fatalf("Prepare = %v", err)
			}
			checkCurrent(t, p)
			var name, workflow, visWorkflow string
			var nextEvent int
			checks := []struct {
				db    *sql.DB
				query string
				args  []any
				dest  []any
			}{
				{mainDB, "SELECT name FROM namespaces WHERE id = ?", []any{id}, []any{&name}},
				{mainDB, "SELECT workflow_id, next_event_id FROM executions WHERE run_id = ?", []any{run}, []any{&workflow, &nextEvent}},
				{visDB, "SELECT workflow_id FROM executions_visibility WHERE run_id = ?", []any{"run-id-0000000001"}, []any{&visWorkflow}},
			}
			for _, c := range checks {
				if err := c.db.QueryRow(server.bind(c.query), c.args...).Scan(c.dest...); err != nil {
					t.Fatalf("%s: %v", c.query, err)
				}
			}
			if name != "orders" || workflow != "order-1" || nextEvent != 7 || visWorkflow != "order-1" {
				t.Errorf("after the upgrade: namespace %q, workflow %q at event %d, visibility %q", name, workflow, nextEvent, visWorkflow)
			}
		})
	}
}

func TestPrepareWithARoleLimitedToItsDatabases(t *testing.T) {
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			role := fmt.Sprintf("schema_role_%d", time.Now().UnixNano()%1_000_000)
			const rolePassword = "role-password" //nolint:gosec // a test role's password
			p := server.stores(t, role, rolePassword)
			main, vis := p.DataStores[p.DefaultStore].SQL.DatabaseName, p.DataStores[p.VisibilityStore].SQL.DatabaseName
			admin := server.open(t, "")
			if server.driver == "postgres" {
				// A DBA creates the databases for the role, and the role may not connect to the maintenance database.
				server.exec(t, admin, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", role, rolePassword),
					fmt.Sprintf("CREATE DATABASE %s OWNER %s", main, role), fmt.Sprintf("CREATE DATABASE %s OWNER %s", vis, role),
					"REVOKE CONNECT ON DATABASE postgres FROM PUBLIC")
				t.Cleanup(func() {
					server.exec(t, admin, "GRANT CONNECT ON DATABASE postgres TO PUBLIC")
					dropDatabase(t, adminSQL(server, main))
					dropDatabase(t, adminSQL(server, vis))
					server.exec(t, admin, "DROP ROLE "+role)
				})
			} else {
				server.exec(t, admin, fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY '%s'", role, rolePassword),
					"CREATE DATABASE "+main, "CREATE DATABASE "+vis,
					fmt.Sprintf("GRANT ALL ON %s.* TO '%s'@'%%'", main, role), fmt.Sprintf("GRANT ALL ON %s.* TO '%s'@'%%'", vis, role))
				t.Cleanup(func() { server.exec(t, admin, fmt.Sprintf("DROP USER '%s'@'%%'", role)) })
			}
			if err := Prepare(p, log.NewNoopLogger()); err != nil {
				t.Fatalf("Prepare as %s = %v", role, err)
			}
			checkCurrent(t, p)
		})
	}
}

// installVersion creates a database at an older schema version, as an earlier engine release would have left it.
func installVersion(t *testing.T, server server, cfg config.SQL, schemaName, version string) {
	t.Helper()
	server.exec(t, server.open(t, ""), "CREATE DATABASE "+cfg.DatabaseName)
	c, err := sqltool.NewConnection(&cfg, log.NewNoopLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := schema.NewSetupSchemaTask(c, &schema.SetupConfig{InitialVersion: initialVersion}, log.NewNoopLogger()).Run(); err != nil {
		t.Fatal(err)
	}
	update := &schema.UpdateConfig{DBName: cfg.DatabaseName, SchemaName: schemaName, TargetVersion: version}
	if err := schema.NewUpdateSchemaTask(c, update, log.NewNoopLogger()).Run(); err != nil {
		t.Fatal(err)
	}
	if got := readVersion(t, cfg); got != version {
		t.Fatalf("%s starts at %s, want %s", cfg.DatabaseName, got, version)
	}
}

func adminSQL(server server, name string) config.SQL {
	return config.SQL{PluginName: server.plugin, ConnectAddr: server.addr, User: server.admin, Password: server.password,
		DatabaseName: name}
}

func checkCurrent(t *testing.T, p config.Persistence) {
	t.Helper()
	versions := map[string]string{p.DefaultStore: pgschema.Version, p.VisibilityStore: pgschema.VisibilityVersion}
	if p.DataStores[p.DefaultStore].SQL.PluginName == "mysql8" {
		versions = map[string]string{p.DefaultStore: mysqlschema.Version, p.VisibilityStore: mysqlschema.VisibilityVersion}
	}
	for name, want := range versions {
		if got := readVersion(t, *p.DataStores[name].SQL); got != want {
			t.Errorf("%s version = %s, want %s", name, got, want)
		}
	}
}

func readVersion(t *testing.T, cfg config.SQL) string {
	t.Helper()
	c, err := sqltool.NewConnection(&cfg, log.NewNoopLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	version, err := c.ReadSchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func dropDatabase(t *testing.T, cfg config.SQL) {
	if err := sqltool.DoDropDatabase(&cfg, "", log.NewNoopLogger()); err != nil {
		t.Logf("unable to drop %s: %v", cfg.DatabaseName, err)
	}
}

func TestASchemaChangeEndsWithItsLockSession(t *testing.T) {
	for _, server := range realServers(t) {
		if server.driver != "postgres" {
			continue // MySQL holds the lock on a session of its own; see TestMySQLStopsWhenItsLockSessionEnds.
		}
		t.Run(server.plugin, func(t *testing.T) {
			cfg := *server.stores(t, server.admin, server.password).DataStores["default"].SQL
			admin := server.open(t, "")
			server.exec(t, admin, "CREATE DATABASE "+cfg.DatabaseName)
			first, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if err := first.lock(log.NewNoopLogger()); err != nil {
				t.Fatal(err)
			}
			// A schema change is running when the database ends the session that holds the lock.
			done := make(chan error, 1)
			go func() { done <- first.Exec("CREATE TABLE inflight AS SELECT 1 AS s FROM pg_sleep(30)") }()
			var id int64
			for deadline := time.Now().Add(10 * time.Second); ; {
				if admin.QueryRow("SELECT pid FROM pg_stat_activity WHERE datname = $1 AND state = 'active' AND "+
					"query LIKE 'CREATE TABLE%'", cfg.DatabaseName).Scan(&id) == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the schema change never started")
				}
				time.Sleep(50 * time.Millisecond)
			}
			server.exec(t, admin, fmt.Sprintf("SELECT pg_terminate_backend(%d)", id))
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the running schema change completed after its session ended")
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the running schema change outlived its session")
			}
			// The next node takes the lock while the first node still has its connection.
			next, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			locked := make(chan error, 1)
			go func() { locked <- next.lock(log.NewNoopLogger()) }()
			select {
			case err := <-locked:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the next node could not take the lock")
			}
			defer func() { _ = next.unlock() }()
			// The first node cannot change the schema on a new session alongside it.
			if err := first.Exec("CREATE TABLE after_loss (id INT)"); err == nil {
				t.Fatal("a schema change ran after the lock's session ended")
			}
			tables, err := next.ownTables()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(tables, "inflight") || slices.Contains(tables, "after_loss") {
				t.Fatalf("tables = %v, want neither schema change applied", tables)
			}
		})
	}
}

func TestMySQLStopsWhenItsLockSessionEnds(t *testing.T) {
	for _, server := range realServers(t) {
		if server.driver != "mysql" {
			continue
		}
		t.Run(server.plugin, func(t *testing.T) {
			cfg := *server.stores(t, server.admin, server.password).DataStores["default"].SQL
			admin := server.open(t, "")
			server.exec(t, admin, "CREATE DATABASE "+cfg.DatabaseName)
			first, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if err := first.lock(log.NewNoopLogger()); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := admin.QueryRow("SELECT IS_USED_LOCK(?)", schemaLockName(cfg.DatabaseName)).Scan(&id); err != nil {
				t.Fatal(err)
			}
			server.exec(t, admin, fmt.Sprintf("KILL %d", id))
			// The killed connection fails, or its replacement is refused; either way no change runs.
			if err := first.Exec("CREATE TABLE after_loss (id INT)"); err == nil {
				t.Fatal("Exec after the lock's session ended succeeded, want an error")
			}
			next, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			if err := next.lock(log.NewNoopLogger()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = next.unlock() }()
			if tables, err := next.ownTables(); err != nil || slices.Contains(tables, "after_loss") {
				t.Fatalf("tables = %v, %v; want the change refused", tables, err)
			}
		})
	}
}

func TestSelectServers(t *testing.T) {
	if s, err := selectServers("", ""); err != nil || len(s) != 0 {
		t.Errorf("none named: %v, %v", s, err)
	}
	if s, err := selectServers("mysql", "pw"); err != nil || len(s) != 1 || s[0].driver != "mysql" {
		t.Errorf("mysql: %v, %v", s, err)
	}
	if s, err := selectServers("postgresql mysql", "pw"); err != nil || len(s) != 2 {
		t.Errorf("both: %v, %v", s, err)
	}
	if _, err := selectServers("oracle", "pw"); err == nil || !strings.Contains(err.Error(), `unknown database "oracle"`) {
		t.Errorf("unknown database: %v", err)
	}
	if _, err := selectServers("postgresql", ""); err == nil || !strings.Contains(err.Error(), testDBPasswordEnv) {
		t.Errorf("no password: %v", err)
	}
}

func TestLockWaitNamesTheHolderAndTimesOut(t *testing.T) {
	saved := lockTimeout
	t.Cleanup(func() { lockTimeout = saved })
	lockTimeout = 2 * time.Second
	ownID := map[string]string{"postgres": "SELECT pg_backend_pid()", "mysql": "SELECT CONNECTION_ID()"}
	for _, server := range realServers(t) {
		t.Run(server.plugin, func(t *testing.T) {
			cfg := *server.stores(t, server.admin, server.password).DataStores["default"].SQL
			admin := server.open(t, "")
			server.exec(t, admin, "CREATE DATABASE "+cfg.DatabaseName)
			first, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if err := first.lock(log.NewNoopLogger()); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := first.(*singleSession).db.QueryRow(ownID[server.driver]).Scan(&id); err != nil {
				t.Fatal(err)
			}
			next, err := openSession(&cfg, log.NewNoopLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			err = next.lock(log.NewNoopLogger())
			want := fmt.Sprintf("another session (ID %d) has held the schema lock %q in database %s", id,
				schemaLockName(cfg.DatabaseName), cfg.DatabaseName)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("second lock = %v, want %q", err, want)
			}
			if err := first.unlock(); err != nil {
				t.Fatal(err)
			}
			if err := next.lock(log.NewNoopLogger()); err != nil {
				t.Fatalf("lock after release = %v", err)
			}
		})
	}
}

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
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/server/common/config"
	"go.temporal.io/server/common/log"
	mysqlschema "go.temporal.io/server/schema/mysql/v8"
	pgschema "go.temporal.io/server/schema/postgresql/v12"
)

type fakeConn struct {
	name    string
	version string
	tables  []string
	// foreign are tables a database lists that are not its own: views and extension tables.
	foreign   []string
	execs     []string
	created   []string
	closed    bool
	createErr error
	listErr   error
	readErr   error
	execErr   map[string]error
	// endAfter ends the session during that Exec call, as if the database ended it while the statement ran.
	endAfter int
	ended    bool
	afterEnd []string
}

func (f *fakeConn) Exec(stmt string, _ ...any) error {
	if f.ended {
		f.afterEnd = append(f.afterEnd, stmt)
		return driver.ErrBadConn
	}
	f.execs = append(f.execs, stmt)
	if len(f.execs) == f.endAfter {
		f.ended = true
		return driver.ErrBadConn
	}
	for prefix, err := range f.execErr {
		if strings.HasPrefix(stmt, prefix) {
			return err
		}
	}
	return nil
}

func (f *fakeConn) DropAllTables() error { return nil }

func (f *fakeConn) CreateSchemaVersionTables() error {
	if f.ended {
		return driver.ErrBadConn
	}
	for _, table := range []string{versionTable, historyTable} {
		if !slices.Contains(f.tables, table) {
			f.tables = append(f.tables, table)
		}
	}
	return nil
}

func (f *fakeConn) ReadSchemaVersion() (string, error) {
	if f.ended {
		return "", driver.ErrBadConn
	}
	if f.readErr != nil {
		return "", f.readErr
	}
	if f.version == "" {
		return "", sql.ErrNoRows
	}
	return f.version, nil
}

// schemaExecs leaves out the lock statements, which run on the same session as the schema changes.
func (f *fakeConn) schemaExecs() []string {
	return slices.DeleteFunc(slices.Clone(f.execs), isLockStatement)
}

func isLockStatement(stmt string) bool {
	return strings.Contains(stmt, "_LOCK(") || strings.Contains(stmt, "advisory_")
}

func (f *fakeConn) UpdateSchemaVersion(newVersion string, _ string) error {
	if f.ended {
		return driver.ErrBadConn
	}
	f.version = newVersion
	return nil
}

func (f *fakeConn) WriteSchemaUpdateLog(string, string, string, string) error {
	if f.ended {
		return driver.ErrBadConn
	}
	return nil
}
func (f *fakeConn) Close()       { f.closed = true }
func (f *fakeConn) Type() string { return "sql" }

func (f *fakeConn) CreateDatabase(name string) error {
	f.created = append(f.created, name)
	return f.createErr
}

func (f *fakeConn) ownTables() ([]string, error) {
	return slices.DeleteFunc(slices.Clone(f.tables), func(t string) bool { return slices.Contains(f.foreign, t) }),
		f.listErr
}

type fakeServer struct {
	conns    map[string]*fakeConn
	openErr  map[string]error
	opened   []*config.SQL
	sessions []*config.SQL
}

func newFakeServer() *fakeServer {
	return &fakeServer{conns: map[string]*fakeConn{
		"":                    {name: ""},
		"temporal":            {name: "temporal"},
		"temporal_visibility": {name: "temporal_visibility"},
	}, openErr: map[string]error{}}
}

// fakeSession is the single session a store's lock and schema changes share; its lock statements are recorded with
// the schema statements.
type fakeSession struct {
	*fakeConn
	statements [3]string
}

func (f fakeSession) lock(log.Logger) error { return f.Exec(f.statements[0], schemaLockName(f.name)) }
func (f fakeSession) unlock() error         { return f.Exec(f.statements[1], schemaLockName(f.name)) }

func (s *fakeServer) openSession(cfg *config.SQL, logger log.Logger) (session, error) {
	s.sessions = append(s.sessions, cfg)
	c, err := s.open(cfg, logger)
	if err != nil {
		return nil, err
	}
	//revive:disable-next-line:unchecked-type-assertion
	return fakeSession{c.(*fakeConn), lockStatements[schemaDirs[cfg.PluginName]]}, nil
}

func (s *fakeServer) prepare(p config.Persistence) error {
	return prepare(p, s.open, s.openSession, log.NewNoopLogger())
}

func (s *fakeServer) open(cfg *config.SQL, _ log.Logger) (conn, error) {
	s.opened = append(s.opened, cfg)
	if err := s.openErr[cfg.DatabaseName]; err != nil {
		return nil, err
	}
	return s.conns[cfg.DatabaseName], nil
}

func persistence(plugin string) config.Persistence {
	sql := func(name string) *config.SQL {
		return &config.SQL{PluginName: plugin, DatabaseName: name, ConnectAddr: "db:5432", MaxConns: 20, MaxIdleConns: 20}
	}
	return config.Persistence{
		DefaultStore:    "default",
		VisibilityStore: "visibility",
		DataStores: map[string]config.DataStore{
			"default":    {SQL: sql("temporal")},
			"visibility": {SQL: sql("temporal_visibility")},
		},
	}
}

func TestPrepareSetsUpEmptyDatabases(t *testing.T) {
	for plugin, want := range map[string]struct{ lock, unlock, version, visibility string }{
		"postgres12":     {"SELECT CASE WHEN pg_try_advisory_lock", "SELECT pg_advisory_unlock", pgschema.Version, pgschema.VisibilityVersion},
		"postgres12_pgx": {"SELECT CASE WHEN pg_try_advisory_lock", "SELECT pg_advisory_unlock", pgschema.Version, pgschema.VisibilityVersion},
		"mysql8":         {"SELECT GET_LOCK", "SELECT RELEASE_LOCK", mysqlschema.Version, mysqlschema.VisibilityVersion},
	} {
		t.Run(plugin, func(t *testing.T) {
			s := newFakeServer()
			if err := s.prepare(persistence(plugin)); err != nil {
				t.Fatalf("prepare = %v", err)
			}
			server, main, vis := s.conns[""], s.conns["temporal"], s.conns["temporal_visibility"]
			if !slices.Equal(server.created, []string{"temporal", "temporal_visibility"}) {
				t.Errorf("created = %v, want both databases", server.created)
			}
			if len(server.execs) != 0 {
				t.Errorf("statements = %v on the server connection, want none", server.execs)
			}
			for _, c := range []*fakeConn{main, vis} {
				first, last := c.execs[0], c.execs[len(c.execs)-1]
				if n := len(slices.DeleteFunc(slices.Clone(c.execs), func(s string) bool { return !isLockStatement(s) })); n != 2 ||
					!strings.HasPrefix(first, want.lock) || !strings.HasPrefix(last, want.unlock) {
					t.Errorf("%s: first %q, last %q, %d lock statements; want the schema changes inside the lock on "+
						"their own session", c.name, first, last, n)
				}
			}
			if main.version != want.version || vis.version != want.visibility {
				t.Errorf("versions = %s, %s, want %s, %s", main.version, vis.version, want.version, want.visibility)
			}
			if len(main.schemaExecs()) == 0 || len(vis.execs) == 0 {
				t.Error("no schema statements ran")
			}
			if !server.closed || !main.closed || !vis.closed {
				t.Error("a connection was left open")
			}
			if c := s.opened[0]; c.DatabaseName != "" || c.MaxConns != 1 || c.MaxIdleConns != 1 || c.MaxConnLifetime != 0 {
				t.Errorf("server connection = %+v, want one connection to the default database", c)
			}
			if len(s.sessions) != 2 || s.sessions[0].DatabaseName != "temporal" ||
				s.sessions[1].DatabaseName != "temporal_visibility" {
				t.Errorf("sessions = %v, want one for each database", s.sessions)
			}
		})
	}
}

func TestPrepareLeavesCurrentDatabasesAlone(t *testing.T) {
	s := newFakeServer()
	s.conns["temporal"].tables = []string{versionTable, historyTable, "executions"}
	s.conns["temporal"].version = pgschema.Version
	s.conns["temporal_visibility"].tables = []string{versionTable, historyTable}
	s.conns["temporal_visibility"].version = pgschema.VisibilityVersion
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v", err)
	}
	for _, name := range []string{"temporal", "temporal_visibility"} {
		if execs := s.conns[name].schemaExecs(); len(execs) != 0 {
			t.Errorf("%s ran %d statements, want none", name, len(execs))
		}
	}
}

func TestPrepareAppliesOnlyNewerVersions(t *testing.T) {
	s := newFakeServer()
	s.conns["temporal"].tables = []string{versionTable, historyTable}
	s.conns["temporal"].version = "1.18"
	s.conns["temporal_visibility"].tables = []string{versionTable, historyTable}
	s.conns["temporal_visibility"].version = pgschema.VisibilityVersion
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v", err)
	}
	if got := s.conns["temporal"].version; got != pgschema.Version {
		t.Fatalf("version = %s, want %s", got, pgschema.Version)
	}
	if n := len(s.conns["temporal"].schemaExecs()); n == 0 || n > 20 {
		t.Fatalf("ran %d statements, want only the last version's", n)
	}
}

func TestPrepareUsesDatabasesItCannotCreate(t *testing.T) {
	s := newFakeServer()
	s.conns[""].createErr = errors.New("permission denied to create database")
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v, want the existing databases used", err)
	}
	if s.conns["temporal"].version != pgschema.Version {
		t.Fatal("the schema was not installed")
	}
}

func TestPrepareWorksWithoutTheMaintenanceDatabase(t *testing.T) {
	s := newFakeServer()
	s.openErr[""] = errors.New(`permission denied for database "postgres"`)
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v, want the DBA-created databases used", err)
	}
	if s.conns["temporal"].version != pgschema.Version || s.conns["temporal_visibility"].version != pgschema.VisibilityVersion {
		t.Fatal("the schemas were not installed")
	}
}

func TestPrepareResumesAnInterruptedSetup(t *testing.T) {
	for name, tables := range map[string][]string{
		"version table without its row": {versionTable, historyTable},
		"no update history table":       {versionTable},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeServer()
			s.conns["temporal"].tables = slices.Clone(tables)
			if err := s.prepare(persistence("postgres12")); err != nil {
				t.Fatalf("prepare = %v", err)
			}
			main := s.conns["temporal"]
			if main.version != pgschema.Version || !slices.Contains(main.tables, historyTable) {
				t.Fatalf("version = %q, tables = %v; want the setup finished and the schema current", main.version, main.tables)
			}
		})
	}
}

func TestPrepareRefusesAnUnversionedDatabaseWithTables(t *testing.T) {
	for name, tables := range map[string][]string{
		"a copy made for another name":   {versionTable, historyTable, "namespaces", "executions"},
		"another application's database": {"orders"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newFakeServer()
			s.conns["temporal"].tables = slices.Clone(tables)
			err := s.prepare(persistence("postgres12"))
			if err == nil || !strings.Contains(err.Error(), "database temporal has tables (") ||
				!strings.Contains(err.Error(), "no schema version recorded for this name") {
				t.Fatalf("prepare = %v, want the refusal", err)
			}
			if main := s.conns["temporal"]; main.version != "" || len(main.execs) > 0 && slices.ContainsFunc(main.execs,
				func(e string) bool { return strings.Contains(e, "CREATE TABLE") }) {
				t.Fatalf("version = %q, execs = %v; want nothing written", main.version, main.execs)
			}
		})
	}
	if got := otherTables([]string{"f", versionTable, "e", "d", "c", "b", "a", historyTable}); !slices.Equal(got,
		[]string{"a", "b", "c", "d", "e", "..."}) {
		t.Errorf("otherTables = %q", got)
	}
}

func TestPrepareSetsUpADatabaseHoldingOnlyViewsAndExtensionTables(t *testing.T) {
	s := newFakeServer()
	extras := []string{"pg_stat_statements", "spatial_ref_sys", "geometry_columns"}
	s.conns["temporal"].tables, s.conns["temporal"].foreign = slices.Clone(extras), extras
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v", err)
	}
	if main := s.conns["temporal"]; main.version != pgschema.Version {
		t.Fatalf("version = %q, want the schema set up", main.version)
	}
}

func TestPrepareSkipsStoresWithoutASchemaHere(t *testing.T) {
	for name, p := range map[string]config.Persistence{
		"sqlite":    persistence("sqlite"),
		"cassandra": {DefaultStore: "default", DataStores: map[string]config.DataStore{"default": {}}},
	} {
		s := newFakeServer()
		if err := s.prepare(p); err != nil || len(s.opened) != 0 {
			t.Errorf("%s: prepare = %v after %d connections, want nil and none", name, err, len(s.opened))
		}
	}
}

func TestPrepareErrors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		breakIt func(*fakeServer)
		want    string
	}{
		{"server and database unreachable", func(s *fakeServer) { s.openErr[""], s.openErr["temporal"] = boom, boom },
			"unable to connect to the database server to create databases: boom"},
		{"lock refused", func(s *fakeServer) {
			s.conns["temporal"].execErr = map[string]error{"SELECT CASE WHEN pg_try_advisory_lock": boom}
		}, "unable to take the schema lock in database temporal: boom"},
		{"lock lost", func(s *fakeServer) { s.conns["temporal_visibility"].endAfter = 2 },
			"lost the schema lock in database temporal_visibility"},
		{"database unreachable", func(s *fakeServer) { s.openErr["temporal"] = boom }, "unable to connect to database temporal: boom"},
		{"visibility unreachable", func(s *fakeServer) { s.openErr["temporal_visibility"] = boom },
			"unable to connect to database temporal_visibility: boom"},
		{"version unreadable", func(s *fakeServer) {
			s.conns["temporal"].tables = []string{versionTable, historyTable}
			s.conns["temporal"].readErr = boom
		}, "unable to read the schema version of database temporal: boom"},
		{"cannot create or read", func(s *fakeServer) {
			s.conns[""].createErr = errors.New("permission denied")
			s.conns["temporal"].listErr = boom
		}, "unable to create database temporal: permission denied"},
		{"cannot read tables", func(s *fakeServer) { s.conns["temporal_visibility"].listErr = boom },
			"unable to read the tables of database temporal_visibility: boom"},
		{"update fails", func(s *fakeServer) { s.conns["temporal"].execErr = map[string]error{"CREATE": boom} },
			"unable to update the schema of database temporal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeServer()
			tt.breakIt(s)
			err := s.prepare(persistence("postgres12"))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("prepare = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestPrepareKeepsGoingWhenTheUnlockFails(t *testing.T) {
	s := newFakeServer()
	s.conns["temporal"].execErr = map[string]error{"SELECT pg_advisory_unlock": errors.New("connection reset")}
	if err := s.prepare(persistence("postgres12")); err != nil {
		t.Fatalf("prepare = %v, want nil: the lock goes with the connection", err)
	}
}

func TestPrepareStopsWhenTheLockSessionEnds(t *testing.T) {
	// The session ends while the first schema statement runs, or a few statements later.
	for _, endAfter := range []int{2, 6} {
		s := newFakeServer()
		main := s.conns["temporal"]
		main.endAfter = endAfter
		err := s.prepare(persistence("postgres12"))
		if err == nil || !strings.Contains(err.Error(), "lost the schema lock in database temporal") {
			t.Fatalf("end after %d: prepare = %v, want the lost lock reported", endAfter, err)
		}
		if len(main.execs) != endAfter || slices.ContainsFunc(main.afterEnd, func(stmt string) bool {
			return stmt != "SELECT 1" && !strings.HasPrefix(stmt, "SELECT pg_advisory_unlock")
		}) {
			t.Errorf("end after %d: ran %d statements, then tried %v; want no schema change after the session ended",
				endAfter, len(main.execs), main.afterEnd)
		}
		if len(s.sessions) != 1 || len(s.conns["temporal_visibility"].execs) != 0 {
			t.Errorf("end after %d: the visibility database was prepared after the lost lock", endAfter)
		}
		if !main.closed {
			t.Errorf("end after %d: the session was left open", endAfter)
		}
	}
}

func TestMySQLDialRefusesASecondConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	dial := dialOnce("tcp")
	c, err := dial(context.Background(), l.Addr().String())
	if err != nil {
		t.Fatalf("first dial = %v, want a connection", err)
	}
	defer func() { _ = c.Close() }()
	if _, err := dial(context.Background(), l.Addr().String()); !errors.Is(err, errSessionEnded) {
		t.Fatalf("second dial = %v, want %v", err, errSessionEnded)
	}
}

func TestSchemaLockNameIsPerDatabaseAndFitsMySQL(t *testing.T) {
	if got := schemaLockName("temporal"); got != "workflow-engine-schema:temporal" {
		t.Errorf("short name = %q", got)
	}
	long := strings.Repeat("d", 64)
	got := schemaLockName(long)
	if len(got) > maxLockName || got == schemaLockName(long[:63]+"e") || !strings.HasPrefix(got, lockName+":") {
		t.Errorf("long name = %q (%d characters), want a distinct hash within %d", got, len(got), maxLockName)
	}
	if schemaLockName("temporal") == schemaLockName("temporal_visibility") {
		t.Error("two databases share a lock name")
	}
}

func TestWaitForLockGivesUpWithADiagnostic(t *testing.T) {
	savedRetry, savedTimeout := lockRetry, lockTimeout
	t.Cleanup(func() { lockRetry, lockTimeout = savedRetry, savedTimeout })
	lockRetry, lockTimeout = 0, 15*time.Minute
	clock := time.Now()
	tries := 0
	w := lockWait{
		try:  func() (int, error) { tries++; clock = clock.Add(time.Minute); return 0, nil },
		name: "workflow-engine-schema:temporal", database: "temporal", hint: "end it with KILL <id>",
		holder: func() string { return "42" },
	}
	err := waitForLock(log.NewNoopLogger(), w, func() time.Time { return clock })
	if err == nil || !strings.Contains(err.Error(), `session (ID 42) has held the schema lock "workflow-engine-schema:temporal" `+
		"in database temporal for 15m0s; end it with KILL <id>") {
		t.Fatalf("err = %v", err)
	}
	if tries != 15 {
		t.Errorf("tries = %d, want 15 (one a minute until the timeout)", tries)
	}
	w.try = func() (int, error) { return 1, nil }
	if err := waitForLock(log.NewNoopLogger(), w, time.Now); err != nil {
		t.Errorf("free lock: %v", err)
	}
	w.try = func() (int, error) { return 0, errors.New("connection reset") }
	if err := waitForLock(log.NewNoopLogger(), w, time.Now); err == nil || err.Error() != "connection reset" {
		t.Errorf("failing try: %v", err)
	}
}

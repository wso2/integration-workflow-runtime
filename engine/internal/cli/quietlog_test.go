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

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/service/history/shard"
)

type recordingLogger struct {
	log.Logger
	debug, errors, warns []string
}

func (r *recordingLogger) Debug(msg string, _ ...tag.Tag) { r.debug = append(r.debug, msg) }
func (r *recordingLogger) Error(msg string, _ ...tag.Tag) { r.errors = append(r.errors, msg) }
func (r *recordingLogger) Warn(msg string, _ ...tag.Tag)  { r.warns = append(r.warns, msg) }

func TestQuietLoggerDowngradesExpectedWarnings(t *testing.T) {
	rec := &recordingLogger{Logger: log.NewNoopLogger()}
	q := newQuietLogger(rec)
	q.Warn("HTTP API port has not been set. Nexus HTTP endpoints will not be available.")
	q.Warn("Disk almost full")
	if !slices.Equal(rec.debug, []string{"HTTP API port has not been set. Nexus HTTP endpoints will not be available."}) ||
		!slices.Equal(rec.warns, []string{"Disk almost full"}) {
		t.Fatalf("debug = %v, warns = %v", rec.debug, rec.warns)
	}
}

func TestQuietLoggerDowngradesTransientStartupErrors(t *testing.T) {
	rec := &recordingLogger{Logger: log.NewNoopLogger()}
	clock := time.Now()
	q := newQuietLogger(rec)
	q.now = func() time.Time { return clock }
	// Before the services start (a long schema preparation) nothing is downgraded, and no time is used up.
	q.Error("Queue reader unable to retrieve tasks", tag.Error(shard.ErrShardStatusUnknown))
	if len(rec.debug) != 0 || len(rec.errors) != 1 {
		t.Fatalf("before the grace period: debug = %v, errors = %v", rec.debug, rec.errors)
	}
	rec.errors = nil
	clock = clock.Add(startupGrace + time.Minute)
	q.startGrace()
	q.Error("Queue reader unable to retrieve tasks", tag.Error(shard.ErrShardStatusUnknown))
	q.Error("error fetching user data from parent", tag.Error(errors.New("Not enough hosts to serve the request")))
	q.Error("Unable to call matching.PollWorkflowTaskQueue.", tag.Error(errors.New("context canceled")))
	q.Error("Operation failed with internal error.", tag.Error(errors.New("SaveClusterMetadata encountered version mismatch")))
	q.Error("Persistence failure", tag.Error(errors.New("connection refused")))
	q.Error("No error tag")
	if len(rec.debug) != 4 || len(rec.errors) != 2 {
		t.Fatalf("during the grace period: debug = %v, errors = %v", rec.debug, rec.errors)
	}
	clock = clock.Add(startupGrace + time.Second)
	q.Error("Queue reader unable to retrieve tasks", tag.Error(shard.ErrShardStatusUnknown))
	if len(rec.errors) != 3 {
		t.Fatalf("after the grace period the error was not logged as an error: %v", rec.errors)
	}
}

func TestQuietLoggerKeepsTheCallersSourcePosition(t *testing.T) {
	file := filepath.Join(t.TempDir(), "engine.log")
	l := newQuietLogger(log.NewZapLogger(log.BuildZapLogger(log.Config{Level: "debug", OutputFile: file})))
	l.startGrace()
	// Temporal builds component loggers with log.With, so those must keep the caller's position too.
	with := log.With(l, tag.NewStringTag("component", "test"))
	for _, q := range []log.Logger{l, with} {
		if _, ok := q.(quietLogger); !ok {
			t.Fatalf("%T is not a quiet logger", q)
		}
	}
	_, _, line, _ := runtime.Caller(0)
	l.Info("info")
	l.Warn("warn")
	l.Debug("debug")
	l.Error("error")
	l.Error("transient", tag.Error(shard.ErrShardStatusUnknown))
	with.Info("with info")
	with.Error("with error")
	with.Error("with transient", tag.Error(shard.ErrShardStatusUnknown))
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for entry := range strings.Lines(string(data)) {
		var e map[string]any
		if err := json.Unmarshal([]byte(entry), &e); err != nil {
			t.Fatalf("%v: %s", err, entry)
		}
		got = append(got, fmt.Sprintf("%s %s %s", e["msg"], e["level"],
			filepath.Base(fmt.Sprint(e[tag.LoggingCallAtKey]))))
	}
	want := []string{}
	for i, m := range []struct{ msg, level string }{{"info", "info"}, {"warn", "warn"}, {"debug", "debug"},
		{"error", "error"}, {"transient", "debug"}, {"with info", "info"}, {"with error", "error"},
		{"with transient", "debug"}} {
		want = append(want, fmt.Sprintf("%s %s quietlog_test.go:%d", m.msg, m.level, line+1+i))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
}

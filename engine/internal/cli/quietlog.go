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
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
)

// startupGrace is how long after start the transient errors below are logged at debug level. While the services
// join the membership ring and acquire history shards, Temporal logs them at error level and retries; after the
// grace period they are logged as errors again, so a lasting problem still shows.
const startupGrace = 2 * time.Minute

// transientCauses are the error texts of those start-up conditions.
var transientCauses = []string{
	"Not enough hosts to serve the request",            // a service has not joined the membership ring yet
	"shard status unknown",                             // a history shard is still being acquired
	"context canceled",                                 // a call cut short while the ring settles
	"SaveClusterMetadata encountered version mismatch", // services racing to record the cluster on a first start
	"Frontend is not healthy yet",                      // a client checked health before the frontend was ready
}

// quietLogger logs transient start-up errors at debug level during the grace period, everything else unchanged.
type quietLogger struct {
	log.Logger
	// errors skips the frame Error adds, so the logged source position is the caller's; promoted methods add none.
	errors log.Logger
	// until is when the grace period ends, in Unix nanoseconds; 0 until startGrace. Derived loggers share it.
	until *atomic.Int64
	now   func() time.Time
}

// newQuietLogger returns a logger whose grace period begins at startGrace, not before: schema preparation can
// wait minutes for another node, and the services' start-up errors come only after it.
func newQuietLogger(l log.Logger) quietLogger {
	return wrapQuiet(l, new(atomic.Int64), time.Now)
}

func wrapQuiet(l log.Logger, until *atomic.Int64, now func() time.Time) quietLogger {
	errs := l
	if s, ok := l.(log.SkipLogger); ok {
		errs = s.Skip(1)
	}
	return quietLogger{Logger: l, errors: errs, until: until, now: now}
}

// startGrace begins the grace period; call it as the services start.
func (q quietLogger) startGrace() {
	q.until.Store(q.now().Add(startupGrace).UnixNano())
}

func (q quietLogger) inGrace() bool {
	until := q.until.Load()
	return until != 0 && q.now().UnixNano() < until
}

// With keeps the logger underneath doing the tagging, as Temporal's generic wrapper would log its own position.
func (q quietLogger) With(tags ...tag.Tag) log.Logger {
	return wrapQuiet(log.With(q.Logger, tags...), q.until, q.now)
}

func (q quietLogger) Skip(extraSkip int) log.Logger {
	if s, ok := q.Logger.(log.SkipLogger); ok {
		return wrapQuiet(s.Skip(extraSkip), q.until, q.now)
	}
	return q
}

// expectedWarnings are warnings about settings the engine leaves off on purpose; they are logged at debug level.
var expectedWarnings = []string{
	"HTTP API port has not been set", // dev mode keeps the HTTP API off unless --http asks for it
}

func (q quietLogger) Warn(msg string, tags ...tag.Tag) {
	for _, w := range expectedWarnings {
		if strings.HasPrefix(msg, w) {
			q.errors.Debug(msg, tags...)
			return
		}
	}
	q.errors.Warn(msg, tags...)
}

func (q quietLogger) Error(msg string, tags ...tag.Tag) {
	if q.inGrace() && transient(tags) {
		q.errors.Debug(msg, tags...)
		return
	}
	q.errors.Error(msg, tags...)
}

func transient(tags []tag.Tag) bool {
	text := errorText(tags)
	if text == "" {
		return false
	}
	for _, cause := range transientCauses {
		if strings.Contains(text, cause) {
			return true
		}
	}
	return false
}

// errorText is the text of the "error" tag, or empty.
func errorText(tags []tag.Tag) string {
	for _, t := range tags {
		if t.Key() == "error" {
			return fmt.Sprint(t.Value())
		}
	}
	return ""
}

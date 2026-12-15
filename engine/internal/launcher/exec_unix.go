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

//go:build unix

package launcher

import (
	"os"
	"syscall"
)

// execEngine replaces this process with the engine, so signals and the exit code are the engine's own.
func execEngine(engine string, args []string) (int, error) {
	return 1, syscall.Exec(engine, append([]string{engine}, args...), os.Environ()) //nolint:gosec // the runtime's own engine
}

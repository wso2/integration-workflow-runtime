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

import ballerina/test;
import ballerina/workflow;

@test:Config {groups: ["full", "child-workflows"]}
function testParentStartsAndWaitsForChild() returns error? {
    string id = check workflow:run(parentStartsAndWaitsWorkflow, {id: "c1"});
    string result = check workflow:waitForResult(id, timeout = resultTimeout);
    test:assertEquals(result, "parent+child-c1");
}

@test:Config {groups: ["full", "child-workflows"]}
function testParentCallsChild() returns error? {
    string id = check workflow:run(parentCallsWorkflow, {id: "c2"});
    string result = check workflow:waitForResult(id, timeout = resultTimeout);
    test:assertEquals(result, "called+child-c2");
}

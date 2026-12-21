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

package runtimeconfig

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"go.temporal.io/server/common/dynamicconfig"
)

// DevOptions configure a development engine: every service, SQLite, no runtime.toml.
type DevOptions struct {
	// IP the engine listens on and advertises; 127.0.0.1 keeps it on this machine.
	IP string
	// Port of the frontend; the other services use the default offsets from it (7233: 7234-7243).
	Port int
	// DBFile keeps the data in this SQLite file; empty keeps it in memory, lost on exit.
	DBFile string
	// LogLevel is debug, info, warn or error.
	LogLevel string
	// HTTP also serves Temporal's HTTP API on Port+10, without authorization, for loopback Host headers only.
	HTTP bool
}

// ClusterName is the name of the engine's single cluster, which namespaces created before start must name.
const ClusterName = clusterName

// Dev returns the configuration of a development engine, validated like a runtime.toml.
func Dev(o DevOptions) (*Runtime, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "[engine]\nbindAddress = %q\nlogLevel = %q\n", o.IP, o.LogLevel)
	if net.ParseIP(o.IP).IsUnspecified() {
		// Every interface still needs one address the services advertise to each other.
		b.WriteString("broadcastAddress = \"auto\"\n")
	}
	fmt.Fprintf(&b, "[engine.ports]\nfrontend = %d\nfrontendHttp = %d\ninternalFrontend = %d\n", o.Port, o.Port+10, o.Port+3)
	fmt.Fprintf(&b, "history = %d\nmatching = %d\nworker = %d\n", o.Port+1, o.Port+2, o.Port+6)
	b.WriteString("[database]\ntype = \"sqlite\"\n")
	if o.DBFile == "" {
		b.WriteString("inMemory = true\n")
	} else {
		b.WriteString("path = " + strconv.Quote(o.DBFile) + "\n")
	}
	rt, err := parse([]byte(b.String()), os.LookupEnv)
	if err != nil {
		return nil, err
	}
	rt.Dev = true
	frontend := rt.Temporal.Services["frontend"]
	if !o.HTTP {
		// Off by default: any web page the developer opens can POST to an unauthenticated port on 127.0.0.1.
		frontend.RPC.HTTPPort = 0
		rt.Temporal.Services["frontend"] = frontend
		return rt, nil
	}
	rt.LimitHTTPHosts()
	return rt, nil
}

// LimitHTTPHosts keeps the frontend's HTTP API to loopback Host headers and the address it listens on, so a
// DNS-rebinding page cannot read it back; for an engine without authorization. A configured list is kept.
func (rt *Runtime) LimitHTTPHosts() {
	frontend := rt.Temporal.Services["frontend"]
	if frontend.RPC.HTTPPort == 0 {
		return
	}
	key := dynamicconfig.FrontendHTTPAllowedHosts.Key()
	if _, set := rt.DynamicConfig[key]; set {
		return
	}
	if rt.DynamicConfig == nil {
		rt.DynamicConfig = dynamicconfig.StaticClient{}
	}
	rt.DynamicConfig[key] = httpHosts(frontend.RPC.BindOnIP, rt.Temporal.Global.Membership.BroadcastAddress,
		frontend.RPC.HTTPPort)
}

// httpHosts are loopback names and the listening address (the advertised one for a wildcard) on the HTTP port.
func httpHosts(ip, broadcast string, port int) []string {
	p := strconv.Itoa(port)
	hosts := []string{net.JoinHostPort("localhost", p), net.JoinHostPort("127.0.0.1", p), net.JoinHostPort("::1", p)}
	listen := net.ParseIP(ip)
	switch {
	case listen.IsUnspecified():
		hosts = append(hosts, net.JoinHostPort(broadcast, p))
	case !listen.IsLoopback():
		hosts = append(hosts, net.JoinHostPort(ip, p))
	}
	return hosts
}

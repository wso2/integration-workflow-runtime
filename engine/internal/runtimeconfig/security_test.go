// Copyright (c) 2026, WSO2 LLC. (http://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/server/common/dynamicconfig"
)

const sqliteDB = "[database]\ntype = \"sqlite\"\ninMemory = true\n"

func mustParseRuntime(t *testing.T, toml string) *Runtime {
	t.Helper()
	rt, err := parse([]byte(toml), noEnv)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return rt
}

func TestProfilesChooseServices(t *testing.T) {
	all := []string{"frontend", "internal-frontend", "history", "matching", "worker"}
	tests := map[string][]string{
		"":                                   all,
		`profiles = ["all"]`:                 all,
		`profiles = ["engine", "api"]`:       all,
		`profiles = ["frontend"]`:            {"frontend", "internal-frontend"},
		`profiles = ["matching", "history"]`: {"history", "matching"},
		`profiles = ["worker"]`:              {"worker"},
		`profiles = ["api"]`:                 nil,
	}
	for profiles, want := range tests {
		rt := mustParseRuntime(t, "[runtime]\n"+profiles+"\n"+sqliteDB)
		if !slices.Equal(rt.Services, want) {
			t.Errorf("%q: services = %v, want %v", profiles, rt.Services, want)
		}
	}
}

func TestProfileErrors(t *testing.T) {
	for profiles, want := range map[string]string{
		`profiles = []`:          "at least one profile",
		`profiles = ["manager"]`: `unknown profile "manager"`,
	} {
		_, err := parse([]byte("[runtime]\n"+profiles+"\n"+sqliteDB), noEnv)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", profiles, err, want)
		}
	}
}

// certFiles writes a certificate for engine.internal and placeholder key and CA files, which the parser only checks
// exist.
func certFiles(t *testing.T) (cert, key, ca string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"engine.key", "ca.pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certificate(t, dir, "engine.crt", "engine.internal"), filepath.Join(dir, "engine.key"),
		filepath.Join(dir, "ca.pem")
}

// certificate writes a self-signed certificate for the names given: IP addresses become IP SANs, others DNS names.
func certificate(t *testing.T, dir, name string, names ...string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "engine"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInternodeServerNameDefaultsToTheCertificatesOnlyDNSName(t *testing.T) {
	cert, key, ca := certFiles(t)
	tls := "[engine.tls]\ncertFile = \"" + cert + "\"\nkeyFile = \"" + key + "\"\n"
	internode := "[engine.tls.internode]\nenabled = true\ncaFile = \"" + ca + "\"\n"
	got := mustParseRuntime(t, tls+internode+sqliteDB).Temporal.Global.TLS
	if got.Internode.Client.ServerName != "engine.internal" || got.SystemWorker.Client.ServerName != "engine.internal" {
		t.Fatalf("internode server name = %q, system worker %q; want the certificate's engine.internal",
			got.Internode.Client.ServerName, got.SystemWorker.Client.ServerName)
	}
	dir := t.TempDir()
	own := func(certFile, serverName string) string {
		toml := internode + "certFile = \"" + certFile + "\"\nkeyFile = \"" + key + "\"\n"
		if serverName != "" {
			toml += "serverName = \"" + serverName + "\"\n"
		}
		return tls + toml + sqliteDB
	}
	several := certificate(t, dir, "several.crt", "node-1.internal", "nodes.internal")
	ipOnly := certificate(t, dir, "ip.crt", "10.0.1.21")
	for name, tt := range map[string]struct{ toml, want string }{
		"one of several DNS names": {own(several, "nodes.internal"), "nodes.internal"},
		"an IP address it carries": {own(ipOnly, "10.0.1.21"), "10.0.1.21"},
		"a wildcard it carries":    {own(certificate(t, dir, "wild.crt", "*.nodes.internal"), "a.nodes.internal"), "a.nodes.internal"},
	} {
		rt := mustParseRuntime(t, tt.toml)
		if got := rt.Temporal.Global.TLS.Internode.Client.ServerName; got != tt.want {
			t.Errorf("%s: server name %q, want %q", name, got, tt.want)
		}
	}
	for name, tt := range map[string]struct{ toml, want string }{
		"several DNS names":          {own(several, ""), "several DNS names (node-1.internal, nodes.internal)"},
		"an IP address only":         {own(ipOnly, ""), "has no DNS name"},
		"no names at all":            {own(certificate(t, dir, "none.crt"), ""), "has no DNS name"},
		"a name it does not carry":   {own(several, "other.internal"), `serverName "other.internal" is not a name in`},
		"an IP it does not carry":    {own(ipOnly, "10.0.1.22"), `serverName "10.0.1.22" is not a name in`},
		"not a PEM file":             {own(ca, ""), "holds no PEM certificate"},
		"a file that does not exist": {own(filepath.Join(dir, "gone.crt"), ""), "internode.certFile"},
	} {
		if _, err := parse([]byte(tt.toml), noEnv); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tt.want)
		}
	}
}

func TestInternodeTLSTurnsOnMembershipTLS(t *testing.T) {
	cert, key, ca := certFiles(t)
	tls := "[engine.tls]\ncertFile = \"" + cert + "\"\nkeyFile = \"" + key + "\"\n"
	on := mustParseRuntime(t, tls+"[engine.tls.internode]\nenabled = true\ncaFile = \""+ca+"\"\n"+sqliteDB)
	if v, ok := on.DynamicConfig[dynamicconfig.EnableRingpopTLS.Key()].(bool); !ok || !v {
		t.Fatalf("dynamic config = %v, want %s on", on.DynamicConfig, dynamicconfig.EnableRingpopTLS.Key())
	}
	if off := mustParseRuntime(t, tls+sqliteDB); off.DynamicConfig != nil {
		t.Fatalf("dynamic config without internode TLS = %v, want none", off.DynamicConfig)
	}
}

func TestTLSMapsToTemporal(t *testing.T) {
	cert, key, ca := certFiles(t)
	toml := "[engine.tls]\ncertFile = \"" + cert + "\"\nkeyFile = \"" + key + "\"\nclientCaFile = \"" + ca + "\"\n" +
		"[engine.tls.internode]\nenabled = true\ncaFile = \"" + ca + "\"\nserverName = \"engine.internal\"\n" + sqliteDB
	tls := mustParseRuntime(t, toml).Temporal.Global.TLS
	f := tls.Frontend.Server
	if f.CertFile != cert || f.KeyFile != key || !f.RequireClientAuth || !slices.Equal(f.ClientCAFiles, []string{ca}) {
		t.Errorf("frontend = %+v", f)
	}
	in := tls.Internode
	if in.Server.CertFile != cert || !in.Server.RequireClientAuth || in.Client.ServerName != "engine.internal" ||
		!slices.Equal(in.Client.RootCAFiles, []string{ca}) {
		t.Errorf("internode = %+v", in)
	}
	if tls.SystemWorker.CertFile != cert || tls.SystemWorker.Client.ServerName != "engine.internal" {
		t.Errorf("system worker = %+v", tls.SystemWorker)
	}
}

func TestTLSWithoutClientCertificates(t *testing.T) {
	cert, key, _ := certFiles(t)
	tls := mustParseRuntime(t, "[engine.tls]\ncertFile = \""+cert+"\"\nkeyFile = \""+key+"\"\n"+sqliteDB).Temporal.Global.TLS
	if tls.Frontend.Server.RequireClientAuth || tls.Internode.Server.CertFile != "" {
		t.Errorf("tls = %+v", tls)
	}
	if off := mustParseRuntime(t, sqliteDB).Temporal.Global.TLS; off.Frontend.Server.CertFile != "" {
		t.Errorf("tls without settings = %+v", off)
	}
}

func TestTLSErrors(t *testing.T) {
	cert, key, ca := certFiles(t)
	for toml, want := range map[string]string{
		"[engine.tls]\ncertFile = \"" + cert + "\"\n":                                                    "both certFile and keyFile",
		"[engine.tls]\nclientCaFile = \"" + ca + "\"\n":                                                  "clientCaFile needs",
		"[engine.tls]\ncertFile = \"/no/cert\"\nkeyFile = \"" + key + "\"\n":                             "engine.tls.certFile",
		"[engine.tls.internode]\nenabled = true\n":                                                       "internode.caFile is required",
		"[engine.tls.internode]\nenabled = true\ncaFile = \"" + ca + "\"\n":                              "its own certFile and keyFile",
		"[engine.tls.internode]\ncaFile = \"" + ca + "\"\n":                                              "internode.enabled is false",
		"[engine.tls.internode]\nenabled = true\ncaFile = \"" + ca + "\"\ncertFile = \"" + cert + "\"\n": "internode needs both",
	} {
		_, err := parse([]byte(toml+sqliteDB), noEnv)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", toml, err, want)
		}
	}
}

func TestAuthMapsToTemporalAndClaims(t *testing.T) {
	cert, key, _ := certFiles(t)
	rt := mustParseRuntime(t, "[engine.tls]\ncertFile = \""+cert+"\"\nkeyFile = \""+key+"\"\n"+`[engine.auth]
type = "jwt"
jwksUrls = ["https://idp.example.com/jwks"]
keyRefreshInterval = "5m"
issuer = "https://idp.example.com"
audience = "workflow-engine"
rolesClaim = "realm_access.roles"
leewaySeconds = 30

[[engine.auth.rules]]
value = "workflow-admins"
namespace = "*"
role = "admin"
`+sqliteDB)
	a := rt.Temporal.Global.Authorization
	if a.Authorizer != "default" || a.ClaimMapper != ClaimMapperName || a.JWTKeyProvider.KeySourceURIs[0] != "https://idp.example.com/jwks" ||
		a.JWTKeyProvider.RefreshInterval.Minutes() != 5 {
		t.Errorf("authorization = %+v", a)
	}
	if rt.Auth == nil || rt.Auth.Issuer != "https://idp.example.com" || rt.Auth.RolesClaim != "realm_access.roles" ||
		len(rt.Auth.Rules) != 1 || rt.Auth.Leeway.Seconds() != 30 {
		t.Errorf("claim settings = %+v", rt.Auth)
	}
	if off := mustParseRuntime(t, sqliteDB); off.Auth != nil || off.Temporal.Global.Authorization.Authorizer != "" {
		t.Errorf("auth without settings = %+v", off.Temporal.Global.Authorization)
	}
}

func TestAPIKeys(t *testing.T) {
	cert, key, _ := certFiles(t)
	tls := "[engine.tls]\ncertFile = \"" + cert + "\"\nkeyFile = \"" + key + "\"\n"
	rt := mustParseRuntime(t, "[engine.auth]\ntype = \"apiKeys\"\n[engine.auth.apiKeys]\nsigningKey = "+
		"\"conf/security/api-key-signing.pem\"\n"+tls+sqliteDB)
	want := APIKeys{SigningKey: "conf/security/api-key-signing.pem", RevocationList: "conf/security/revoked-api-keys.txt",
		IssuedRecord: "conf/security/issued-api-keys.txt"}
	if rt.APIKeys == nil || *rt.APIKeys != want || rt.Auth != nil {
		t.Fatalf("API keys = %+v, identity provider = %+v", rt.APIKeys, rt.Auth)
	}
	if a := rt.Temporal.Global.Authorization; a.Authorizer != "default" || a.ClaimMapper != ClaimMapperName ||
		len(a.JWTKeyProvider.KeySourceURIs) != 0 {
		t.Errorf("authorization = %+v", a)
	}
	both := mustParseRuntime(t, "[engine.auth]\ntype = \"jwt\"\njwksUrls = [\"https://idp.example/jwks\"]\n"+
		"[engine.auth.apiKeys]\nsigningKey = \"k.pem\"\nrevocationList = \"/var/lib/revoked\"\n"+tls+sqliteDB)
	if both.Auth == nil || both.APIKeys == nil || both.APIKeys.RevocationList != "/var/lib/revoked" {
		t.Fatalf("both = %+v, %+v", both.Auth, both.APIKeys)
	}
	if _, err := parse([]byte("[engine.auth]\ntype = \"apiKeys\"\n[engine.auth.apiKeys]\nsigningKey = \"k.pem\"\n"+
		sqliteDB), noEnv); err == nil || !strings.Contains(err.Error(), `"apiKeys" needs engine.tls`) {
		t.Errorf("API keys without TLS: err = %v", err)
	}
}

func TestAuthErrors(t *testing.T) {
	for toml, want := range map[string]string{
		"[engine.auth]\ntype = \"oauth\"\n":               `must be "jwt", "apiKeys" or "none"`,
		"[engine.auth]\ntype = \"jwt\"\n":                 "needs the identity provider's issuer",
		"[engine.auth]\njwksUrls = [\"https://idp\"]\n":   `type is not "jwt" or "apiKeys"`,
		"[engine.auth.apiKeys]\nsigningKey = \"k.pem\"\n": `type is not "jwt" or "apiKeys"`,
		"[engine.auth]\ntype = \"apiKeys\"\n":             "needs engine.auth.apiKeys.signingKey",
		"[engine.auth]\ntype = \"apiKeys\"\nissuer = \"https://idp\"\n[engine.auth.apiKeys]\nsigningKey = \"k.pem\"\n":                   `set type = "jwt" to trust both`,
		"[engine.auth]\ntype = \"jwt\"\nissuer = \"https://idp\"\n[engine.auth.apiKeys]\nrevocationList = \"r.txt\"\n":                   "revocationList needs engine.auth.apiKeys.signingKey",
		"[engine.auth]\ntype = \"jwt\"\njwksUrls = [\"x\"]\nkeyRefreshInterval = \"soon\"\n":                                             "keyRefreshInterval",
		"[engine.auth]\ntype = \"jwt\"\njwksUrls = [\"http://idp.example/jwks\"]\n":                                                      "jwksUrls: \"http://idp.example/jwks\" must use https",
		"[engine.auth]\ntype = \"jwt\"\nissuer = \"http://idp.example\"\n":                                                               "issuer (its key set is discovered from it)",
		"[engine.auth]\ntype = \"jwt\"\njwksUrls = [\"x\"]\nleewaySeconds = -1\n":                                                        "leewaySeconds",
		"[engine.auth]\ntype = \"jwt\"\njwksUrls = [\"x\"]\n[[engine.auth.rules]]\nvalue = \"a\"\nnamespace = \"b\"\nrole = \"owner\"\n": `role "owner"`,
	} {
		_, err := parse([]byte(toml+sqliteDB), noEnv)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", toml, err, want)
		}
	}
}

func TestMetrics(t *testing.T) {
	m := mustParseRuntime(t, "[engine.metrics]\nprometheusAddress = \"0.0.0.0:9464\"\n"+sqliteDB).Temporal.Global.Metrics
	if m == nil || m.Prometheus.ListenAddress != "0.0.0.0:9464" || m.Prometheus.HandlerPath != "/metrics" {
		t.Errorf("metrics = %+v", m)
	}
	if off := mustParseRuntime(t, sqliteDB).Temporal.Global.Metrics; off != nil {
		t.Errorf("metrics without settings = %+v", off)
	}
	for address, want := range map[string]string{"9464": "must be host:port", "0.0.0.0:70000": "invalid port",
		"0.0.0.0:metrics": "invalid port"} {
		_, err := parse([]byte("[engine.metrics]\nprometheusAddress = \""+address+"\"\n"+sqliteDB), noEnv)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", address, err, want)
		}
	}
}

func TestJWTNeedsTLSAndProtectedInternalPorts(t *testing.T) {
	cert, key, ca := certFiles(t)
	tls := "[engine.tls]\ncertFile = \"" + cert + "\"\nkeyFile = \"" + key + "\"\n"
	internode := "[engine.tls.internode]\nenabled = true\ncaFile = \"" + ca + "\"\n"
	auth := "[engine.auth]\ntype = \"jwt\"\nissuer = \"https://idp.example.com\"\n"
	everywhere := "[engine]\nbindAddress = \"0.0.0.0\"\nbroadcastAddress = \"10.0.0.5\"\n"
	for name, tt := range map[string]struct{ toml, want string }{
		"jwt without tls":               {auth + sqliteDB, `needs engine.tls (certFile and keyFile)`},
		"jwt on all interfaces":         {everywhere + tls + auth + sqliteDB, "needs engine.tls.internode when engine.bindAddress is 0.0.0.0"},
		"jwt on another machine's view": {"[engine]\nbindAddress = \"10.0.0.5\"\n" + tls + auth + sqliteDB, "needs engine.tls.internode"},
	} {
		if _, err := parse([]byte(tt.toml), noEnv); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tt.want)
		}
	}
	for name, toml := range map[string]string{
		"loopback with tls":             tls + auth + sqliteDB,
		"all interfaces with internode": everywhere + tls + internode + auth + sqliteDB,
		"no auth on all interfaces":     everywhere + sqliteDB,
	} {
		if _, err := parse([]byte(toml), noEnv); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLogFile(t *testing.T) {
	if l := mustParseRuntime(t, sqliteDB).Temporal.Log; !l.Stdout || l.OutputFile != "" {
		t.Errorf("default log = %+v", l)
	}
	l := mustParseRuntime(t, "[engine]\nlogFile = \"logs/engine.log\"\n"+sqliteDB).Temporal.Log
	if l.Stdout || l.OutputFile != "logs/engine.log" || l.Level != "info" {
		t.Errorf("file log = %+v", l)
	}
}

func TestBroadcastAddressAuto(t *testing.T) {
	t.Parallel()
	ipnet := func(s string) net.Addr { ip, n, _ := net.ParseCIDR(s); n.IP = ip; return n }
	addrsOf := func(list []net.Addr, err error) func() ([]net.Addr, error) {
		return func() ([]net.Addr, error) { return list, err }
	}
	toml := []byte("[engine]\nbindAddress = \"0.0.0.0\"\nbroadcastAddress = \"auto\"\n" + sqliteDB)
	for addrs, want := range map[string]struct {
		list []net.Addr
		ip   string
	}{
		"ipv4": {[]net.Addr{ipnet("127.0.0.1/8"), ipnet("fe80::1/64"), ipnet("10.1.2.3/16")}, "10.1.2.3"},
		"ipv6": {[]net.Addr{ipnet("127.0.0.1/8"), ipnet("2001:db8::5/64")}, "2001:db8::5"},
	} {
		rt, err := parseOn(toml, noEnv, addrsOf(want.list, nil))
		if err != nil {
			t.Fatalf("%s: %v", addrs, err)
		}
		if got := rt.Temporal.Global.Membership.BroadcastAddress; got != want.ip {
			t.Errorf("%s: broadcast = %q, want %q", addrs, got, want.ip)
		}
	}
	loopback := addrsOf([]net.Addr{ipnet("127.0.0.1/8")}, nil)
	if _, err := parseOn(toml, noEnv, loopback); err == nil || !strings.Contains(err.Error(), "no non-loopback address") {
		t.Errorf("err = %v", err)
	}
	if _, err := parseOn(toml, noEnv, addrsOf(nil, errors.New("boom"))); err == nil {
		t.Error("an interface error was ignored")
	}
	if _, err := parse([]byte("[engine]\nbroadcastAddress = \"runtime\"\n"+sqliteDB), noEnv); err == nil ||
		!strings.Contains(err.Error(), `must be an IP address or "auto"`) {
		t.Errorf("hostname: err = %v", err)
	}
}

func TestDev(t *testing.T) {
	rt, err := Dev(DevOptions{IP: "127.0.0.1", Port: 8233, LogLevel: "warn"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rt.Services, engineServices) || rt.Auth != nil {
		t.Errorf("services = %v, auth = %v", rt.Services, rt.Auth)
	}
	c := rt.Temporal
	if c.Services["frontend"].RPC.GRPCPort != 8233 || c.Services["history"].RPC.GRPCPort != 8234 ||
		c.Services["frontend"].RPC.HTTPPort != 0 || c.Log.Level != "warn" {
		t.Errorf("services = %+v, log = %+v", c.Services, c.Log)
	}
	if db := c.Persistence.DataStores[defaultStore].SQL; db.PluginName != "sqlite" || db.ConnectAttributes["mode"] != "memory" {
		t.Errorf("in-memory store = %+v", db)
	}
	file, err := Dev(DevOptions{IP: "127.0.0.1", Port: 7233, DBFile: "data/dev.db", LogLevel: "info"})
	if err != nil || file.Temporal.Persistence.DataStores[defaultStore].SQL.DatabaseName != "data/dev.db" {
		t.Fatalf("file store: %v, %v", file, err)
	}
	for _, ip := range []string{"0.0.0.0", "::"} {
		all, err := Dev(DevOptions{IP: ip, Port: 7233, LogLevel: "info"})
		if err != nil || net.ParseIP(all.Temporal.Global.Membership.BroadcastAddress) == nil {
			t.Fatalf("every interface %s: %v, %v", ip, all, err)
		}
	}
	if _, err := Dev(DevOptions{IP: "localhost", Port: 7233, LogLevel: "info"}); err == nil {
		t.Error("a host name was accepted as the IP")
	}
	if _, err := Dev(DevOptions{IP: "127.0.0.1", Port: 70000, LogLevel: "info"}); err == nil {
		t.Error("an invalid port was accepted")
	}
}

func TestDevHTTPAPI(t *testing.T) {
	for ip, extra := range map[string]string{"127.0.0.1": "", "192.0.2.1": "192.0.2.1:8243", "0.0.0.0": "auto"} {
		rt, err := Dev(DevOptions{IP: ip, Port: 8233, LogLevel: "warn", HTTP: true})
		if err != nil {
			t.Fatalf("%s: %v", ip, err)
		}
		if port := rt.Temporal.Services["frontend"].RPC.HTTPPort; port != 8243 {
			t.Errorf("%s: HTTP port = %d, want 8243", ip, port)
		}
		want := []string{"localhost:8243", "127.0.0.1:8243", "[::1]:8243"}
		if extra == "auto" {
			want = append(want, net.JoinHostPort(rt.Temporal.Global.Membership.BroadcastAddress, "8243"))
		} else if extra != "" {
			want = append(want, extra)
		}
		hosts, _ := rt.DynamicConfig[dynamicconfig.FrontendHTTPAllowedHosts.Key()].([]string)
		if !slices.Equal(hosts, want) {
			t.Errorf("%s: allowed hosts = %q, want %q", ip, hosts, want)
		}
		if _, err := dynamicconfig.ConvertWildcardStringListToRegexp(hosts); err != nil {
			t.Errorf("%s: Temporal rejects the allowed hosts: %v", ip, err)
		}
	}
}

func TestMembershipPortsFitTheSQLSchemas(t *testing.T) {
	ports := "[engine.ports]\nfrontend = 33233\nfrontendHttp = 33243\ninternalFrontend = 33236\nhistory = 33234\n" +
		"matching = 33235\nworker = 33239\n"
	_, err := parse([]byte(ports+"[database]\ntype = \"postgresql\"\nhost = \"db\"\n"), noEnv)
	if err == nil || !strings.Contains(err.Error(), "engine.ports.history 33234: its membership port 32934 is above 32767") {
		t.Fatalf("postgresql: err = %v", err)
	}
	if _, err := parse([]byte(ports+sqliteDB), noEnv); err != nil {
		t.Fatalf("sqlite does not limit the port: %v", err)
	}
}

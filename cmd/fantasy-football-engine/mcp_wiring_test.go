package main

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// wiringConfigEnv holds the config path when the test binary is to run as the
// daemon.
const wiringConfigEnv = "FF_TEST_WIRING_CONFIG"

// TestMCPWiringDaemon is no test of its own: TestDaemonAppliesMCPSecurityConfig
// runs it in a child process, where it becomes the daemon.
func TestMCPWiringDaemon(t *testing.T) {
	path := os.Getenv(wiringConfigEnv)
	if path == "" {
		t.Skip("only runs as the child process of TestDaemonAppliesMCPSecurityConfig")
	}
	os.Args = []string{"fantasy-football-engine", "-config", path}
	main()
}

// An auth token or allowlist that is configured but never handed to the server
// would leave /mcp open without any sign of it.
func TestDaemonAppliesMCPSecurityConfig(t *testing.T) {
	addr := startWiringDaemon(t, `
  mcpAuthToken: "wiring-s3cret"
  mcpAllowedOrigins: ["https://webui.example"]
`)
	for _, tt := range []struct {
		name, token, origin string
		want                int
	}{
		{"token", "wiring-s3cret", "", http.StatusOK},
		{"no token", "", "", http.StatusUnauthorized},
		{"wrong token", "guess", "", http.StatusUnauthorized},
		{"listed origin", "wiring-s3cret", "https://webui.example", http.StatusOK},
		{"other origin", "wiring-s3cret", "https://evil.example", http.StatusForbidden},
	} {
		if got := postWiringRequest(t, addr, tt.token, tt.origin); got != tt.want {
			t.Errorf("%s: status = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// Nor may the Google sign-in get lost on the way to the server.
func TestDaemonAppliesGoogleSignIn(t *testing.T) {
	addr := startWiringDaemon(t, `
  publicUrl: "https://ff.example"
  googleAuth:
    clientId: "client"
    allowedDomain: "rkis.cc"
`)
	if got := postWiringRequest(t, addr, "", ""); got != http.StatusUnauthorized {
		t.Errorf("without a token: status = %d, want 401", got)
	}
	_, document := pollDaemon(t, "http://"+addr+"/.well-known/oauth-protected-resource/mcp", nil)
	if !strings.Contains(document, `"https://ff.example/mcp"`) {
		t.Errorf("the discovery document is %q, want one for https://ff.example/mcp", document)
	}
}

// A public /mcp must not offer the tools that change something, and without a token
// some tools can only fail.
func TestDaemonListsTheToolsThatItsConfigAllows(t *testing.T) {
	write := []string{
		"sleeper_create_transaction", "sleeper_submit_waiver_claim", "sleeper_cancel_waiver_claim",
		"sleeper_propose_trade", "sleeper_cancel_trade",
	}
	account := append([]string{
		"sleeper_league_transactions", "sleeper_my_leagues", "sleeper_preview_trade", "sleeper_pending_trades",
	}, write...)
	for _, tt := range []struct {
		name, config, token string
		wantHidden          []string
	}{
		{"token", "\n", "wiring-token", nil},
		{"token, read-only", "\n  mcpReadOnly: true\n", "wiring-token", write},
		{"no token", "\n", "", account},
	} {
		addr := startWiringDaemon(t, tt.config, wiringSecret{"sleeper-token", tt.token})
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"get_rankings"`) {
			t.Errorf("%s: get_rankings is not listed", tt.name)
		}
		count := fmt.Sprintf(`"tools":%d,`, strings.Count(string(body), `"inputSchema"`))
		if _, report := pollDaemon(t, "http://"+addr+"/readyz", nil); !strings.Contains(report, count) {
			t.Errorf("%s: /readyz answers %s, want the listed %s", tt.name, report, count)
		}
		hidden := slices.DeleteFunc(slices.Clone(account), func(tool string) bool { return strings.Contains(string(body), `"`+tool+`"`) })
		if !slices.Equal(hidden, tt.wantHidden) {
			t.Errorf("%s: hidden tools = %v, want %v", tt.name, hidden, tt.wantHidden)
		}
	}
}

func postWiringRequest(t *testing.T, addr, token, origin string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// wiringSecret is a file that the daemon finds among its secrets.
type wiringSecret struct{ name, value string }

// startWiringDaemon runs the daemon with the given lines in its server section
// and returns its address once it answers.
func startWiringDaemon(t *testing.T, serverConfig string, secrets ...wiringSecret) string {
	t.Helper()
	dir := t.TempDir()
	for _, secret := range secrets {
		if err := os.WriteFile(filepath.Join(dir, secret.name), []byte(secret.value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addr := unusedWiringAddr(t)
	path := filepath.Join(dir, "config.yaml")
	content := "server:\n  mcpAddr: \"" + addr + "\"" + serverConfig +
		"sleeper:\n  userId: \"42\"\n" +
		"database:\n  dsn: \"postgres://u:p@" + startWiringPostgres(t) +
		"/db?sslmode=disable&default_query_exec_mode=simple_protocol\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	daemon := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPWiringDaemon$")
	// Only this environment: a token or secret of the machine must not leak in.
	daemon.Env = []string{wiringConfigEnv + "=" + path, "FF_SECRETS_DIR=" + dir, "HOME=" + dir}
	var output strings.Builder
	daemon.Stdout, daemon.Stderr = &output, &output
	if err := daemon.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = daemon.Wait()
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})

	// The daemon has no way to announce that it listens, so ask until it does or
	// exits. The test binary's own timeout is the only time limit.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-exited:
			t.Fatalf("the daemon exited:\n%s", output.String())
		case <-ticker.C:
			if wiringDaemonAnswers(ctx, addr) {
				return addr
			}
		}
	}
}

func wiringDaemonAnswers(ctx context.Context, addr string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", http.NoBody)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func listenWiring(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return listener
}

// unusedWiringAddr returns a loopback address that nothing is listening on. Its
// port is below the range that the system hands out for port 0, because another
// test could get such a port before the daemon listens on it.
func unusedWiringAddr(t *testing.T) string {
	t.Helper()
	const firstPort, ports = 20000, 12000
	var lc net.ListenConfig
	for range 100 {
		listener, err := lc.Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(firstPort+rand.IntN(ports))))
		if err == nil {
			listener.Close()
			return listener.Addr().String()
		}
	}
	t.Fatal("found no unused port")
	return ""
}

// startWiringPostgres serves just enough of the Postgres protocol for the daemon
// to start: every migration counts as applied, and no other query has rows.
func startWiringPostgres(t *testing.T) string {
	t.Helper()
	listener := listenWiring(t)
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveWiringPostgres(conn)
		}
	}()
	return listener.Addr().String()
}

func serveWiringPostgres(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	// pgx insists on these two settings before it uses the simple protocol.
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		statement, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		fields, row := wiringPostgresRow(statement.String)
		backend.Send(&pgproto3.RowDescription{Fields: fields})
		if len(row) > 0 {
			backend.Send(&pgproto3.DataRow{Values: row})
		}
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// wiringPostgresRow answers the queries of the startup code.
func wiringPostgresRow(sql string) ([]pgproto3.FieldDescription, [][]byte) {
	switch {
	case strings.Contains(sql, "::oid"):
		// The OIDs of vector, halfvec and sparsevec and their array types.
		fields := make([]pgproto3.FieldDescription, 6)
		for i := range fields {
			fields[i].DataTypeOID = pgtype.OIDOID
		}
		return fields, [][]byte{
			[]byte("90001"), []byte("90002"), []byte("90003"), []byte("90004"), []byte("90005"), []byte("90006"),
		}
	case strings.Contains(sql, "SELECT EXISTS"), strings.Contains(sql, "IS NOT NULL"), strings.Contains(sql, "pg_try_advisory_lock"):
		return []pgproto3.FieldDescription{{DataTypeOID: pgtype.BoolOID}}, [][]byte{[]byte("t")}
	case strings.Contains(sql, "count(*)"):
		return []pgproto3.FieldDescription{{DataTypeOID: pgtype.Int8OID}}, [][]byte{[]byte("1")}
	default:
		return nil, nil
	}
}

package sync

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/llm"
)

// assessFixture is a LeaguemateAssessor on an in-process Postgres protocol
// server and LLM. The leaguemates due are "good" and "other".
type assessFixture struct {
	assessor *LeaguemateAssessor
	failOn   string // signal queries of "good" containing this fail

	mu         stdsync.Mutex
	statements []string
	prompts    []string
}

func newAssessFixture(t *testing.T, failOn string) *assessFixture {
	t.Helper()
	f := &assessFixture{failOn: failOn}

	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read prompt: %v", err)
		}
		f.mu.Lock()
		f.prompts = append(f.prompts, string(body))
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"  Buys picks.  "}}]}`)
	}))
	t.Cleanup(chat.Close)

	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)

	f.assessor = NewLeaguemateAssessor(&db.Pool{Pool: pool}, llm.New(llm.ProviderAgentgateway, chat.URL, "test", "", time.Minute))
	return f
}

func (f *assessFixture) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		f.answer(backend, strings.Join(strings.Fields(query.String), " "))
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

func (f *assessFixture) answer(backend *pgproto3.Backend, sql string) {
	f.mu.Lock()
	f.statements = append(f.statements, sql)
	f.mu.Unlock()

	if f.failOn != "" && strings.Contains(sql, "'good'") && strings.Contains(sql, f.failOn) {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "scripted failure"})
		return
	}
	oid := uint32(pgtype.Int8OID)
	var rows [][]string
	switch {
	case strings.Contains(sql, "SELECT DISTINCT lm.user_id"):
		oid, rows = pgtype.TextOID, [][]string{{"good"}, {"other"}}
	case strings.Contains(sql, "FROM sleeper_user"):
		oid, rows = pgtype.TextOID, [][]string{{"alexff", "Alex"}}
	case strings.Contains(sql, "wins"):
		rows = [][]string{{"6", "1", "1"}}
	case strings.Contains(sql, "a.pick_round = 1"):
		rows = [][]string{{"17", "11", "-2"}}
	case strings.Contains(sql, "GROUP BY p.position"):
		// No roster is known.
	case strings.Contains(sql, "interval '30 days'"):
		rows = [][]string{{"23", "13"}}
	case strings.Contains(sql, "count(DISTINCT"):
		rows = [][]string{{"5"}}
	}
	if len(rows) > 0 {
		fields := make([]pgproto3.FieldDescription, len(rows[0]))
		for i := range fields {
			fields[i].DataTypeOID = oid
		}
		backend.Send(&pgproto3.RowDescription{Fields: fields})
	}
	for _, row := range rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			values[i] = []byte(value)
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
}

// sent returns the received statements that contain fragment.
func (f *assessFixture) sent(fragment string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found []string
	for _, statement := range f.statements {
		if strings.Contains(statement, fragment) {
			found = append(found, statement)
		}
	}
	return found
}

// withoutQuotes hides whether pgx quotes a numeric argument.
func withoutQuotes(sql string) string { return strings.ReplaceAll(sql, "'", "") }

func TestAssess_SnapshotsSignalsAndDossier(t *testing.T) {
	t.Parallel()

	f := newAssessFixture(t, "")
	result, err := f.assessor.Assess(t.Context(), 0)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if result.Assessed != 2 || result.Status != "ok" {
		t.Errorf("Assess() = %+v, want both leaguemates assessed", result)
	}

	inserts := f.sent("INSERT INTO leaguemate_signal")
	if len(inserts) != 2 || !strings.Contains(inserts[0], "'good'") || !strings.Contains(inserts[1], "'other'") {
		t.Fatalf("snapshots = %q, want one for each leaguemate", inserts)
	}
	_, values, _ := strings.Cut(withoutQuotes(inserts[0]), "VALUES")
	for _, want := range []string{
		"NULLIF( alexff , ), NULLIF( Alex , ), 5 , 0.75 , 75 ,", // leagues, 6 of 8 won
		"23 , 13 , 17 , 11 , -2 , Buys picks. ,",                // trades, picks, net firsts
	} {
		if !strings.Contains(values, want) {
			t.Errorf("snapshot lacks %q:\n%s", want, values)
		}
	}
	date, err := time.Parse(time.DateOnly, regexp.MustCompile(`\d{4}-\d\d-\d\d`).FindString(values))
	if err != nil || date.Weekday() != time.Monday {
		t.Errorf("snapshot date = %v (%v), want a Monday", date, err)
	}

	if len(f.prompts) != 2 {
		t.Fatalf("asked the LLM %d times, want 2", len(f.prompts))
	}
	for _, want := range []string{
		"Alex (alexff)", "Leagues: 5 | Win%: 75.0 | Contender score: 75", "Trades total: 23 | Last 30d: 13",
		"Picks acquired: 17 | Picks traded: 11 | Net 1sts: -2",
	} {
		if !strings.Contains(f.prompts[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, f.prompts[0])
		}
	}
}

func TestAssess_LimitsBatch(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		batch int
		want  string
	}{{0, "LIMIT 12"}, {5, "LIMIT 5"}} {
		f := newAssessFixture(t, "")
		if _, err := f.assessor.Assess(t.Context(), tt.batch); err != nil {
			t.Fatalf("Assess(%d) error = %v", tt.batch, err)
		}
		if due := f.sent("SELECT DISTINCT lm.user_id"); len(due) != 1 || !strings.HasSuffix(withoutQuotes(due[0]), tt.want) {
			t.Errorf("Assess(%d) selected leaguemates with %q, want %s", tt.batch, due, tt.want)
		}
	}
}

// A snapshot blocks the leaguemate for the week, so incomplete signals must not
// be stored. The rest of the batch still goes through.
func TestAssess_SkipsLeaguemateWithIncompleteSignals(t *testing.T) {
	t.Parallel()

	for name, query := range map[string]string{
		"name":      "FROM sleeper_user",
		"leagues":   "count(DISTINCT",
		"standings": "wins",
		"trades":    "interval '30 days'",
		"picks":     "a.pick_round = 1",
		"positions": "GROUP BY p.position",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newAssessFixture(t, query)
			result, err := f.assessor.Assess(t.Context(), 0)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if result.Assessed != 1 {
				t.Errorf("assessed %d leaguemates, want 1", result.Assessed)
			}
			if inserts := f.sent("INSERT INTO leaguemate_signal"); len(inserts) != 1 || !strings.Contains(inserts[0], "'other'") {
				t.Errorf("snapshots = %q, want only the other leaguemate's", inserts)
			}
			if len(f.prompts) != 1 {
				t.Errorf("asked the LLM %d times, want 1", len(f.prompts))
			}
		})
	}
}

func TestAssess_ReportsUnavailableDatabase(t *testing.T) {
	t.Parallel()

	f := newAssessFixture(t, "")
	f.assessor.pool.Close()
	if result, err := f.assessor.Assess(t.Context(), 0); err == nil {
		t.Errorf("Assess() = %+v without an error, want one", result)
	}
}

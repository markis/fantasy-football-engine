package sync

import (
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
)

// leaguemateWireStatement is a statement as the server received it, with the
// arguments in the text and whitespace collapsed.
type leaguemateWireStatement struct {
	sql  string
	inTx bool
}

// leaguemateWireServer speaks the Postgres protocol. It keeps the transaction
// state of each connection, records statements and accepts them without
// executing anything, except those that start with an entry of failOn.
type leaguemateWireServer struct {
	failOn         []string
	commitRollback bool // answer COMMIT with ROLLBACK, as in an aborted transaction

	mu         sync.Mutex
	statements []leaguemateWireStatement
}

func (s *leaguemateWireServer) recorded() []leaguemateWireStatement {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.statements)
}

// steps returns the first three words of each recorded statement.
func (s *leaguemateWireServer) steps() []string {
	statements := s.recorded()
	steps := make([]string, 0, len(statements))
	for _, statement := range statements {
		words := strings.Fields(statement.sql)
		steps = append(steps, strings.Join(words[:min(3, len(words))], " "))
	}
	return steps
}

func (s *leaguemateWireServer) start(t *testing.T) *db.Pool {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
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
			go s.serve(conn)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	// Close waits for every connection to be returned. Waiting here would turn a
	// leaked transaction into a hang instead of a failed test.
	t.Cleanup(func() { go pool.Close() })
	return &db.Pool{Pool: pool}
}

func (s *leaguemateWireServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	// pgx insists on these two settings before it uses the simple protocol.
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	status := byte('I')
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, isQuery := msg.(*pgproto3.Query)
		if !isQuery {
			return
		}
		var reply pgproto3.BackendMessage
		reply, status = s.answer(strings.Join(strings.Fields(query.String), " "), status)
		backend.Send(reply)
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	}
}

// answer returns the reply to sql and the transaction status after it.
func (s *leaguemateWireServer) answer(sql string, status byte) (pgproto3.BackendMessage, byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, leaguemateWireStatement{sql: sql, inTx: status == 'T'})

	ends := sql == "commit" || sql == "rollback"
	if slices.ContainsFunc(s.failOn, func(prefix string) bool { return strings.HasPrefix(sql, prefix) }) {
		if ends {
			status = 'I'
		} else if status == 'T' {
			status = 'E'
		}
		return &pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "refused: " + sql}, status
	}
	tag := strings.ToUpper(strings.Fields(sql)[0])
	switch {
	case sql == "begin":
		status = 'T'
	case ends:
		status = 'I'
		if s.commitRollback {
			tag = "ROLLBACK"
		}
	}
	return &pgproto3.CommandComplete{CommandTag: []byte(tag)}, status
}

const (
	wireDeleteManagers = "DELETE FROM league_manager"
	wireInsertManager  = "INSERT INTO league_manager"
	wireDeletePlayers  = "DELETE FROM leaguemate_roster_player"
	wireInsertPlayer   = "INSERT INTO leaguemate_roster_player"
)

func TestNewLeaguemateSyncerStoresSnapshotInOneTransaction(t *testing.T) {
	server := &leaguemateWireServer{}
	pool := server.start(t)
	routes := map[string]any{
		"/user/" + testOwnerID + "/leagues/nfl/2026": []map[string]any{{"league_id": "m1", "name": "Dynasty"}},
		"/league/m1/rosters": []map[string]any{{
			"roster_id": 7, "owner_id": testOwnerID, "players": []string{"p1"}, "taxi": []string{"p1"},
			"settings": map[string]any{"wins": 9, "losses": 4, "fpts": 1812, "fpts_decimal": 50},
		}},
		"/league/m1/users": []map[string]any{
			{"user_id": testOwnerID, "metadata": map[string]any{"team_name": "Owner's Squad"}},
		},
	}
	syncer := NewLeaguemateSyncer(pool, sleeper.New(newMockSleeperServer(t, routes).URL))
	syncer.SetUserID(testOwnerID)
	res, err := syncer.Sync(t.Context(), 15, "2026")
	if err != nil {
		t.Fatalf("Sync error: %v", err)
	}
	if want := (LeaguemateSyncResult{ManagersSeen: 1, LeaguesSeen: 1, RosterRows: 1, Status: "ok"}); *res != want {
		t.Fatalf("got %+v, want %+v", *res, want)
	}

	wantSteps := []string{
		"INSERT INTO league", "INSERT INTO sleeper_user",
		"begin", wireDeleteManagers, wireInsertManager, wireDeletePlayers, wireInsertPlayer, "commit",
	}
	if got := server.steps(); !slices.Equal(got, wantSteps) {
		t.Fatalf("statements: got %q, want %q", got, wantSteps)
	}
	statements := server.recorded()
	for i, statement := range statements {
		if wantInTx := i > 2; statement.inTx != wantInTx {
			t.Errorf("%q in transaction: got %v, want %v", statement.sql, statement.inTx, wantInTx)
		}
	}
	for i, wantValues := range map[int]string{
		3: "league_id = 'm1'",
		4: "VALUES ( 'm1' , '" + testOwnerID + "' , '7' ," +
			" NULLIF( 'Owner''s Squad' , ''), 'f' , 't' , '9' , '4' , null , '1812.5' , now())",
		5: "league_id = 'm1'",
		6: "VALUES ( 'm1' , '7' , 'p1' , 'taxi' , now())",
	} {
		// pgx pads the arguments it puts into the text with spaces.
		compact := func(sql string) string { return strings.ReplaceAll(sql, " ", "") }
		if !strings.Contains(compact(statements[i].sql), compact(wantValues)) {
			t.Errorf("statement %d: got %q, want it to contain %q", i, statements[i].sql, wantValues)
		}
	}
}

func TestReplaceLeagueSnapshotUndoesFailedTransaction(t *testing.T) {
	begun := []string{"begin", wireDeleteManagers, wireInsertManager, wireDeletePlayers, wireInsertPlayer, "commit"}
	for _, tc := range []struct {
		name           string
		failOn         []string
		commitRollback bool
		wantErr        string // what the error says was being done
		wantSteps      []string
	}{
		{"begin", []string{"begin"}, false, "begin league snapshot tx", begun[:1]},
		{"delete managers", []string{wireDeleteManagers}, false, "delete league managers m1", append(slices.Clone(begun[:2]), "rollback")},
		{"insert manager", []string{wireInsertManager}, false, "upsert league_manager m1/7/u1", append(slices.Clone(begun[:3]), "rollback")},
		{"delete players", []string{wireDeletePlayers}, false, "delete roster players m1", append(slices.Clone(begun[:4]), "rollback")},
		{"insert player", []string{wireInsertPlayer}, false, "insert roster player m1/7/p1", append(slices.Clone(begun[:5]), "rollback")},
		// The failed commit has ended the transaction: nothing is left to roll back.
		{"commit", []string{"commit"}, false, "commit league snapshot tx m1", begun},
		{"commit of an aborted transaction", nil, true, "commit league snapshot tx m1", begun},
		// The cause must not be hidden by the rollback that fails after it.
		{
			"rollback too",
			[]string{wireDeleteManagers, "rollback"},
			false, "delete league managers m1",
			append(slices.Clone(begun[:2]), "rollback"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &leaguemateWireServer{failOn: tc.failOn, commitRollback: tc.commitRollback}
			syncer := NewLeaguemateSyncer(server.start(t), nil)
			rows, err := syncer.replaceLeagueSnapshot(t.Context(), "m1",
				[]leagueManagerRow{{leagueID: "m1", userID: "u1", rosterID: 7}},
				[]rosterPlayerRow{{leagueID: "m1", rosterID: 7, sleeperPlayerID: "p1", slot: "bench"}})

			if rows != 0 || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %d rows and error %v, want 0 and %q", rows, err, tc.wantErr)
			}
			if tc.commitRollback {
				if !errors.Is(err, pgx.ErrTxCommitRollback) {
					t.Errorf("got error %v, want ErrTxCommitRollback", err)
				}
			} else if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || !strings.HasPrefix(pgErr.Message, "refused: "+tc.failOn[0]) {
				t.Errorf("got error %v, want the server's refusal of %q", err, tc.failOn[0])
			}
			if got := server.steps(); !slices.Equal(got, tc.wantSteps) {
				t.Errorf("statements: got %q, want %q", got, tc.wantSteps)
			}
		})
	}
}

func TestNewLeaguemateSyncerSkipsLeagueWithoutRow(t *testing.T) {
	server := &leaguemateWireServer{failOn: []string{"INSERT INTO league "}}
	syncer := NewLeaguemateSyncer(server.start(t),
		sleeper.New(newMockSleeperServer(t, leaguemateOutcomeRoutes("2026")).URL))
	syncer.SetUserID(testOwnerID)
	res, err := syncer.Sync(t.Context(), 15, "2026")
	if !errors.Is(err, errNothingStored) {
		t.Fatalf("Sync error = %v, want errNothingStored", err)
	}
	if *res != (LeaguemateSyncResult{Status: statusPartial}) {
		t.Errorf("got %+v, want status partial and no counts", *res)
	}
	if got := server.steps(); !slices.Equal(got, []string{"INSERT INTO league"}) {
		t.Errorf("statements: got %q, want only the refused league", got)
	}
}

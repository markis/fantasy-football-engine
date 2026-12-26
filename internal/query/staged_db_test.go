package query

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"ff-engine/internal/embed"
	"ff-engine/internal/sleeper"
)

// stagedReply answers every statement that contains match with result.
type stagedReply struct {
	match  string
	result fakeResult
}

// stagedDB is a service on a fake database that knows a fixed set of
// statements, and records the ones it receives.
type stagedDB struct {
	svc        *Service
	mu         sync.Mutex
	statements []string
}

// newStagedDB answers each statement with the first reply that matches it. One
// that no reply matches fails the test, unless it asks for the day of the values:
// then there are none. sleeperBody is the answer of the Sleeper REST API to every
// request.
func newStagedDB(t *testing.T, sleeperBody string, replies ...stagedReply) *stagedDB {
	t.Helper()
	staged := &stagedDB{}
	pool := newFakePool(t, func(sql string) fakeResult {
		// pgx fills in the arguments between spaces, and quotes numbers too.
		sql = strings.Join(strings.Fields(sql), " ")
		staged.mu.Lock()
		staged.statements = append(staged.statements, sql)
		staged.mu.Unlock()
		for _, reply := range replies {
			if strings.Contains(sql, reply.match) {
				return reply.result
			}
		}
		if asksValuesDate(sql) {
			return noValuesDate
		}
		t.Errorf("unexpected statement: %s", sql)
		return fakeResult{fails: true}
	})
	staged.svc = New(pool,
		embed.New(newStubServer(t, `{"data":[{"embedding":[0.1,0.2]}]}`), "test"),
		sleeper.New(newStubServer(t, sleeperBody)))
	return staged
}

// last returns the latest statement, with single spaces between its words.
func (d *stagedDB) last(t *testing.T) string {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.statements) == 0 {
		t.Fatal("no statement was sent")
	}
	return d.statements[len(d.statements)-1]
}

// assertLastStatement checks that the latest statement has every part in want
// and none in unwanted.
func (d *stagedDB) assertLastStatement(t *testing.T, want, unwanted []string) {
	t.Helper()
	sql := d.last(t)
	for _, part := range want {
		if !strings.Contains(sql, part) {
			t.Errorf("statement lacks %q:\n%s", part, sql)
		}
	}
	for _, part := range unwanted {
		if strings.Contains(sql, part) {
			t.Errorf("statement must not have %q:\n%s", part, sql)
		}
	}
}

func marshalForTest(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

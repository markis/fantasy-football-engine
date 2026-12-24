package pipeline

import (
	"testing"

	"github.com/google/uuid"
)

func TestSharesHalfOfChunks(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	none := []uuid.UUID(nil)

	tests := []struct {
		name    string
		matches [][]uuid.UUID
		want    bool
	}{
		{"no chunks", nil, false},
		{"no chunk matches", [][]uuid.UUID{none, none}, false},
		{"single-section note matches", [][]uuid.UUID{{a}}, true},
		{"one section of a roundup matches a short note", [][]uuid.UUID{{a}, none, none, none}, false},
		{"exactly half match the same article", [][]uuid.UUID{{a}, {a}, none, none}, true},
		{"just under half match the same article", [][]uuid.UUID{{a}, {a}, none, none, none}, false},
		{"every section matches, but different articles", [][]uuid.UUID{{a}, {b}, {uuid.New()}, {uuid.New()}}, false},
		{"shared article is not the first match", [][]uuid.UUID{{b, a}, {a}, none, none}, true},
		{"article listed twice for one section counts once", [][]uuid.UUID{{a, a}, none, none, none}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sharesHalfOfChunks(tt.matches); got != tt.want {
				t.Errorf("sharesHalfOfChunks() = %v, want %v", got, tt.want)
			}
		})
	}
}

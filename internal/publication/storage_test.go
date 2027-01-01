package publication

import (
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

type pageStore struct {
	*memorydb.Database
	writes int
}

func (s *pageStore) Put(key, value []byte) error {
	s.writes++
	return s.Database.Put(key, value)
}

func TestPublicationPages(t *testing.T) {
	db := &pageStore{Database: memorydb.New()}
	defer func() { _ = db.Close() }()
	records := []string{strings.Repeat("a", ethdb.IdealBatchSize), "first", "next"}
	at := func(i uint64) string { return records[i] }
	first, err := writePages(t.Context(), db, 2, at)
	if err != nil || len(first) != 2 || db.writes != 2 {
		t.Fatal("initial pages", first, err)
	}
	next, err := writePages(t.Context(), db, 3, at)
	if err != nil || len(next) != 2 || db.writes != 3 || next[0] != first[0] || next[1] == first[1] {
		t.Fatal("extension rewrote a completed page or reused a stale tail", next, err)
	}
	var got []string
	add := func(s string) error { got = append(got, s); return nil }
	if err := readPages(t.Context(), db, first, add); err != nil || !slices.Equal(got, records[:2]) {
		t.Fatal("extension changed an installed prefix", err)
	}
	got = nil
	if err := readPages(t.Context(), db, next, add); err != nil || !slices.Equal(got, records) {
		t.Fatal("lost record order or extent", err)
	}
	if err := db.Put(pageKey(next[0]), []byte(`"substituted"`)); err != nil {
		t.Fatal(err)
	}
	if err := readPages(t.Context(), db, next, add); err == nil {
		t.Fatal("read substituted page")
	}
	if _, err := writePages(t.Context(), db, 2, at); err == nil {
		t.Fatal("reused damaged shared page")
	}
}

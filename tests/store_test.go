package tests

import (
	"emcsrw/internal/database"
	"emcsrw/internal/store"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const testDB = "testdb"
const testPersistDB = "testpersist"

var testStore = database.StoreDefinition[TestData]{Name: "teststore"}

type TestData struct {
	Names []string `json:"names"`
	Name  string   `json:"name"`
}

func setupDB(dbName string) (*database.Database, string, error) {
	dir := "./db/" + dbName
	os.RemoveAll(dir)

	mdb, err := database.New("./db/", dbName)
	if err != nil {
		return nil, dir, err
	}

	return mdb, dir, err
}

func setupTest(t *testing.T, dbName string) (*database.Database, string) {
	mdb, dir, err := setupDB(dbName)
	if err != nil {
		t.Fatal(err)
	}

	// Ensure cleanup after the whole test completes
	t.Cleanup(func() {
		os.RemoveAll(dir)
	})

	return mdb, dir
}

func setupBench(b *testing.B) (*database.Database, *store.Store[TestData], string) {
	mdb, dir, err := setupDB(testDB)
	if err != nil {
		b.Fatal(err)
	}

	s := database.AssignStore(mdb, testStore)

	// Ensure cleanup after the whole benchmark completes
	b.Cleanup(func() {
		perOp := float64(b.Elapsed().Milliseconds()) / float64(b.N)
		if perOp > 0.1 {
			fmt.Printf("\nms/op: %.2f\n", perOp)
		}

		os.RemoveAll(dir)
	})

	return mdb, s, dir
}

func TestStorePersistence(t *testing.T) {
	mdb, dbDir := setupTest(t, testPersistDB)
	s := database.AssignStore(mdb, testStore)

	s.Set("key1", TestData{Name: "PersistentKey", Names: []string{"Persist1", "Persist2"}})
	if err := s.WriteSnapshot(); err != nil {
		t.Fatal(err)
	}

	// Reload a new store from the same path
	rs, err := store.New[TestData](fmt.Sprintf("%s.json", filepath.Join(dbDir, testStore.Name)))
	if err != nil {
		t.Fatal(err)
	}

	v, _ := rs.Get("key1")
	if v == nil {
		t.Fatalf("expected key1 to exist after reload")
	}

	if v.Name != "PersistentKey" {
		t.Errorf("expected Name=PersistentKey, got %s", v.Name)
	}
}

func TestSetAndSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := store.New[TestData](path)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.SetAndSave("key", TestData{Name: "saved"}); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.New[TestData](path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := reloaded.Get("key")
	if err != nil || value.Name != "saved" {
		t.Fatalf("expected saved value after reload, got %v, error: %v", value, err)
	}

	if err := os.Mkdir(path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAndSave("key", TestData{Name: "unsaved"}); err == nil {
		t.Fatal("expected save to fail")
	}
	value, err = s.Get("key")
	if err != nil || value.Name != "saved" {
		t.Fatalf("expected original in-memory value after failure, got %v, error: %v", value, err)
	}
	reloaded, err = store.New[TestData](path)
	if err != nil {
		t.Fatal(err)
	}
	value, err = reloaded.Get("key")
	if err != nil || value.Name != "saved" {
		t.Fatalf("expected original persisted value after failure, got %v, error: %v", value, err)
	}
}

func TestSetGet(t *testing.T) {
	mdb, _ := setupTest(t, testDB)
	s := database.AssignStore(mdb, testStore)

	s.Set("key1", TestData{Name: "Test", Names: []string{"Test1", "Test2"}})
	v, err := s.Get("key1")
	if err != nil {
		t.Fatal(err)
	}

	if v.Name != "Test" {
		t.Errorf("expected Name=Test, got '%s'", v.Name)
	}
}

func BenchmarkSet(b *testing.B) {
	_, s, _ := setupBench(b)
	for i := 0; b.Loop(); i++ {
		s.Set(fmt.Sprintf("key%d", i), TestData{Name: "Benchmark", Names: []string{"Bench1", "Bench2"}})
	}
}

func BenchmarkGet(b *testing.B) {
	_, s, _ := setupBench(b)

	total := 100_000
	for i := range total {
		s.Set(fmt.Sprintf("key%d", i), TestData{Name: "Benchmark", Names: []string{"Bench1", "Bench2"}})
	}

	for i := 0; b.Loop(); i++ {
		if _, err := s.Get(fmt.Sprintf("key%d", i%total)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSetSingle(b *testing.B) {
	_, s, _ := setupBench(b)

	key := "key1"
	for b.Loop() {
		s.Set(key, TestData{Name: "Benchmark", Names: []string{"Bench1", "Bench2"}})
	}
}

func BenchmarkGetSingle(b *testing.B) {
	_, s, _ := setupBench(b)

	key := "key1"
	s.Set(key, TestData{Name: "Benchmark", Names: []string{"Bench1", "Bench2"}})

	for b.Loop() {
		if _, err := s.Get(key); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteSnapshot(b *testing.B) {
	_, s, _ := setupBench(b)

	// Fill the store with some data
	total := 20_000
	for i := range total {
		s.Set(fmt.Sprintf("key%d", i), TestData{Name: "Benchmark", Names: []string{"Bench1", "Bench2"}})
	}

	for b.Loop() {
		if err := s.WriteSnapshot(); err != nil {
			b.Fatal(err)
		}
	}
}

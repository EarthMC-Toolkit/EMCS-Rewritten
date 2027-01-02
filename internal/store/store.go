package store

import (
	"emcsrw/pkg/utils/collections"
	"emcsrw/pkg/utils/logutil"
	"emcsrw/pkg/utils/sets"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// The interface that a generic store must implement to retain basic functionality that is common across all stores.
// Once converted to a concrete store type, further type-specific operations may become available.
type IStore interface {
	CleanPath() string
	WriteSnapshot() error
	LoadFromFile() error
}

type StoreKey = string
type StoreData[T any] map[StoreKey]T // Stores value not pointer. Use SetKey etc. to mutate data safely.

// Returns a copy of the underlying map containing the store data.
//
// NOTE: Do not use this where a deep copy would be better suited!
func (sd StoreData[T]) shallowCopy() StoreData[T] {
	return collections.CopyMap(sd)
}

// Essentially a persistent cache that can be interfaced with like a KV store.
//
// Each 'store' is backed by a JSON file aka database which the cache will be populated from when it is initialized (if the file exists).
// From there on, all operations are done in-memory and the current state can be saved to the file on demand.
//
// The store is thread-safe and can be used concurrently across multiple goroutines.
type Store[T any] struct {
	filePath string       // Path to the file/dataset for this store.
	data     StoreData[T] // The actual data within the file.
	mu       sync.RWMutex // Mutex lock to stop read & write collisions.
	writeMu  sync.Mutex   // Mutex lock to stop write collisions to ".tmp" file.
}

// Creates a new store backed by a JSON file at `path` for persistence.
// The path should be relative to the current working dir, i.e. "./db/map/alliances.json"
func New[T any](path string) (*Store[T], error) {
	s := &Store[T]{
		filePath: path,
		data:     make(map[StoreKey]T),
	}

	if err := s.LoadFromFile(); err != nil {
		return nil, fmt.Errorf("failed to load store from file: %w", err)
	}

	if !s.IsEmpty() {
		logutil.Printf(logutil.FAINT, "DEBUG | Loaded store from file at: %s\n", s.CleanPath())
	}

	//fmt.Printf("\nDEBUG | Loaded store from file at: %s\n", s.CleanPath())
	return s, nil
}

func (s *Store[T]) CleanPath() string {
	return filepath.Clean(s.filePath)
}

func (s *Store[T]) Keys() []StoreKey {
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys := make([]StoreKey, 0, len(s.data))
	for k := range s.data {
		keys = append(keys, k)
	}

	return keys
}

func (s *Store[T]) Values() []T {
	s.mu.RLock()
	defer s.mu.RUnlock()

	values := make([]T, 0, len(s.data))
	for _, v := range s.data {
		values = append(values, v)
	}

	return values
}

func (s *Store[T]) ValuesSorted(cmp func(a, b T) int) []T {
	s.mu.RLock()
	values := make([]T, 0, len(s.data))
	for _, v := range s.data {
		values = append(values, v)
	}
	s.mu.RUnlock()

	slices.SortFunc(values, cmp)
	return values
}

func (s *Store[T]) Entries() StoreData[T] {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Return a snapshot of the map to avoid returning the original one,
	// since using the same pointer could allow unwanted data mutations.
	return s.data.shallowCopy()
}

// Similar to Entries(), this func will return a map, with the new keys being customizable based on keyFunc.
// However, unlike Entries(), no shallow copy is made since the keys are being re-mapped anyway.
// This is useful for creating a new map where the key is based on a specific field value.
//
// For example, a lookup map (where the key is based on the mayor field) can be created with the following code:
//
//	mayorTownLookup := townStore.EntriesFunc(func(t oapi.TownInfo) string {
//		return t.Mayor.UUID
//	})
func (s *Store[T]) EntriesFunc(f func(value T) string) map[string]T {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m := make(map[string]T, len(s.data))
	for _, v := range s.data {
		m[f(v)] = v
	}

	return m
}

// Gets both entries and values in a single pass.
// func (s *Store[T]) EntriesAndValues() (entries StoreData[T], values []T) {
// 	s.mu.RLock()
// 	defer s.mu.RUnlock()

// 	entries = make(StoreData[T], s.Count())
// 	values = make([]T, 0, s.Count())
// 	for k, v := range s.data {
// 		entries[k] = v
// 		values = append(values, v)
// 	}

// 	return
// }

// func RunLockedWithResult[T any, R any](s *Store[T], f func(store map[StoreKey]T) R) R {
// 	s.mu.RLock()
// 	defer s.mu.RUnlock()

// 	return f(s.data)
// }

func (s *Store[T]) Overwrite(value StoreData[T]) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.data = value
}

// Runs func f whos returned value is used to overwrite the data within store.
//
// If an error occurs during the func, the error is logged and returned, and the DB write will not occur.
func (s *Store[T]) OverwriteFunc(allowEmpty bool, save bool, f func() (map[string]T, error)) (map[string]T, error) {
	v, err := f()
	if err != nil {
		logutil.Logf(logutil.RED, "ERR | failed to overwrite data in db at %s:\n\t%s", s.CleanPath(), err)
		return v, err
	}

	if len(v) < 1 && !allowEmpty {
		err := fmt.Errorf("retrieved value is empty which is not allowed for this store.")
		logutil.Logf(logutil.RED, "ERR | failed to overwrite data in db at %s:\n\t%s", s.CleanPath(), err)
		return nil, err
	}

	s.Overwrite(v)
	if save {
		if err := s.WriteSnapshot(); err != nil {
			logutil.Logf(logutil.RED, "\nERR | failed to write snapshot at %s:\n\t%s", s.CleanPath(), err)
		}
	}

	return v, err
}

func (s *Store[T]) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for k := range s.data {
		delete(s.data, k)
	}
}

func (s *Store[T]) IsEmpty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.data) == 0
}

func (s *Store[T]) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.data)
}

// Deletes a value in this store that is associated with the key.
//
// This operation is case-sensitive. If you are storing keys insensitively,
// make sure the key is lowered before inputting to this func.
func (s *Store[T]) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.data, key)
}

// Checks whether the store has a value associated with the given key.
func (s *Store[T]) HasKey(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	_, ok := s.data[key]
	return ok
}

// Creates or overwrites the value in the store at the given key in a thread-safe manner.
// This is an in-memory operation that does not persist the change to disk unless followed up with a call to WriteSnapshot().
func (s *Store[T]) Set(key string, value T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.data[key] = value
}

// Sets the value in the store at the given key and immediately persists the change to disk.
// A shallow copy is used to avoid modifying the original data in case saving fails.
// Returns an error if the write operation fails.
func (s *Store[T]) SetAndSave(key string, value T) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	cpy := s.data.shallowCopy()
	cpy[key] = value
	if err := s.writeData(cpy); err != nil {
		return err
	}
	s.data = cpy

	return nil
}

func (s *Store[T]) SetKeyFunc(key string, f func() (T, error)) (T, error) {
	res, err := f()
	if err != nil {
		logutil.Logf(logutil.RED, "error putting '%s' into db at %s:\n%v", key, s.CleanPath(), err)
		return res, err
	}

	s.Set(key, res)
	return res, err
}

// Retrieves a value from this store that is associated with the key.
//
// This operation is case-sensitive. If you are storing keys insensitively,
// make sure the key is lowered before inputting to this func.
func (s *Store[T]) Get(key string) (*T, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if v, ok := s.data[key]; ok {
		return &v, nil
	}

	return nil, fmt.Errorf("could not get value for key '%s' from store: %s. no such key exists", key, s.CleanPath())
}

// Retrieves a value from this store where the key satisfies the given predicate func.
// The predicate receives the key and should return true for the desired key.
// Returns the first matching value, or an error if no match found.
// func (s *Store[T]) GetFunc(predicate func(key StoreKey) bool) (*T, error) {
// 	s.mu.RLock()
// 	defer s.mu.RUnlock()

// 	for k, v := range s.data {
// 		if predicate(k) {
// 			return &v, nil
// 		}
// 	}

// 	return nil, fmt.Errorf("no matching key found in store: %s", s.CleanPath())
// }

func (s *Store[T]) GetFromSet(set sets.Set[string]) (results []T) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for k := range set {
		if v, ok := s.data[k]; ok {
			results = append(results, v)
		}
	}

	return results
}

// Finds and immediately returns the first value in the store that passes the predicate.
func (s *Store[T]) Find(predicate func(value T) bool) (*T, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, v := range s.data {
		if predicate(v) {
			return &v, nil
		}
	}

	return nil, fmt.Errorf("no matching value found in store: %s", s.CleanPath())
}

// Like Find(), but returns all values that pass the predicate instead of just one.
func (s *Store[T]) FindAll(predicate func(value T) bool) (results []T) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, v := range s.data {
		if predicate(v) {
			results = append(results, v)
		}
	}

	return
}

// Iterates over the store data, calling iteratee for every element.
// If iteratee returns false, the current iteration is skipped and we continue to the next one.
func (s *Store[T]) ForEach(iteratee func(k StoreKey, v T)) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for k, v := range s.data {
		iteratee(k, v)
	}
}

// Overwrite the current store cache state with data from the associated JSON file/database located at path.
// This should usually be called when the cache is empty and needs fresh data, for example when the bot
// starts up or when we are restoring from a backup.
//
// This function should never be called during normal operation as to not provide potentially stale data.
func (s *Store[T]) LoadFromFile() error {
	contents, err := os.ReadFile(s.CleanPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	var data map[StoreKey]T
	if err := json.Unmarshal(contents, &data); err != nil {
		return err
	}

	s.Overwrite(data)
	return nil
}

// Creates a snapshot of the current cache state and writes it to the
// database (JSON file) at the path we provided when the store was initialized.
func (s *Store[T]) WriteSnapshot() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	cpy := s.data.shallowCopy()
	s.mu.RUnlock()

	return s.writeData(cpy)
}

func (s *Store[T]) writeData(data StoreData[T]) error {
	bytes, err := json.Marshal(data)
	if err != nil {
		return err
	}

	// Write the JSON data to a temporary file first to avoid corrupting the original file in case of an error.
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, bytes, 0o644); err != nil {
		return err
	}

	// Rename the temporary file to the actual file path, effectively committing the write operation.
	if err := os.Rename(tmp, s.filePath); err != nil {
		return fmt.Errorf("error writing store snapshot to %s: %w", s.filePath, err)
	}

	return nil
}

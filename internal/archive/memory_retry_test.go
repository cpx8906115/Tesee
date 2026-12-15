package archive

import (
	"context"
	"sync"
)

// MemoryRetryStore is an in-process RetryStore.
type MemoryRetryStore struct {
	mu sync.Mutex
	m  map[string]RetryRecord
}

func NewMemoryRetryStore() *MemoryRetryStore {
	return &MemoryRetryStore{m: map[string]RetryRecord{}}
}

func (s *MemoryRetryStore) GetRetry(_ context.Context, key string) (RetryRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.m[key]
	return rec, ok, nil
}

func (s *MemoryRetryStore) PutRetry(_ context.Context, rec RetryRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[rec.Key] = rec
	return nil
}

func (s *MemoryRetryStore) ClearRetry(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}

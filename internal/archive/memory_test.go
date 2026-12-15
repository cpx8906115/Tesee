package archive

import (
	"context"
	"sync"
)

// Test-only in-process stores (moved out of the production binary).

// MemoryStateStore is an in-process StateStore (tests, dry runs).
type MemoryStateStore struct {
	mu sync.Mutex
	m  map[string]FileState
}

func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{m: map[string]FileState{}}
}

func (s *MemoryStateStore) GetState(_ context.Context, path string) (FileState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[path]
	return st, ok, nil
}

func (s *MemoryStateStore) PutState(_ context.Context, st FileState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[st.Path] = st
	return nil
}

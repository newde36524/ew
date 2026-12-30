package utils

import "sync"

type Store[T any] struct {
	data     T
	rwLocker sync.RWMutex
	isStore  bool
}

func (s *Store[T]) Set(t T) {
	s.rwLocker.Lock()
	defer s.rwLocker.Unlock()
	s.data = t
	s.isStore = true
}

func (s *Store[T]) Get() T {
	s.rwLocker.RLock()
	defer s.rwLocker.RUnlock()
	return s.data
}

func (s *Store[T]) GetOrStore(fn func() (T, error)) (T, error) {
	s.rwLocker.Lock()
	defer s.rwLocker.Unlock()
	if !s.isStore {
		v, err := fn()
		if err != nil {
			return v, err
		}
		s.data, s.isStore = v, true
	}
	return s.data, nil
}

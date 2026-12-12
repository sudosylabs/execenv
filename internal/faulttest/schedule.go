// Package faulttest schedules deterministic failures at adapter seams in tests.
package faulttest

import "sync"

// Schedule counts each named event independently, starting at one.
// Register failures before exercising the code under test.
type Schedule struct {
	mu     sync.Mutex
	counts map[string]int
	steps  map[event]func() error
}
type event struct {
	name       string
	occurrence int
}

// At runs action once on the selected occurrence. An action can wait on
// a channel to control ordering without blocking independent events.
func (s *Schedule) At(name string, n int, action func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n <= s.counts[name] || action == nil || s.steps[event{name, n}] != nil {
		panic("invalid failure schedule")
	}
	if s.steps == nil {
		s.steps = make(map[event]func() error)
	}
	s.steps[event{name, n}] = action
}
func (s *Schedule) Fail(name string, n int, err error) { s.At(name, n, func() error { return err }) }
func (s *Schedule) Hit(name string) error {
	s.mu.Lock()
	if s.counts == nil {
		s.counts = make(map[string]int)
	}
	s.counts[name]++
	key := event{name, s.counts[name]}
	action := s.steps[key]
	delete(s.steps, key)
	s.mu.Unlock()
	if action != nil {
		return action()
	}
	return nil
}
func (s *Schedule) Count(name string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.counts[name] }

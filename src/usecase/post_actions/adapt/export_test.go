package adapt

import "time"

// SetTimeouts shortens the deadlines for a test and returns what restores
// them.
func SetTimeouts(target, request time.Duration) func() {
	t, r := targetTimeout, requestTimeout
	targetTimeout, requestTimeout = target, request
	return func() { targetTimeout, requestTimeout = t, r }
}

// SetNow fixes the service's clock.
func (s *Service) SetNow(now func() time.Time) { s.now = now }

// SetBeforeCreate runs f before each copy is created.
func (s *Service) SetBeforeCreate(f func()) { s.beforeCreate = f }

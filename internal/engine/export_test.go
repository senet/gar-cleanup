package engine

import "time"

// WithInUseMaxAge makes a live run ask the guard again after d.
func WithInUseMaxAge(d time.Duration) Option {
	return func(e *Engine) { e.inUseMaxAge = d }
}

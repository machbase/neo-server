package tql

import (
	"context"
	"time"
)

// SQLObservation describes one SQL source, not its output rows or bound
// values. Times are cumulative from entry into the source.
type SQLObservation struct {
	Started                              time.Time
	SQL, Database                        string
	Bridge                               bool
	Connected, Ready, FirstRow, Duration time.Duration
	Rows                                 int64
	Fetched                              bool
	Plan                                 string
	Err                                  error
}
type sqlObserverKey struct{}

// WithSQLObserver enables measurements only on requests that opt in. Neither
// reading the original result nor measuring it should run another statement.
func WithSQLObserver(ctx context.Context, observer func(SQLObservation)) context.Context {
	return context.WithValue(ctx, sqlObserverKey{}, observer)
}
